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
