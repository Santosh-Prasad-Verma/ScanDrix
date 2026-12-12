---
name: scandrix-centralized-config
description: Manage organization-wide centralized code review configuration and Drixy Rules as code through a designated governance repository.
---

# ScanDrix Centralized Configuration

## Overview

Centralized configuration allows engineering organizations to manage their ScanDrix review policies, security rules, and architectural standards in a single git repository, providing a unified single source of truth across all repositories and teams.

The configuration files (rules, severities, file exclusions) are versioned as code. Changes are proposed via pull request in the ScanDrix dashboard (`Code review -> General -> Configure centralized config`), allowing security leads to review rule modifications before they take effect across the fleet.

When centralized config is active:
- Merging a PR to the default branch of the governance repository triggers an automatic webhook sync in ScanDrix.
- Teams maintain transparent version control over their quality gates.
- Manual sync can be triggered from the Centralized Config modal in the dashboard.
