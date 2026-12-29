# Evaluation Methodology

ScanDrix separates deterministic regression tests from model-quality measurement. A passing deterministic test demonstrates behavior under that test's inputs; it is not evidence that a model detects real defects or suppresses real false positives.

## Deterministic evaluator regression suite

Run the evaluator regression tests locally with:

```bash
make eval
```

CI runs the same target. It validates metric calculation, path/line matching, and gate mechanics against fixed fixtures. It does not call a live model or establish production precision, recall, or false-positive rates.

## Synthetic benchmark fixtures

`evals/benchmark/datasets/sdrx_golden_benchmark.json` contains 16 small synthetic examples: 8 with seeded defects and 8 intended clean examples. Repository names, PR numbers, diffs, and annotations are fixtures, not independently verified real pull requests. The corpus is useful for unit-testing path/line matching and regression wiring only.

The benchmark evaluator tests supply predictions directly to the evaluator; they do not pass labels into a model or claim to measure model detection. Do not use the corpus to claim model-quality results or to tune production thresholds.

## Model-quality measurement status

There is currently no reproducible live-model benchmark in CI. A defensible quality report requires a representative, licensed public or sanitized dataset; independently human-adjudicated findings and clean examples; predictions captured from the exact production prompt/model/configuration without labels in model input; and a documented matching protocol. Report uncertainty intervals and dataset limitations when that corpus is large enough to support meaningful estimates.

Until that work exists, production precision, recall, and false-positive rates are **not measured by this CI suite**.

## Offline Investigation Benchmark Artifacts (Dec 2026)

Separate from CI (`make eval`), local (gitignored under `/evals/*`) offline evaluation artifacts and generated charts are stored at `evals/investigation/benchmarks/` (summarized in `evals/investigation/benchmarks/output/summary_report.md`):

- **Deterministic CodeReviewer audits** (`codereviewer-28k-det-2026-12-26.json`, `codereviewer-28k-det-2026-12-27.json`, `codereviewer-large-det-2026-12-27.json`): Real GitHub PR diff chunks (`y=0` clean vs `y=1` needs_comment proxy). On `59,611` valid PRs (`29,830` clean / `29,781` flagged), raw clean-PR FPR was `0.362%` (`108` PRs) and inline clean-PR FPR dropped to `0.084%` (`25` PRs) with `76.64%` inline precision and `0.275%` PR-level recall. Chart: `evals/investigation/benchmarks/output/codereviewer_28k_fpr.png`.
- **Real-PR verifier impact** (`colab-bench-2026-12-16.json`, `colab-ab-dec26-bench.json`, `colab-ab-v2-bench.json`, `frontier-bench-2026-12-17.json`, `frontier-cohere-bench-2026-12-17.json`): Small sample sizes (`20` and `48` real PRs) using quantized/flash-tier models; `colab-ab-dec26` and `colab-ab-v2` recorded `infra_errors: 28` each (0 on the other three runs). On `48` real PRs (`frontier-cfglm`), full-pipeline precision was `57.14%` (`0.125 FP/PR`) at `6.92%` micro recall. Chart: `evals/investigation/benchmarks/output/real_pr_verifier_impact.png`.
- **ReviewBench 219-PR progression** (`reviewbench-219-det-2026-12-26.json`, `reviewbench-219-det-v2-2026-12-26.json`, `reviewbench-219-gemma4-dec26.json`, `reviewbench-219-gemma4-v2.json`, `reviewbench-219-colab-gemma4-q5-2026-12-27.json`): Completed deterministic inline runs cut FPs from `1,958` raw (`43.04%` FDR) to `101` (`det-v1-inline`, `9.29%` FDR) and `88` (`det-v2-inline`, `8.92%` FDR). The `gemma4-v1-projected` bar (`54` FPs / `6.56%` FDR) is a **projection** — both free-tier Colab T4 runs stopped early (`43` FPs on `v2`; `135/210` on Q5: TP kept `24/85`, FP dropped `36/50`). Chart: `evals/investigation/benchmarks/output/reviewbench_219_funnel.png`.
- **Kaggle GLM-4.7-Flash Q6_K v4** (`glm47_10k_forensic.json`, `glm47_q6k_v2_report.json`): `10,000` balanced rows (`22` parse failures, `0` errors) yielded `49.54%` precision, `34.26%` recall, `34.90%` clean FPR, and `40.51%` F1; ReviewBench Phase 1 (`259` unique, `diffIncluded=0`, `5` parse failures) kept `37/150` TP (`24.7%`) and dropped `99/109` FP (`90.8%`).

These offline numbers are published with full limitations on `https://www.scandrix.dev/benchmarks`. They do not substitute for independent head-to-head competitor runs or full-frontier-model evaluations.
