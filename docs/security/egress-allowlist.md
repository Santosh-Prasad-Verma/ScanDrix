# Self-Hosted Network Egress Allowlist

For strict firewall or VPC environments running self-hosted ScanDrix, allow outbound HTTPS (`443`) traffic **only** to the integrations your deployment enables. Setting `AIR_GAPPED=true` blocks external public AI and telemetry egress when running fully local models.

| Category | Destination Domains / Endpoints | Purpose | Optional / Condition |
| :--- | :--- | :--- | :--- |
| **Source Control (SCM)** | `api.github.com`, `github.com`, `gitlab.com` *(or internal GitLab)*, `api.bitbucket.org`, `dev.azure.com`, `vssps.dev.azure.com`, internal Forgejo URL | PR diffs, comments, commit statuses, OAuth | Required for connected SCM |
| **Project Management & Chat** | `api.atlassian.com`, `api.linear.app`, `slack.com`, `graph.microsoft.com` | Jira, Linear, Slack, Microsoft Teams integrations | Optional (only if connected) |
| **LLM Inference (Cloud BYOK)** | `api.openai.com`, `api.anthropic.com`, `generativelanguage.googleapis.com`, `*.aiplatform.googleapis.com`, `bedrock-runtime.*.amazonaws.com`, `*.openai.azure.com`, `openrouter.ai`, `api.novita.ai`, `api.moonshot.ai`, `api.z.ai`, `api.mistral.ai`, `api.groq.com` | AI code review, rules & fix synthesis | Bypassed when using local Ollama/vLLM or `AIR_GAPPED=true` |
| **Vulnerability Feeds** | `api.osv.dev`, `services.nvd.nist.gov`, `api.first.org` *(EPSS)*, `index.crates.io`, `registry.npmjs.org`, `pypi.org` | Dependency CVE & advisory enrichment | Optional offline/cached in air-gapped mode |
| **Cloud Sandboxes** | `api.e2b.dev`, `49983-*.e2b.dev`, `api.vercel.com` | Remote ephemeral code sandbox execution | Only when remote sandbox tokens configured |
| **Cloud KMS (CMEK)** | `kms.<region>.amazonaws.com`, `cloudkms.googleapis.com`, `*.vault.azure.net`, internal HashiCorp Vault URL | Customer-Managed Encryption Key wrap/unwrap | Only when external CMEK enabled |
| **Telemetry & Alerting** | `telemetry.scandrix.dev` (`/v1/heartbeat`), Sentry / Axiom / OTLP / SMTP endpoints | Anonymous daily heartbeat & configured logging | Heartbeat disabled with `SCANDRIX_TELEMETRY_DISABLED=true` |

> **Air-Gap Recommendation:** For air-gapped deployments, combine `AIR_GAPPED=true`, `SCANDRIX_TELEMETRY_DISABLED=true`, internal GitLab/Forgejo, local `openai_compatible` inference (vLLM/Ollama), and Podman/Docker sandbox containers on the private cluster.
