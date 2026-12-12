---
name: scandrix-review
description: Core ScanDrix pull request code review methodology covering security, correctness, AST structure, and actionable remediation patches.
---

# ScanDrix Review

## Goal

Review pull request diffs with high precision to identify real security, correctness, concurrency, and architecture issues with concrete inline fixes.

## Review Principles

1. **Evidence First**: Report only findings directly grounded in the diff and surrounding AST/codebase context.
2. **High Signal-to-Noise**: Skip formatting nitpicks; focus on vulnerabilities, correctness bugs, resource leaks, and broken invariants.
3. **Actionable Patches**: Provide drop-in, syntactically valid remediation diffs scoped strictly to the changed behavior.
4. **Rule Compliance**: Enforce active workspace and repository Drixy Rules consistently across changed files.
5. **Business Validation Separation**: Keep code defect checks distinct from ticket/acceptance-criteria alignment checks (`scandrix-business-rules-validation`).
