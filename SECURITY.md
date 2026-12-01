# Security Policy

The security of ScanDrix and our customers' data is a priority. This policy explains how to report a vulnerability and what you can expect from us.

## Reporting a vulnerability

Please report security vulnerabilities privately to **security@scandrix.dev**. Do not open a public issue, pull request, or discussion for a security bug.

This address is also published in [`docs/security/security.txt`](docs/security/security.txt) and served at <https://scandrix.dev/.well-known/security.txt>.

Please include:

- The affected component (service, binary, or route)
- Steps to reproduce the issue
- The impact you observed

## Our response

- We will acknowledge your report within **3 business days**.
- If the report is valid, we will provide a severity assessment and a remediation plan.
- Fixes are released as a new patch version (see [Supported versions](#supported-versions)).

We ask that you give us a reasonable opportunity to remediate an issue before disclosing it publicly.

## Supported versions

Only the latest release line receives security fixes. Fixes are delivered as a new patch release in the `v*.*.*` tag series. We do not maintain long-term-support branches.

| Version | Supported |
|---|---|
| Latest `v*.*.*` release | Yes |
| Earlier releases | No |

## Scope

**In scope**

- The Go engine and its services in this repository
- The ScanDrix CLI distributed from this repository
- Migrations and infrastructure-as-code under `infra/`
- Deployed multi-tenant behavior, including authentication, authorization, and row-level security

**Out of scope**

- Findings that require an already-compromised host or an already-leaked credential
- Automated scanner output with no demonstrated impact or proof of concept
- Availability issues in a self-hosted deployment that the operator has not configured

The dashboard and website are maintained in separate repositories with their own reporting routes.

## Exposed credentials

If a secret is committed to this repository, treat it as compromised and rotate it at the provider immediately. Removing the line does not remove it from git history.

Secret scanning with [Gitleaks](https://github.com/gitleaks/gitleaks) runs on every push and across the full history on a schedule.

## Security practices

- Credentials are read from the environment and never committed.
- Static analysis (`gosec`, `govulncheck`, `golangci-lint`) and container image scanning (Trivy) run in CI.
- Tenant isolation is enforced with database row-level security and covered by tests that run under a least-privilege role.
- CI workflows declare explicit `permissions`, and Terraform plan runs only from trusted refs.

## Related documents

- [Incident response](docs/security/INCIDENT_RESPONSE.md)
- [Threat model](docs/security/threat-model.md)
- [AI data boundaries](docs/security/AI_DATA_BOUNDARIES.md)
- [Egress allowlist](docs/security/egress-allowlist.md)
- [Privacy policy](docs/security/PRIVACY_POLICY.md)
- [Security whitepaper](docs/security/security-whitepaper.md)
- [Subprocessors](docs/security/SUBPROCESSORS.md)