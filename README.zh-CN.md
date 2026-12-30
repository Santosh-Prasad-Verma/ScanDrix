<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — 开源 AI 代码审查与安全门禁</h1>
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
  <a href="./README.md">English</a> ·
  <a href="./README.hi.md">हिन्दी</a> ·
  <a href="./README.es.md">Español</a> ·
  <strong>简体中文</strong> ·
  <a href="./README.ja.md">日本語</a> ·
  <a href="./README.fr.md">Français</a> ·
  <a href="./README.de.md">Deutsch</a> ·
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>面向每个 pull request 的快速、开源 AI 代码审查与 SAST 安全门禁。你的代码，你的 LLM，你的规则。</strong></div>

<br />

<div align="center">
  ScanDrix 可审查 GitHub、GitLab、Bitbucket、Azure DevOps 和 Forgejo 上的 pull request。
  支持使用 Docker、Kubernetes 或自建 LLM（Ollama / vLLM / BYOK）自托管部署，也可以直接使用 ScanDrix Cloud。
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">官网</a> ·
  <a href="https://discord.gg/scandrix">社区</a> ·
  <a href="https://docs.scandrix.dev">文档</a> ·
  <strong><a href="https://app.scandrix.dev">试用 ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">自托管指南</a></strong>
</div>

## 60 秒自托管快速开始

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## 为什么团队选择 ScanDrix

- **模型无关**：支持 Claude、GPT、Gemini、DeepSeek、Llama、Mistral、Groq、vLLM、Ollama 或任意兼容 OpenAI 的端点。
- **LLM 成本零加价**：直接使用你自己的供应商凭证（BYOK），或按供应商成本购买预付费 ScanDrix Credits，无隐藏溢价。
- **学习你的代码上下文**：Drixy 会适应你的仓库架构、AST 符号图、规范标准和工作流。
- **规则由你制定**：用自然语言或 `.scandrix.yml` 定义自定义 Drixy 审查规则，并按组织、仓库或文件路径限定作用域。
- **隐私与安全**：源代码绝不用于训练基础模型；通过 PostgreSQL 行级安全（`FORCE RLS`）实现租户隔离；密钥使用 AES-256-GCM（`KMS`）加密；支持自托管或隔离网络（air-gapped）运行器。自托管实例每个 UTC 日仅发送一次仅包含汇总计数的匿名心跳——不含代码、名称或标识符。可通过 `SCANDRIX_TELEMETRY_DISABLED=true` 退出。详见[数据处理](https://docs.scandrix.dev/how-to-use/security/data-handling)。
- **原生 Git 工作流**：直接在 GitHub、GitLab、Bitbucket、Azure DevOps 和 Forgejo 的 PR 中工作。
- **CI/CD 与 MCP 就绪**：在团队工作流中集成 AST + LLM 策略门禁、Drixy 规则和 Model Context Protocol (MCP) 工具。
- **运营影响**：跟踪 Cockpit 交付指标、DORA 汇总、Drixy Rule 有效性以及 pull request 中未解决的发现项。

## 自托管 AI 代码审查、BYOK 与 MCP 亮点

<details>
  <summary><strong>🔑 自带密钥（Bring Your Own Key）</strong></summary>
<br />
连接你自己的供应商凭证并选择驱动 ScanDrix 审查的模型：OpenAI、Anthropic、Google Gemini、Vertex AI、Amazon Bedrock、Azure OpenAI、OpenRouter、Groq、DeepSeek、Novita、Moonshot、Mistral，或自托管的 vLLM 与 Ollama 端点。凭证使用 AES-256-GCM 加密，供应商账单直接走你的账户，无 LLM 加价。

<br />
<br />

了解更多请参阅 [BYOK 指南](https://docs.scandrix.dev/how-to-use/byok)。

</details>

<br />

<details>
  <summary><strong>📈 Token 用量</strong></summary>
<br />
跟踪 AI 代码审查中的 Token 消耗，查看按仓库划分的成本驱动因素，配置支出护栏与突发上限，让模型用量随着团队推广保持可预测。

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules 让团队可以用自然语言（在控制台或 <code>.scandrix.yml</code> / <code>.drixy/rules</code> 中）定义审查和安全指令，并应用到组织、仓库、路径模式或全局规则源。Drixy 在审查 pull request 时将这些规则作为上下文，并支持在正式启用前通过针对历史 PR 的 Dry Runs 预览规则影响。

<br />
<br />

了解更多请参阅 [Drixy Rules 指南](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules)。

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit 帮助团队在整个组织范围内跟踪 ScanDrix 审查覆盖率、DORA 工程指标、PR 周期时间、合并队列就绪度、Drixy Rule 命中率以及交付流水线健康状况。

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
按状态、严重程度、类别和仓库自动跟踪已关闭 pull request 中未采纳的建议，并在后续 PR 完成修复时由 Drixy 自动标记为已解决。

</details>

## 开始使用

选择最适合你的方式使用 ScanDrix。

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ 试用 ScanDrix Cloud</h3>
      无需管理基础设施，几分钟内即可通过 BYOK 或 ScanDrix Credits 开始审查 pull request，并获取 Cockpit 交付指标。
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">创建免费账户</a> ·
      <a href="https://www.scandrix.dev/pricing">查看定价</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 自托管 ScanDrix</h3>
      使用 Docker Compose、Kubernetes 或 AWS ECS Terraform 部署，集成 GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo 以及 Ollama/vLLM。
      <br />
      <sub>配置要求：≥ 4 vCPU、8 GB RAM、PostgreSQL 16（<code>pgvector</code>）、Redis 和 RabbitMQ。</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">安装指南</a> ·
      <a href="https://www.scandrix.dev/book">预约演示</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 浏览文档</h3>
      连接仓库、配置 BYOK 或本地模型、编写自定义 Drixy Rules，并查看安全与 DORA 分析报告。
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">快速开始</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ 本地贡献</h3>
      在本地运行 Go 后端 API、worker、webhook 网关和依赖服务：
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">贡献指南</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">快速开始文档</a>
    </td>
  </tr>
</table>

## 仓库结构

ScanDrix 采用模块化 Go monorepo（`github.com/scandrix/backend`）结构，并配合独立的前端仓库（`ScanDrix-Dashboard`）与官网/文档仓库（`ScanDrix-website`）。

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST API 服务器
│   ├── server/           # 组合控制平面二进制文件（Docker 入口）
│   ├── worker/           # 审查流水线消费者、定时任务调度器与 outbox 中继
│   ├── webhooks/         # Git 供应商 webhook 签名校验与接收网关
│   └── mcp-manager/      # MCP 连接目录与 OAuth 管理器
├── internal/
│   ├── review/           # 16 阶段 PR 审查流水线与验证框架
│   ├── agentharness/     # 供应商无关的多评论者智能体循环
│   ├── llm/              # 多供应商 LLM 网关与加密 BYOK 层
│   ├── platform/         # SCM 适配器（GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo）
│   ├── rules/ & drixy/   # 确定性规则、AST 分析器与 Drixy 规则引擎
│   └── database/         # 支持 PostgreSQL RLS 租户隔离的 pgx/v5 仓库层
├── migrations/           # SQL 迁移（001–101）与最小权限运行时角色脚本
├── skills/               # 内置 AI 编辑器智能体技能（SKILL.md）
├── evals/                # 离线确定性评估框架
├── monitoring/           # Grafana 仪表盘、SLO 告警与 Axiom APL 指南
└── infra/ & docker/      # AWS Terraform（infra/terraform/）、Compose 与容器配置
```

| 路径 | 用途 |
| --- | --- |
| `cmd/api` & `cmd/server` | 负责认证、组织、Drixy Rules、计费、SSO/SCIM、集成与审查编排的主 Go API。 |
| `cmd/worker` | 负责 PR 审查执行、DORA 汇总、建议解决、outbox 中继与遥测信标的后台消费者。 |
| `cmd/webhooks` | 校验签名并排队接收来自 GitHub、GitLab、Bitbucket、Azure DevOps 和 Forgejo 事件的 webhook 网关。 |
| `internal/review` & `internal/agentharness` | 多阶段 PR 审查流水线、AST 复杂度评分、安全防火墙与对抗式验证循环。 |
| `internal/llm` | 仓库内建 LLM 网关与加密 BYOK 层，支持 20+ 托管及本地推理供应商。 |

完整配置步骤请参阅 [`CONTRIBUTING.md`](./CONTRIBUTING.md) 或[快速开始文档](https://docs.scandrix.dev/how-to-use/quickstart)。

## Community vs. Teams vs. Enterprise

| 功能 | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| 价格 | 免费 | $10/开发者/月 或 $8/开发者/年（₹850/开发者/月 或 ₹680/开发者/年）+ 可选预付费额度 | 定制 |
| 许可证 | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| 部署方式 | 自托管 **或** ScanDrix Cloud | ScanDrix Cloud（14 天免费试用） | 自托管 VPC / 隔离网络 **或** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR 用量 | 使用自有 API 密钥无限 PR | 使用 BYOK 或 ScanDrix Credits 无限 PR | 无限 PR（BYOK、内部 LLM 或 ScanDrix 托管） |
| 工作区成员 | 无限 | 无限（仅对活跃的 AI 审查作者按席位计费） | 无限 |
| Drixy Rules | 最多 10 条激活规则 | 无限 + 全局规则源 | 无限 + 全局规则源 |
| 已连接插件 | 最多 3 个 | 无限 | 无限 |
| Drixy Issues 与 Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode、合并前门禁与已验证修复提交 | ❌ | ✅ | ✅ |
| 工程指标 / Cockpit 与 DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO 与 SCIM 配置 | ❌ | ❌ | ✅ |
| 细粒度 RBAC、审计日志与数据仓库同步 | ❌ | ❌ | ✅ |
| 部署与支持 | Discord 社区支持 | Discord 社区 + 邮件支持 · 优先队列与固定出口 IP | 隔离网络 / 私有 VPC + 专属上线支持与 99.9% SLA |

[对比所有套餐 →](https://www.scandrix.dev/pricing)

## 资源

| 资源 | 说明 |
| --- | --- |
| [官网](https://www.scandrix.dev) | 进一步了解 ScanDrix 的功能与定价。 |
| [文档](https://docs.scandrix.dev) | 安装指南、产品文档与自托管说明。 |
| [ScanDrix Cloud](https://app.scandrix.dev) | 无需管理基础设施即可开始审查 pull request。 |
| [自托管指南](https://docs.scandrix.dev/how-to-deploy/self-hosted) | 在 Docker Compose、Kubernetes 或隔离 VPC 中部署 ScanDrix。 |
| [Discord 社区](https://discord.gg/scandrix) | 提问交流、获取配置帮助并与 ScanDrix 团队联系。 |
| [定价](https://www.scandrix.dev/pricing) | 对比 Community、Teams 与 Enterprise 版本。 |
| [预约演示](https://www.scandrix.dev/book) | 与 ScanDrix 团队沟通配置、自托管或企业需求。 |

## 许可证

ScanDrix 是依据 **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)** 单一许可发布的开源软件。

## 参与贡献

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

我们欢迎在 **AGPL-3.0** 协议下提交任何规模的贡献！

修复拼写错误、改进文档、报告缺陷、提出新功能建议，或为你认为应该存在的功能提交 pull request。本地开发请参见 [`CONTRIBUTING.md`](./CONTRIBUTING.md)。

---

<div align="center">
  <a href="https://www.scandrix.dev/security">安全</a> ·
  <a href="https://www.scandrix.dev/terms">条款</a> ·
  <a href="https://www.scandrix.dev/privacy">隐私</a> ·
  <a href="https://www.scandrix.dev/subprocessors">子处理器</a>
</div>
