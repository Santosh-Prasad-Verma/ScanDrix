---
name: scandrix-rules
description: Enforce and evaluate ScanDrix organization and repository rules during pull request reviews and quality gates.
---

# ScanDrix Organization Rules

## Overview

ScanDrix Rules are automated security, quality, compliance, and architectural policies evaluated across pull request changes during review passes and pre-merge quality gates. They ensure codebase consistency, guard against common vulnerabilities (OWASP, secret leaks), and enforce team architecture conventions.

## Structure of a ScanDrix Rule

A ScanDrix Rule consists of:
- **Repository Scope**: Organization-wide (`global`), repository-level, or directory/path-scoped.
- **Title**: A concise title that captures the intent of the rule.
- **Pattern / Instructions**: The regex, AST matcher, or natural-language review instruction evaluated during review.
- **Severity**:
  - `LOW`: Informational suggestion. Does not block merge.
  - `MEDIUM`: Quality or style warning. Default severity.
  - `HIGH`: Security, reliability, or correctness issue. Requires approval or fix.
  - `CRITICAL`: Severe security flaw, secret leak, or breaking change. Hard gate on PR merge.
- **Scope**: `file` (per-file basis) or `pull_request` (evaluated on overall PR context).
- **Path**: Optional glob pattern limiting file evaluation (e.g. `apps/api/**`). Default `**/*`.

Rules can be managed in the ScanDrix dashboard under **Rules** / **Code review → Drixy Rules** or via centralized repository configuration (`scandrix-config.yml` and `.drixy-rules/`).
