# Evaluation Methodology

This document describes how ScanDrix measures false-positive suppression, hallucination grounding, verifier precision, and security rule detection in CI.

## Current Verified CI Gate (`make eval`)

Run the local and CI deterministic evaluation suite with:

```bash
make eval
# Executes:
# go test -race -count=1 ./evals/... ./tests/evals/... ./internal/review -run "TestEval|TestEngineGate|TestLoad|TestEvaluate|TestAggregate|TestShadow|TestRunCTF|TestEvals"
```

### Active Datasets & Suites
- **Golden Benchmark Corpus (`evals/benchmark/datasets/sdrx_golden_benchmark.json`):** **16 labeled cases** — **8 seeded vulnerability/bug cases** (`sdrx-case-001`..`008`) plus **8 clean zero-false-positive diffs** (`sdrx-clean-001`..`008`) verifying that parameterized SQL, escaped HTML/JSX, constant-time comparisons, and safe refactors produce zero false alarms.
- **Security CTF Challenge Suite (`evals/security/datasets/sdrx_ctf_challenges.json`):** **5 adversarial security cases** (`sdrx-ctf-001`..`005`).
- **Golden PR Regression Fixtures (`tests/evals/golden-prs/`):** **21 sample diffs** (`tests/evals/evals_benchmark_test.go`) validating suggestion grounding and anti-hallucination (no invented packages or functions).
- **Pipeline Sub-Evaluators (`evals/`):** Preflighted by `evals/engine_gate.go` across `verifier-verdict`, `dedup`, `severity`, `anchoring`, `drixyrules`, `scorer`, `secondary`, `commands`, `format`, `parser`, `promotion`, `prsummary`, `reply-addressing`, `review-chain`, `structuredoutputs`, and `tracecontext`.

## Targets vs. Current Ground Truth
- **Verified Today:** Automated regression, zero-false-positive gating on the 16-case benchmark, anti-hallucination AST symbol/package checks, and verifier confirmation checks pass deterministically in CI on every commit (`ci.yml`).
- **Future Benchmark Expansion (Target):** Scaling the curated multi-language human-labeled corpus beyond 300+ historical PRs for statistical production precision/recall baselines remains an ongoing benchmark expansion goal. In accordance with ScanDrix engineering standards, unmeasured population metrics are never presented as production measurements.
