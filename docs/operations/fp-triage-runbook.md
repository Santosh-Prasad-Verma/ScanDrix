# Weekly False-Positive & Missed-Bug Triage Runbook

Use this operational loop every week to keep ScanDrix's precision climbing and stop prompt/rule regressions from sneaking into production.

## 1. Sampling Cadence (Weekly, 60–90 minutes)
Pull randomly from the trailing 7 days (never cherry-pick):
- **20 False Positives** — findings with 👍=0 and (👎≥1, dismissed, or closed without a nearby commit change).
- **20 Missed Bugs** — real bugs/security defects fixed in follow-up hotfix PRs or human review comments that ScanDrix missed.

## 2. Exact Failure Buckets
Assign **one primary bucket** per sampled item:

| Bucket | Definition | Deterministic Remedy |
| --- | --- | --- |
| `missing-context` | Agent lacked a file, caller, schema, or config outside its read window | Expand bundle grouping, rule `contextNeed`, or verifier `-20/+10` padding |
| `hallucinated-line` | Cited code, symbol, or line did not exist or was empty | Tighten `readContainsLine` / `ReadEvidenceLedger` or tool error hints |
| `upstream-guard-missed` | Auth middleware, ORM parameterization, sanitizer, or caller prevented failure | Add multi-lang guard rule in `noisefunnel` or strengthen 1–2 hop caller tracing |
| `intended-behavior` | Behavior is deliberate or pinned by a regression test | Check Stage-2 `pinnedByTest` detection and `<PreviousReviewDecisions>` memory |
| `stale-library-api` | Model assumed an outdated framework/library API signature | Refresh grounded docs pack / add `docdiscovery` snippet for that package |
| `duplicate` | Same underlying bug raised twice across agents or push rounds | Tune `SemanticDeduplicator` thresholds, `CrossStream`, or `VERIFIER_REPEAT_RULE` |
| `low-value-nit` | Style, naming, docs, or speculative refactor posted inline | Lower via fixed-model `severity_classifier` / move to collapsed summary tier / add rule cosmetic decline |

## 3. Merge Gate (Hard Rule)
For the **top 2 buckets** each week:
1. Add **one regression test case** to `evals/investigation/` or unit tests (`noisefunnel`, `agentcore`, `orchestrator`).
2. Add **one deterministic fix** (intake filter, AST/scanner rule, `noisefunnel` guard, or verifier code gate) — prefer code gates over longer prompts.
3. Run `.github/workflows/ai-evals.yml` across:
   - Cleaned 48-PR investigation set (2 mislabeled Sentry cases quarantined in `evals/investigation/quarantined/`)
   - Clean negative PR set (target: 0–0.2 FP/PR)
   - External sets when supplied in CI: Martian Code-Review-Bench (50 PRs), AACR-Bench (200 PRs), and private held-out customer PRs (50–100 PRs)
4. **Never merge** a prompt, model, or verifier change if Precision or Recall regresses on the held-out set.

## 4. Telemetry Tracked Per Run
Break down every eval report by **diff size** (`small` ≤50, `medium` ≤300, `large` >300 changed lines), **language**, and **category**:
- Precision, Recall, F1, FP/PR
- Tool Hit Rate (absent = `null` + `unavailable`, never `0`)
- No-Verdict Timeout %
- Cost / PR (USD)
- Latency p95 (ms)
