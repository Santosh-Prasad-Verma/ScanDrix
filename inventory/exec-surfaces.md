# ScanDrix Code Execution & Subprocess Surfaces

1. `git clone / git diff`: Invoked via internal git wrapper with `pathguard.ValidateSafePath` and `netguard` DNS/IP filtering.
2. AST Parsers: Pure Go tree parsers in `internal/codeanalysis/` without shell execution.
3. Linters / Static Analyzers: Executed inside isolated E2B micro-sandboxes or null-sandboxes.
4. LLM Response Eval: Strictly unmarshaled into Go structs (`models.ReviewFinding`); never executed via `eval()` or shell.
