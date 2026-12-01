# Contributing to ScanDrix

ScanDrix is open-source software released under a single license: the **[GNU Affero General Public License v3.0 (AGPL-3.0)](LICENSE)**. Every file in this repository is governed by [`LICENSE`](LICENSE). This document explains how to contribute to it.

## Table of contents

- [Quick start](#quick-start)
- [Repository layout](#repository-layout)
- [Prerequisites](#prerequisites)
- [Development commands](#development-commands)
- [Branches and commits](#branches-and-commits)
- [Pull requests](#pull-requests)
- [What CI enforces](#what-ci-enforces)
- [Secrets](#secrets)
- [Deployments](#deployments)
- [Adding a dependency](#adding-a-dependency)
- [Reporting security issues](#reporting-security-issues)

---

## Quick start

```bash
cp .env.example .env     # variable names and empty placeholders only
make docker-up           # Postgres + RabbitMQ
make build && make test && make lint
```

If all three gates pass, you're ready to start. Details for each step are below.

---

## Repository layout

This repository holds the **Go engine only**. The frontends live in separate repositories and are not vendored here.

| Repository | Contents |
|---|---|
| `ScanDrix` *(this repo)* | Go services, CLI, migrations, Terraform, CI/CD |
| `ScanDrix-Dashboard` | Next.js dashboard and BFF proxy |
| `ScanDrix-website` | Next.js marketing site and docs |

> [!TIP]
> A cross-cutting change usually needs a PR in more than one repository. Open them in dependency order: **backend first**, so the frontends can consume the new contract.

---

## Prerequisites

| Tool | Needed for |
|---|---|
| Go 1.25+ (see `go.mod`) | Building and testing |
| Docker with Compose | Postgres 16 + pgvector and RabbitMQ, for integration and end-to-end tests |
| `golangci-lint` | The lint gate |
| `node` | Only the Bruno contract tests (`make test-bruno`) |

---

## Development commands

Run all commands from the repository root.

| Command | What it does |
|---|---|
| `make build` | Compile every binary into `./bin` |
| `make test` | Run unit and integration tests |
| `make test-race` | Run the same suite under the race detector |
| `make lint` | Run `go vet` |
| `make env-check` | Validate your local environment against the contract |
| `make docker-up` | Start Postgres and RabbitMQ for database-backed tests |
| `make docker-down` | Stop them |

> [!NOTE]
> Database-backed security tests are **skipped, not failed**, when no database is reachable. Run `make docker-up` before `make test` if you want them to run.

---

## Branches and commits

### Branch names

Use `<type>/<short-description>`:

| Prefix | Use for |
|---|---|
| `feat/` | New functionality |
| `fix/` | Bug fixes |
| `chore/` | Maintenance and config |
| `ci/` | Workflow and pipeline changes |
| `remediation/` | Work tied to a ticket or audit ID, e.g. `remediation/<ticket-or-audit-id>` |

### Commit messages

Use [Conventional Commits](https://www.conventionalcommits.org/) **with a scope**: `type(scope): subject`

```text
feat(audit): remediate production readiness blockers
fix(security): address audit findings F01-F03
ci(workflows): graceful EC2 offline handling
chore(config): set default APP_BASE_URL
```

**Types:** `feat`, `fix`, `ci`, `chore`, `perf`, `docs`, `refactor`, `test`, `revert`. Release notes are generated from commits that start with one of these.

**Scopes** name the area you touched. Common ones are `api`, `auth`, `security`, `ci`, `notifications`, `billing`, `config`, `site` and `skills`.

---

## Pull requests

1. **Branch from `main`.**
2. **Keep the change focused.** Unrelated refactors in the same PR make security review harder, not easier.
3. **Run the local gates:**
   ```bash
   make build && make test && make lint
   ```
4. **Open a PR against `main`** and describe what changed and why.
5. **Add a migration if you change the database.** If the PR adds or alters a table, put the migration under `migrations/` in the same PR.

> [!IMPORTANT]
> **Sensitive areas get deeper review.** If your change touches authentication, authorization, tenant isolation, billing, or the data model, say so explicitly in the PR description.

> [!WARNING]
> **Migration rules.** Migrations must be idempotent. They must not drop or rewrite a column that already holds production data.

### PR checklist

- [ ] Branch is from `main` and the change is focused
- [ ] `make build && make test && make lint` pass locally
- [ ] Commit messages follow Conventional Commits with a scope
- [ ] Migration included in `migrations/` (if the schema changed)
- [ ] Sensitive areas called out in the description (if applicable)
- [ ] No secrets, `.env` files or key material committed
- [ ] Dependent frontend PRs opened, backend first (if applicable)

---

## What CI enforces

Every pull request runs these workflows. **A red one blocks the merge.**

| Workflow | Gate |
|---|---|
| `pr-quality-gate.yml` | `go mod verify`; `go mod tidy` clean; migrations applied; race-detector tests with coverage; all binaries compile |
| `ci.yml` | Lint and unit tests against a real Postgres service |
| `golangci-lint.yml` | `golangci-lint` static analysis |
| `secret-scan.yml` | Gitleaks over history, plus an assertion that no credential-bearing file is tracked |
| `security-audit.yml` | `govulncheck` and `gosec` SAST |
| `docker-build-scan.yml` | Every service image builds and passes a Trivy scan |
| `e2e-matrix.yml` | Postgres and RabbitMQ integration matrix |
| `terraform-plan.yml` | `fmt` and `validate` on untrusted PRs; `plan` only from a trusted ref |

> [!CAUTION]
> `secret-scan.yml` is neither optional nor advisory. If it flags something you believe is a false positive, add an allowlist entry in [`.gitleaks.toml`](.gitleaks.toml) **with a comment explaining why**. Never allowlist a real credential just to turn the scan green.

---

## Secrets

Every credential is read from the environment. **Never commit a real value.**

- Copy `.env.example` to `.env` for local development. The example file contains variable names and empty placeholders only.
- These are git-ignored, and you should not add exceptions for them:
  - `.env`, `.env.*`
  - `*.pem`, `*.key`, `*.p12`
  - Terraform state
  - `*.tfvars`

> [!CAUTION]
> **If a secret is committed, rotate it at the provider immediately.** Deleting the line does not remove it from git history.

---

## Deployments

| Trigger | Result | Workflow |
|---|---|---|
| Push to `main` | Backend image published to GHCR | `docker-publish.yml` |
| Push to `main` | Deploy to the EC2 host | `deploy-ec2.yml` |
| Push to `staging` | Deploy to the staging ECS cluster | `deploy-staging.yml` |
| Published GitHub release | Deploy to the production ECS cluster | `deploy-production.yml` |
| Tag `v*.*.*` | Cross-platform CLI release | `cli-release.yml` |

Production deploys require a GitHub release. The manual production workflow also requires you to type `DEPLOY` in its confirmation field. That field is deliberately empty by default so the gate can actually refuse.

---

## Adding a dependency

```bash
go get <module>@<version>
go mod tidy
```

Always run `go mod tidy` locally before pushing. `pr-quality-gate.yml` fails if it changes `go.mod` or `go.sum`.

Dependabot opens weekly updates for Go modules, GitHub Actions and Docker base images.

---

## Reporting security issues

**Do not open a public issue.** Follow the process in [`SECURITY.md`](SECURITY.md).