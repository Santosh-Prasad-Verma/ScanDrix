<p align="center">
  <img alt="ScanDrix" src="./assets/ScanDrix_logo_img3.png" />
</p>

<p align="center">
   <a href="https://makeapullrequest.com">
      <img alt="PRs Welcome" src="https://img.shields.io/badge/PRs-welcome-darkgreen.svg?style=shields" />
   </a>
   <a href="https://github.com/Santosh-Prasad-Verma/ScanDrix" target="_blank">
      <img src="https://img.shields.io/github/stars/Santosh-Prasad-Verma/ScanDrix" alt="GitHub Stars" />
   </a>
   <a href="./LICENSE">
      <img src="https://img.shields.io/badge/license-AGPLv3-red" alt="License: AGPL-3.0" />
   </a>
</p>

<p align="center"><strong>Open source AI code review and security gate you can self-host, with the LLM you choose.</strong></p>

<p align="center">
   ScanDrix reviews pull requests on GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo.
   Run it on your own servers or use ScanDrix Cloud.
</p>

---

<p align="center">
   <a href="https://www.scandrix.dev">Website</a> ·
   <a href="https://discord.gg/scandrix">Community</a> ·
   <a href="https://docs.scandrix.dev">Docs</a> ·
   <a href="https://docs.scandrix.dev/how-to-use/cli">CLI Docs</a> ·
   <strong><a href="https://app.scandrix.dev">Try ScanDrix Cloud</a></strong> ·
   <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Self-Host Guide</a></strong>
</p>

## Why Teams Choose ScanDrix

- **Model Agnostic**: Use Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama, or any OpenAI-compatible endpoint.
- **Zero Markup on LLM Costs**: Use your own provider credentials (BYOK) directly or prepaid ScanDrix Credits at provider cost. No hidden multipliers.
- **Learns from Your Context**: Drixy adapts to your repository architecture, AST symbol graph, standards, and workflow.
- **You Set the Rules**: Define custom Drixy review rules in plain language or `.scandrix.yml` and scope them across orgs, repos, or file paths.
- **Privacy & Security**: Source code is never used to train foundation models, tenant isolation is enforced with PostgreSQL Row-Level Security (`FORCE RLS`), secrets are AES-256-GCM encrypted (`KMS`), and self-hosted or air-gapped runners are supported. Self-hosted instances send one anonymous heartbeat per UTC day with aggregated counters only — no code, names, or identifiers. Inspect with `scandrix telemetry preview` or opt out with `SCANDRIX_TELEMETRY_DISABLED=true`. See [Data Handling](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Native Git Workflow**: Works directly in PRs with GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo.
- **CLI + CI/CD Ready**: Run local AST + LLM reviews, Bubble Tea TUI checks, git hooks, and MCP tooling on your workstation and in pipelines.
- **Operational Impact**: Track Cockpit delivery metrics, DORA rollups, Drixy Rule effectiveness, and unresolved findings across pull requests.

## Product Highlights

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
Cockpit helps teams measure ScanDrix review effectiveness, DORA engineering metrics, Drixy Rule hit rates, repository hotspots, and delivery pipeline health across the organization.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Automatically track unimplemented suggestions from closed pull requests by status, severity, category, and repository, and let Drixy automatically mark them resolved when a fix lands in a future PR.

</details>

<br />

<details>
  <summary><strong>🔎 See Drixy reviewing a pull request</strong></summary>
<br />
Drixy goes beyond simple diff summaries. It combines Tree-Sitter/AST call-graph context, deterministic security guards, and multi-critic adversarial verification to catch real bugs, group cross-file issues cleanly, and suggest concrete fixes directly in pull requests.

<br />
<br />

<p align="center">
  <img
    src="./assets/drixy_review_example.png"
    alt="Drixy grouping multi-file review findings directly inside a pull request"
    width="700"
  />
</p>

</details>

## Get Started

Choose the workflow that matches how you want to use ScanDrix.

<table>
  <tr>
    <td width="50%">
      <strong>Try ScanDrix Cloud</strong>
      <br />
      Start reviewing pull requests without managing infrastructure.
      <br />
      <br />
      <a href="https://app.scandrix.dev/sign-up">Create a free account</a>
      ·
      <a href="https://www.scandrix.dev/pricing">View pricing</a>
    </td>
    <td width="50%">
      <strong>Self-host ScanDrix</strong>
      <br />
      Run reviews entirely inside your own infrastructure with Docker Compose or Kubernetes Helm.
      Connects to GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo, and supports self-hosted vLLM/Ollama models
      on infrastructure with at least 4 vCPU, 8 GB RAM, PostgreSQL 15+ (pgvector), and RabbitMQ.
      <br />
      <br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Installation guide</a>
      ·
      <a href="https://www.scandrix.dev/book">Schedule a demo</a>
    </td>
  </tr>
  <tr>
    <td width="50%">
      <strong>Use the CLI</strong>
      <br />
      Run AI code reviews from your terminal against a working tree, staged diff,
      branch, or commit.
      <br />
      <br />
      <code>scandrix review</code>
      <br />
      <code>scandrix review --staged</code>
      <br />
      <code>scandrix review --prompt-only</code>
      <br />
      <br />
      <a href="https://docs.scandrix.dev/how-to-use/cli">CLI overview</a>
      ·
      <a href="https://docs.scandrix.dev/how-to-use/cli/commands">Command reference</a>
      ·
      <a href="https://docs.scandrix.dev/how-to-use/cli/ci-cd">CI/CD</a>
    </td>
    <td width="50%">
      <strong>Contribute Locally</strong>
      <br />
      Run the ScanDrix Go backend, worker, webhooks service, CLI, and infrastructure locally.
      <br />
      <br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code>
      <br />
      <code>cd ScanDrix</code>
      <br />
      <code>cp .env.example .env && make docker-up && make build</code>
      <br />
      <br />
      <a href="./CONTRIBUTING.md">Contributing guide</a>
      ·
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
│   ├── cli/              # ScanDrix CLI, Bubble Tea TUI, git hooks & MCP stdio server
│   └── mcp-manager/      # MCP connection catalog & OAuth manager
├── internal/
│   ├── review/           # 16-stage PR review pipeline & verification harness
│   ├── agentharness/     # Provider-agnostic multi-critic agent loop
│   ├── llm/              # Multi-provider LLM gateway & encrypted BYOK layer
│   ├── platform/         # SCM adapters (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Deterministic rules, AST analyzers & Drixy rule engine
│   └── database/         # pgx/v5 repositories with PostgreSQL RLS tenant isolation
├── migrations/           # SQL migrations & least-privilege runtime role scripts
├── skills/               # Bundled AI editor agent skills (SKILL.md)
├── evals/                # Offline deterministic evaluation harness
├── hunk-extension/       # ScanDrix findings panel for Hunk diff viewer
└── infra/ & docker/      # Terraform, Helm/Compose deployments & container configs
```

| Path | Purpose |
| --- | --- |
| `cmd/api` & `cmd/server` | Main Go API for auth, organizations, Drixy Rules, billing, SSO/SCIM, integrations, and review orchestration. |
| `cmd/worker` | Background consumer for PR review execution, DORA rollups, suggestion resolution, outbox relay, and telemetry beacon. |
| `cmd/webhooks` | Webhook ingestion gateway verifying signatures and queuing events from GitHub, GitLab, Bitbucket, Azure DevOps, and Forgejo. |
| `cmd/cli` & `internal/cli` | Terminal binary (`scandrix`) providing local diffs, TUI cockpit, pre-commit/pre-push hooks, and MCP stdio tools. |
| `internal/review` & `internal/agentharness` | Multi-stage PR review pipeline, AST complexity scoring, security firewall, and adversarial verifier loop. |
| `internal/llm` | In-repo LLM gateway and encrypted BYOK layer supporting 20+ hosted and local inference providers. |

For full setup instructions, follow [`CONTRIBUTING.md`](./CONTRIBUTING.md) or the [Quickstart Docs](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Feature | <img src="./assets/drixy/drixy_listening_music.png" alt="Drixy Community" width="110" /><br>Community | <img src="./assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" width="110" /><br>Teams | <img src="./assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" width="110" /><br>Enterprise |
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
| Custom Agents, Heavy Mode & Ultra Review | ❌ | ✅ | ✅ |
| Engineering Metrics / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & SCIM Provisioning | ❌ | ❌ | ✅ |
| Granular RBAC, Audit Logs & Data Warehouse Sync | ❌ | ❌ | ✅ |
| Deployment & Support | Discord Community Support | Discord Community + Email Support · Priority queue & Fixed egress IP | Air-gapped / Private VPC + Dedicated onboarding & 99.9% SLA |

[Compare all plans →](https://www.scandrix.dev/pricing)

## Resources

| Resource | Description |
| --- | --- |
| [Website](https://www.scandrix.dev) | Learn more about ScanDrix, capabilities, and pricing. |
| [Documentation](https://docs.scandrix.dev) | Setup guides, product docs, CLI usage, and self-hosting instructions. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Start reviewing pull requests without managing infrastructure. |
| [Self-Host Guide](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Deploy ScanDrix in Docker Compose, Kubernetes, or air-gapped VPCs. |
| [CLI Docs](https://docs.scandrix.dev/how-to-use/cli) | Run AI code reviews locally, in git hooks, in CI/CD, or via MCP. |
| [Discord Community](https://discord.gg/scandrix) | Ask questions, get setup help, and talk with the ScanDrix team. |
| [Pricing](https://www.scandrix.dev/pricing) | Compare Community, Teams, and Enterprise editions. |
| [Schedule a Demo](https://www.scandrix.dev/book) | Talk with the ScanDrix team about setup, self-hosting, or enterprise needs. |

## License

ScanDrix is single-licensed open-source software released under the **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Contributing

<p align="center">
  <img src="./assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</p>

We welcome contributions of all sizes under **AGPL-3.0**!

Fix a typo, improve the docs, report a bug, suggest a feature, or open a pull request for something you think should exist. See [`CONTRIBUTING.md`](./CONTRIBUTING.md) to get started locally.

---

<p align="center">
  <a href="https://www.scandrix.dev/security">Security</a> ·
  <a href="https://www.scandrix.dev/terms">Terms</a> ·
  <a href="https://www.scandrix.dev/privacy">Privacy</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Subprocessors</a>
</p>
