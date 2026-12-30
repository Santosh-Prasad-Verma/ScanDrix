<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Open-Source AI Code Review &amp; Security Gate</h1>
</div>

<div align="center">
  <a href="https://makeapullrequest.com">
    <img alt="PRs Welcome" src="https://img.shields.io/badge/PRs-welcome-darkgreen.svg?style=shields" />
  </a>
  <a href="https://github.com/Santosh-Prasad-Verma/ScanDrix" target="_blank">
    <img src="https://img.shields.io/github/stars/Santosh-Prasad-Verma/ScanDrix" alt="GitHub Stars" />
  </a>
  <a href="./LICENSE">
    <img src="https://img.shields.io/badge/license-AGPLv3-red" alt="License: AGPL-3.0" />
  </a>
</div>

<br />

<div align="center">
  <strong>English</strong> ·
  <a href="./README.hi.md">हिन्दी</a> ·
  <a href="./README.es.md">Español</a> ·
  <a href="./README.zh-CN.md">简体中文</a> ·
  <a href="./README.ja.md">日本語</a> ·
  <a href="./README.fr.md">Français</a> ·
  <a href="./README.de.md">Deutsch</a> ·
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>Fast, open-source AI code review &amp; SAST security gate for every pull request. Your code, your LLM, your rules.</strong></div>

<br />

<div align="center">
  ScanDrix reviews pull requests on GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo.
  Self-host with Docker, Kubernetes, or your own LLM (Ollama / vLLM / BYOK), or use ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Website</a> ·
  <a href="https://discord.gg/scandrix">Community</a> ·
  <a href="https://docs.scandrix.dev">Docs</a> ·
  <strong><a href="https://app.scandrix.dev">Try ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Self-Host Guide</a></strong>
</div>

## 60-Second Self-Hosted Quickstart

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Why Teams Choose ScanDrix

- **Model Agnostic**: Use Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama, or any OpenAI-compatible endpoint.
- **Zero Markup on LLM Costs**: Use your own provider credentials (BYOK) directly or prepaid ScanDrix Credits at provider cost. No hidden multipliers.
- **Learns from Your Context**: Drixy adapts to your repository architecture, AST symbol graph, standards, and workflow.
- **You Set the Rules**: Define custom Drixy review rules in plain language or `.scandrix.yml` and scope them across orgs, repos, or file paths.
- **Privacy & Security**: Source code is never used to train foundation models, tenant isolation is enforced with PostgreSQL Row-Level Security (`FORCE RLS`), secrets are AES-256-GCM encrypted (`KMS`), and self-hosted or air-gapped runners are supported. Self-hosted instances send one anonymous heartbeat per UTC day with aggregated counters only — no code, names, or identifiers. Opt out with `SCANDRIX_TELEMETRY_DISABLED=true`. See [Data Handling](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Native Git Workflow**: Works directly in PRs with GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo.
- **CI/CD & MCP Ready**: Integrate AST + LLM policy gates, Drixy rules, and Model Context Protocol (MCP) tooling across your team workflows.
- **Operational Impact**: Track Cockpit delivery metrics, DORA rollups, Drixy Rule effectiveness, and unresolved findings across pull requests.

## Self-Hosted AI Code Review, BYOK & MCP Highlights

<details>
  <summary><strong>🔑 Bring Your Own Key</strong></summary>
<br />
Connect your own provider credentials and choose the models behind ScanDrix reviews: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral, or self-hosted vLLM and Ollama endpoints. Credentials are encrypted with AES-256-GCM, and provider billing stays directly under your account without LLM markups.

<br />
<br />

Learn more in the [BYOK Guide](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Token Usage</strong></summary>
<br />
Track token consumption across AI code reviews, inspect per-repository cost drivers, configure spend guardrails and burst limits, and keep model usage predictable as adoption grows.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules let teams define review and security instructions in plain language (from the dashboard or <code>.scandrix.yml</code> / <code>.drixy/rules</code>) and apply them across organizations, repositories, path patterns, or global rule sources. Drixy uses those rules as context when reviewing pull requests and lets you preview rule impact with Dry Runs against historical PRs before enforcement.

<br />
<br />

Learn more in the [Drixy Rules Guide](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit helps teams track ScanDrix review coverage, DORA engineering metrics, PR cycle time, merge queue readiness, Drixy Rule hit rates, and delivery pipeline health across the organization.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Automatically track unimplemented suggestions from closed pull requests by status, severity, category, and repository, and let Drixy automatically mark them resolved when a fix lands in a future PR.

</details>

## Get Started

Choose the workflow that matches how you want to use ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ Try ScanDrix Cloud</h3>
      Start reviewing pull requests in minutes with zero infrastructure management, BYOK or ScanDrix Credits, and Cockpit delivery metrics.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Create a free account</a> ·
      <a href="https://www.scandrix.dev/pricing">View pricing</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 Self-Host ScanDrix</h3>
      Deploy on Docker Compose, Kubernetes, or AWS ECS Terraform with GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo, and Ollama/vLLM.
      <br />
      <sub>Requires ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis, and RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Installation guide</a> ·
      <a href="https://www.scandrix.dev/book">Schedule a demo</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Explore Documentation</h3>
      Connect repositories, configure BYOK or local models, write custom Drixy Rules, and inspect security &amp; DORA analytics.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Quickstart</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Contribute Locally</h3>
      Run the Go backend API, worker, webhooks gateway, and backing services locally:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Contributing guide</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Quickstart docs</a>
    </td>
  </tr>
</table>

## Repository Structure

ScanDrix is organized around a modular Go monorepo (`github.com/scandrix/backend`) alongside sibling frontend (`ScanDrix-Dashboard`) and marketing/docs (`ScanDrix-website`) repositories.

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST API server
│   ├── server/           # Combined control-plane binary (Docker entrypoint)
│   ├── worker/           # Review pipeline consumer, cron scheduler & outbox relay
│   ├── webhooks/         # Git provider webhook signature verifier & ingestion
│   └── mcp-manager/      # MCP connection catalog & OAuth manager
├── internal/
│   ├── review/           # 16-stage PR review pipeline & verification harness
│   ├── agentharness/     # Provider-agnostic multi-critic agent loop
│   ├── llm/              # Multi-provider LLM gateway & encrypted BYOK layer
│   ├── platform/         # SCM adapters (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Deterministic rules, AST analyzers & Drixy rule engine
│   └── database/         # pgx/v5 repositories with PostgreSQL RLS tenant isolation
├── migrations/           # SQL migrations (001–101) & least-privilege runtime role scripts
├── skills/               # Bundled AI editor agent skills (SKILL.md)
├── evals/                # Offline deterministic evaluation harness
├── monitoring/           # Grafana dashboards, SLO alerts & Axiom APL guides
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose & container configs
```

| Path | Purpose |
| --- | --- |
| `cmd/api` & `cmd/server` | Main Go API for auth, organizations, Drixy Rules, billing, SSO/SCIM, integrations, and review orchestration. |
| `cmd/worker` | Background consumer for PR review execution, DORA rollups, suggestion resolution, outbox relay, and telemetry beacon. |
| `cmd/webhooks` | Webhook ingestion gateway verifying signatures and queuing events from GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo. |
| `internal/review` & `internal/agentharness` | Multi-stage PR review pipeline, AST complexity scoring, security firewall, and adversarial verifier loop. |
| `internal/llm` | In-repo LLM gateway and encrypted BYOK layer supporting 20+ hosted and local inference providers. |

For full setup instructions, follow [`CONTRIBUTING.md`](./CONTRIBUTING.md) or the [Quickstart Docs](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Feature | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Price | Free | $10/dev monthly or $8/dev annual (₹850/dev monthly or ₹680/dev annual) + optional prepaid credits | Custom |
| License | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Hosting | Self-hosted **or** ScanDrix Cloud | ScanDrix Cloud (14-day free trial) | Self-hosted VPC / air-gapped **or** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR usage | Unlimited PRs using your own API key | Unlimited PRs using BYOK or ScanDrix Credits | Unlimited PRs (BYOK, internal LLM, or ScanDrix-managed) |
| Workspace members | Unlimited | Unlimited (seat billed only for active AI review authors) | Unlimited |
| Drixy Rules | Up to 10 active rules | Unlimited + Global Rule Sources | Unlimited + Global Rule Sources |
| Connected plugins | Up to 3 | Unlimited | Unlimited |
| Drixy Issues & Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, Pre-Merge Gates & Verified Fix Commits | ❌ | ✅ | ✅ |
| Engineering Metrics / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & SCIM Provisioning | ❌ | ❌ | ✅ |
| Granular RBAC, Audit Logs & Data Warehouse Sync | ❌ | ❌ | ✅ |
| Deployment & Support | Discord Community Support | Discord Community + Email Support · Priority queue & Fixed egress IP | Air-gapped / Private VPC + Dedicated onboarding & 99.9% SLA |

[Compare all plans →](https://www.scandrix.dev/pricing)

## Resources

| Resource | Description |
| --- | --- |
| [Website](https://www.scandrix.dev) | Learn more about ScanDrix, capabilities, and pricing. |
| [Documentation](https://docs.scandrix.dev) | Setup guides, product docs, and self-hosting instructions. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Start reviewing pull requests without managing infrastructure. |
| [Self-Host Guide](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Deploy ScanDrix in Docker Compose, Kubernetes, or air-gapped VPCs. |
| [Discord Community](https://discord.gg/scandrix) | Ask questions, get setup help, and talk with the ScanDrix team. |
| [Pricing](https://www.scandrix.dev/pricing) | Compare Community, Teams, and Enterprise editions. |
| [Schedule a Demo](https://www.scandrix.dev/book) | Talk with the ScanDrix team about setup, self-hosting, or enterprise needs. |

## License

ScanDrix is single-licensed open-source software released under the **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Contributing

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

We welcome contributions of all sizes under **AGPL-3.0**!

Fix a typo, improve the docs, report a bug, suggest a feature, or open a pull request for something you think should exist. See [`CONTRIBUTING.md`](./CONTRIBUTING.md) to get started locally.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Security</a> ·
  <a href="https://www.scandrix.dev/terms">Terms</a> ·
  <a href="https://www.scandrix.dev/privacy">Privacy</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Subprocessors</a>
</div>
