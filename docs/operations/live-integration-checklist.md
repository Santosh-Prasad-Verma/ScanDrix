# Weeks 2–4 Live Integration Proof & Enterprise Readiness Tracker

Execute every live smoke test **against staging only** (never production customer data). Never paste keys, tokens, or webhook secrets into this file — record only date, environment, test actor, and pass/fail evidence.

## Live Integration Smoke Matrix (Weeks 2–4)

| Area | Staging Setup | Test Cases to Prove | Expected Evidence | Status |
|---|---|---|---|---|
| **SAML / OIDC SSO & SCIM 2.0** | Free developer tenant (Okta Developer, Auth0, or Microsoft Entra ID) | DNS TXT domain verification; SSO login with `enforce_mfa` enabled; wrong-Issuer SAML ACS rejected; SCIM user create, update, group sync, and deprovision revoking access | Dated screenshot/log of rejected bad Issuer, successful SSO login, and revoked session after SCIM deprovision | PENDING |
| **Stripe & Razorpay (test mode)** | Official test-mode keys + Stripe CLI / webhook tunnel pointed at staging | Checkout succeeds; invalid webhook signature returns 401/400; duplicate webhook delivery is idempotent; Razorpay GST invoice rounding matches integer minor units; cancellation/refund updates workspace entitlements | Webhook delivery IDs, DB ledger count unchanged on replay, reconciled invoice totals | PENDING |
| **E2B Sandbox & Live LLM Providers** | Push `.github/workflows/ai-evals.yml` and dispatch; configure staging LLM & E2B keys on a dedicated test GitHub repo | `ai-evals.yml` passes; open a test PR containing a seeded vulnerability; confirm finding posted to PR + E2B sandbox completes/cleans up; confirm outbound webhook fires | GHA run URL, test PR URL, finding provenance check | PENDING |
| **SMTP & SIEM / Outbound Webhooks** | Real test domain on Resend/Brevo; configure `/organization/webhooks` to a staging collector/receiver | Transactional email arrives with SPF/DKIM/DMARC passing; outbound webhook delivers with valid `X-ScanDrix-Signature: sha256=...` HMAC and delivery log entry; retry/backoff verified on 500 response | Email header pass results, receiver HMAC verification log, dashboard delivery table screenshot | PENDING |
| **JetBrains Plugin (JDK 21)** | Push `.github/workflows/jetbrains-plugin.yml` and dispatch (already pinned to `java-version: '21'`) or install Temurin JDK 21 locally | `./gradlew --no-daemon test compileKotlin buildPlugin` passes on JDK 21 (covering `jetbrains-plugin/src/test/kotlin/dev/scandrix/jetbrains/`) | GHA run URL and packaged plugin zip artifact | PENDING |

## Parallel / Later Track

### SOC 2 Type I / II (start in parallel once enterprise pipeline warrants it)
- [ ] Select compliance automation platform (Vanta, Drata, or Secureframe) and connect AWS, GitHub, Neon, Doppler, IdP, and Sentry.
- [ ] Enforce GitHub branch protection + required PR reviews on `main`, SSO/MFA on all vendor accounts, MDM/disk encryption, least-privilege IAM, quarterly access reviews, and vendor/subprocessor inventory.
- [ ] Keep `security-audit.yml`, `secret-scan.yml`, `docker-build-scan.yml`, `CodeQL`, and `neon-backup-restore.yml` green on schedule as continuous audit evidence.
- [ ] Engage an accredited CPA firm for **Type I** (control design point-in-time) followed by a **Type II** observation period (typically 3–6+ months).

### Physical Multi-Region DB Cells (defer until a contract requires DB-row residency)
- Current repo already supports workspace KMS bindings (`internal/database/kms_bindings_store.go`), regional AI routing, and `data_sovereignty_config` (`/sovereignty`, enforced in `internal/api/services/deep_scan_runner.go`).
- Trigger build only when a signed/late-stage contract requires PostgreSQL rows themselves stored inside EU/IN/US:
  1. Immutable `data_region` column on workspaces + minimal global workspace→region routing directory.
  2. Separate Neon/Postgres, Redis, and S3/R2 buckets per region (`us-east-1`, `eu-central-1`, `ap-south-1`).
  3. Go `TenantPoolRouter` selecting the regional `database.Client` pool + regional worker/outbox deployments.
  4. Regional ingress pinning (`eu.app.*` / `in.app.*`) and per-region backup/restore drills.
