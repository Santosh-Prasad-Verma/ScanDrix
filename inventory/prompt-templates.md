# ScanDrix Prompt Templates Inventory

- Path: `internal/prompts/` and `internal/review/orchestrator/`
- Triage Prompt: Determines PR relevance, scope, and routing
- Logic Review Prompt: Semantic analysis of diff hunks and state mutations
- Security Review Prompt: OWASP Top 10, CWE detection, secret leakage
- Performance Review Prompt: Algorithmic complexity, DB N+1 queries, memory leaks
- Synthesis / Judge Prompt: Deduplicates findings and resolves agent conflicts
- Input Sanitation: Untrusted PR code is wrapped in strict XML boundary tags with markdown escaping to prevent prompt injection.
