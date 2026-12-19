# False-Positive and Noise Reduction Plan for ScanDrix

Date: 2026-12-14
Status: plan + implementation tracker

## 1. Problem

ScanDrix produces review comments that developers experience as false positives and noise. Two separate defects cause this:

1. **No mandatory verification funnel on the default review path.** `internal/review/orchestrator.go:379-393` appends LLM findings, optionally verifies *fixes* in a sandbox, logs formal-verifier output, then suppresses/persists. The refute-to-drop verifier is only constructed on the AgentCore path (`internal/review/orchestrator_agentcore.go:112-113`), which is off by default. `internal/review/orchestrator_llm.go:152-154` sends findings straight from `AnalyzeDiff` to `candidateFindingsToModels`.
2. **The benchmark cannot measure the problem.** The synthetic corpus and stubbed eval scenarios feed ground truth to the model (`internal/review/eval_scenarios_test.go:241-245`), so precision/recall numbers describe pass-through, not detection. `docs/evaluation/methodology.md` now states this honestly; this plan keeps that honesty and adds a real, blind harness.

Target outcome: fewer comments, each carrying re-checkable evidence; measured noise (clean-PR false-positive rate, precision, signal-to-noise) on a blind dataset; no fabricated confidence or verdicts.

## 2. Sources scanned

| Source | What it contributed |
|---|---|
| `reduction-of-false-positive.md` + `arXiv-2601.18844v1/` | Tencent study: 433 alarms (328 FP / 105 TP); hybrid static+LLM removes 94-98% FP with high recall; few-shot > CoT; 3x majority vote; FPR_P/FPR_R; limitations: long context, cascaded constraints, weak semantics |
| `some-repo-and-tool-to-reduce-false-positive.md` | Deterministic intake, verification gate, evidence-based filtering (not confidence), benchmark traps, security of hostile PR input |
| `code-review-graph/` | Exact changed hunks, bounded 2-hop graph context, confidence tiers on edges, uncertainty strings, "source wins", per-tool token budgets, honest truncation |
| `pr-af/` | Evidence package (callers/imports/hunk, hard caps), independent verifier, adversary refutation, obligations, deterministic scoring, tight merge gate, self-reported benchmark caveats |
| `kodus-ai/` (local, populated 21:22) | Refute-to-drop verifier; verify-error tagged and withheld from publication; fail-closed deterministic evidence gate; mechanical detectors as routers; claim checker; tiered dedup veto; fix-usability gate; per-hunk coverage ledger; eval floors from two runs with SEM |
| `open-code-review/` (local, populated 21:22) | Six-gate pure file filter shared with preview; metadata-only bundling with fail-open; 3-tier positioning declining ambiguous hits; filter-only falsification-first reflection with load-bearing field order and protected-subject vetoes; curated tools; AACR-Bench metrics and caveats |

Note: the first check of `kodus-ai/` and `open-code-review/` at 21:19 saw only `.git` directories; both working trees were populated at 21:22 and were re-scanned in full before this plan was written.

## 3. Convergent pattern

Every project uses a funnel, not a single clever prompt:

1. **Deterministic intake** — code selects files, bundles related files, matches rules; ignore generated/vendored/lockfiles; diff from merge-base.
2. **Exact bounded context** — real caller snippets, imports, exact changed lines, hard caps; never substitute a summary for code a claim depends on; state uncertainty instead of guessing.
3. **High-recall generation** — deterministic analyzers plus LLM triage; few-shot/bug-type knowledge; reviewer model different from author/verifier.
4. **Falsification gate** — attempt to *refute* each claim using evidence; verifier errors are marked unverified and withheld, not silently approved; deterministic checks fail closed; mechanical regex is a candidate router, never a publisher.
5. **Dedup, rank, cap** — tiered dedup with veto on uncertainty; keep deterministic findings; severity × confidence scoring; comment cap; blocking only for concrete, reachable defects.
6. **Honest measurement** — blind model input, clean PRs, real bugs, per-diff-size reporting, repeated runs with confidence intervals, floors from two runs, scorecard reported rather than gating until the harness is real.

## 4. Verified ScanDrix gaps

| Gap | Evidence |
|---|---|
| Default path has no verification gate | `internal/review/orchestrator_llm.go:152-154` |
| Confidence/FP probability discarded | `candidateFindingsToModels` at `internal/review/orchestrator_helpers.go:572-606` copies none of `Confidence`, `ConfidenceScore`, `PredictedFalsePositiveProb`, `Blocking` (`internal/llm/gateway.go:96-103`) |
| Verifier fail-open is silent | `internal/review/agentcore/verifier_agent.go:253-259`; contract requires it at `internal/agentharness/contracts/verifier.go:37-41` |
| Unanchored findings snap to first hunk | `internal/review/orchestrator_helpers.go:266-272` |
| No inline-comment cap | `filterInlineCommentsToDiff` at `internal/review/orchestrator_helpers.go:163-196` |
| Unsafe regex refutations | `internal/review/orchestrator/deliberation_synthesizer.go:117-174` ("$1 anywhere ⇒ SQLi safe"); `internal/review/verifier/verifier_agent.go:38-50` |
| Complete implementations unused | `verifier/verifier_agent.go:91-99`, `verifier/diff_gate.go:211-246`, `services/comment_manager_clustering.go:86-184`, `domain/suggestions.go:264-325` |
| Benchmark feeds ground truth to model | `internal/review/eval_scenarios_test.go:239-245`, `:881-896` (build tag `evals`) |

## 5. Implementation plan

### Phase 0 — Honesty guardrails (do first)
- Keep `docs/evaluation/methodology.md` wording: deterministic regressions are not model-quality measurement.
- No new confidence number may be invented. `FindingEvidence.Confidence` stays `nil` when unmeasured (`pkg/models/models.go:160-167`; AGENTS.md §2.7.3).
- Every dropped finding is logged with a machine-readable reason; every unverified finding is labelled, not silently kept or silently dropped.

### Phase 1 — Mandatory FP funnel on all synthesis paths
New deterministic package `internal/review/noisefunnel` (pure functions, no LLM, no DB):

- `Normalize`: copy `ConfidenceScore` / `Confidence` / `RuleID` / `PredictedFalsePositiveProb` into `FindingEvidence`; set `VerifierVerdict` to `"unverified"` when confidence is absent; never default to HIGH.
- `Refute`: narrow, evidence-scoped deterministic checks only (placeholder in the **cited line range**, explicit guard in the cited range, empty/byte-identical suggested fix). Absence of evidence never refutes; "could not check" yields `"unverified"`, never `"refuted"`.
- `Dedup`: tiered veto — lexical similarity ≥ 0.80 on title+file+hunk is a safe merge; anything uncertain is kept (fail-open on dedup by keeping both). Deterministic/static findings win group survival.
- `Anchor`: drop a finding that claims a file+line but cannot be anchored to any changed hunk by deterministic resolution (the drop is logged with a reason); keep file-level findings (line 0) as advisory.
- `Cap`: rank by (verified evidence, severity, confidence) and cap inline comments (default 15). The stored findings are the survivors of the funnel and are not capped.
- `Decision`: return `keep`, `drop`, or `unverified` with a reason code for each finding.

Wire into `Orchestrator.ProcessReview` immediately after `orchestrator.go:380`, before suppression and persistence. Preserve all existing paths; the funnel only annotates/drops with recorded reasons.

Tests in `internal/review/noisefunnel/noisefunnel_test.go`: refutation requires in-range evidence, ambiguous dedup keeps both, unanchored finding drops, file-level finding survives, cap is stable, unmeasured confidence yields `nil + unverified`.

### Phase 2 — Close the worst existing holes
- Remove the legacy first-hunk fallback from `resolveFindingToHunk` (`orchestrator_helpers.go:266-272`); unanchorable findings no longer invent a line.
- Reuse the funnel's evidence fields when formatting comments so reviewers see the cited snippet and verdict.
- Tighten the arbiter heuristics in `deliberation_synthesizer.go:117-174` so a placeholder must appear in the cited range and bare `return` cannot refute a nil-deref; remove "any unified diff ⇒ CONFIRMED".
- Keep `SecondPassVerifier.FilterCandidates` out of the live path until its regex rules are replaced by the narrower `noisefunnel.Refute`; do not wire unsafe heuristics just because they exist.

### Phase 3 — Context and generation (after Phase 1 is measured)
- Wire `code-review-graph` MCP tools as an optional context provider for callers/callees, bounded to 2 hops and exact snippets; never let a graph summary substitute for code.
- Add few-shot + bug-type augmentation to `internal/prompts/foundations.go` using labeled examples from the blind eval set.
- Use a different model for verification than for generation where configuration allows.

### Phase 4 — Real blind benchmark
- Add `evals/realreview/`: a harness that loads the golden cases, builds model input **without** `AnnotatedDefects`, calls the production `AnalyzeDiff` path through a mock transport with a fixed, blind response, runs the funnel, and scores with the existing `evals/benchmark` evaluator.
- Include control cases with no defects; score clean-PR FP rate; repeat runs (e.g. 3) and report mean ± SEM; bucket by diff size.
- Fix the two ground-truth-fed stubs in `internal/review/eval_scenarios_test.go` (`:239-245`, `:881-896`) to use blind fixed outputs and assert the pipeline can lose points.
- Wire the honest `make eval` target into CI (it currently is not; `.github/workflows/ci.yml:100` only runs envcheck).

### Phase 5 — Trust loop
- One fingerprint scheme shared by candidates, feedback, and suppression.
- Severity tiers advisory → blocking only after measured precision; one-click "not useful" with a reason and expiry scoped to the cited code.
- Shadow telemetry: kept/dropped/unverified counts per stage, clean-PR FP rate, comments addressed rate.

## 6. Acceptance criteria

- `go test ./internal/review/noisefunnel/...` passes with the cases above.
- `go build ./...` and `go vet ./internal/review/... ./internal/llm/... ./pkg/models/...` pass.
- No production path silently converts a verification error into a confident verdict.
- No finding gains a fabricated confidence value.
- Benchmark tests use blind inputs; documentation distinguishes deterministic regressions from model-quality measurement.

## 7. Trade-offs and risks

- **Recall vs precision.** Filtering lowers comment volume. Keep the funnel conservative: refute only with positive counter-evidence; uncertainty keeps the finding but marks it unverified. PR-AF measured F1 0.38→0.48 with recall 0.69→0.52 when a precision gate was enabled; that gate is deliberately off by default there, and will be opt-in here.
- **Regex danger.** Kodus measured 44.6% thumbs-down for regex-published comments vs 6.2% for an LLM judge. Mechanical rules stay routers.
- **Judge bias.** LLM judges shift with prompt wording; use A/B order swapping and blind judging for any semantic scoring.
- **Licensing.** `open-code-review` is Apache-2.0 and `code-review-graph` is Apache-2.0 — patterns may be copied. `kodus-ai` is AGPL-3.0 outside `ee/` with extra Enterprise restrictions; copy ideas only, never code.
- **Active workspace.** Many files were already modified when this work began; all edits are scoped to the files listed above and verified with fresh reads.

## 8. Status tracker

| Phase | Status |
|---|---|
| Plan written | done |
| Phase 0 honesty guardrails | done: `docs/evaluation/methodology.md` states deterministic regressions are not model-quality measurement; the funnel never invents confidence |
| Phase 1 funnel + tests | done: `internal/review/noisefunnel` (normalize/refute/dedup/anchor/rank) with tests; wired at `orchestrator.go:381`; confidence normalized in `candidateFindingsToModels`; inline comments capped at 15 |
| Phase 2 hole closing | done for the evidenced holes: first-hunk fallback removed, arbiter no longer refutes on a bare placeholder or `return` and no longer treats a diff or agent consensus as proof. `SecondPassVerifier` stays unwired because its regex rules are not yet safe |
| Phase 3 context/generation | partial: falsification protocol and bug-type knowledge added to the foundation prompts (`internal/prompts/foundations.go`, used by `internal/llm/gateway.go`). The `code-review-graph` MCP context provider and a separate verifier model are NOT wired |
| Phase 4 blind benchmark | done: Scenario 2 uses a fixed blind stub with a blindness assertion; Scenario 11 is blind, registers clean-PR false positives, and requires the gate to reject the noisy report; new `evals/realreview` harness scores blind predictions and is part of `make eval`; CI already runs `make eval` |
| Phase 5 trust loop | partial: the feedback endpoint now stores the finding's real fingerprint instead of a dead `fp_<id>` value. Severity-tier rollout and shadow telemetry are NOT implemented |

### Honest measurement limits

- The synthetic corpus is 16 tiny fixtures. It exercises wiring, not detection quality.
- No live-model run exists. Model-quality precision, recall and false-positive rate remain unmeasured until a representative, licensed corpus and blind production-path runs exist.
- `evals/realreview` deliberately contains no model client; it scores whatever predictions a caller supplies.
