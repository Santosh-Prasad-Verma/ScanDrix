---
name: scandrix-pr-suggestions-resolver
description: Triage and resolve ScanDrix pull request review suggestions against PR intent and codebase safety guarantees.
---

# ScanDrix PR Suggestions Resolver

## Overview

Evaluate pull request review suggestions in context, prioritize real security and correctness fixes, apply minimal verified patches, and validate with build/tests.

## Workflow

### 1) Inspect the Suggestion and PR Intent
- Confirm the pull request objective and surrounding code context.
- Prioritize security fixes (SQL injection, XSS, auth/tenant isolation, exposed secrets) and correctness bugs.
- Dismiss or explain suggestions that are out of scope or false positives.

### 2) Apply Fixes Incrementally
- Make targeted changes per accepted suggestion without breaking unrelated callers.

### 3) Validate with Tests
- Run the relevant project build and test suite for the modified files and report results accurately.
