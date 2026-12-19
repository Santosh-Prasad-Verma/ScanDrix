# Benchmark dataset status

`sdrx_golden_benchmark.json` is a synthetic fixture set with 8 seeded-defect cases and 8 intended-clean cases. Its repository names, pull request numbers, diffs, and annotations are illustrative and are not independently verified real-world examples.

Use this file only to test evaluator mechanics and deterministic review wiring. It is not a representative model-quality benchmark and must not be used to claim production precision, recall, or false-positive rates. Ground-truth annotations must never be included in the prompt sent to a model.

To run the deterministic Go regression suite:

```bash
make eval
```

This target uses stubbed responses and does not call a live model. For model-quality measurement, create a separately reviewed, licensed public or sanitized corpus, capture predictions using the exact production prompt and model without exposing labels, and have reviewers adjudicate matched and unmatched findings.
