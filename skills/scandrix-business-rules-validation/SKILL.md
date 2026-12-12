---
name: scandrix-business-rules-validation
description: Validate pull request changes against linked task requirements, acceptance criteria, and business rules from Jira, Linear, or GitHub Issues.
license: MIT
metadata:
    author: ScanDrix
    version: '1.0'
---

# ScanDrix Business Rules Validation

## Goal

Validate pull request changes against linked task requirements or issue tracker acceptance criteria (Jira, Linear, GitHub Issues).

## Evaluation Criteria

1. **Requirement Mapping**: Match every acceptance criterion or functional requirement in the linked issue/PR description against changed files and implementation behavior.
2. **Gap Detection**: Highlight missing validations, incomplete flows, or unimplemented edge cases clearly.
3. **Verdict Clarity**: Separate business-requirement fulfillment from general code security/quality findings.
