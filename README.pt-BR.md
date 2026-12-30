<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Revisão de Código com IA e Gate de Segurança Open-Source</h1>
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
  <a href="./README.zh-CN.md">简体中文</a> ·
  <a href="./README.ja.md">日本語</a> ·
  <a href="./README.fr.md">Français</a> ·
  <a href="./README.de.md">Deutsch</a> ·
  <strong>Português (BR)</strong> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>Revisão de código com IA e gate de segurança SAST rápido e open-source para cada pull request. Seu código, seu LLM, suas regras.</strong></div>

<br />

<div align="center">
  O ScanDrix revisa pull requests no GitHub, GitLab, Bitbucket, Azure DevOps e Forgejo.
  Hospede você mesmo com Docker, Kubernetes ou seu próprio LLM (Ollama / vLLM / BYOK), ou use o ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Site</a> ·
  <a href="https://discord.gg/scandrix">Comunidade</a> ·
  <a href="https://docs.scandrix.dev">Documentação</a> ·
  <strong><a href="https://app.scandrix.dev">Experimentar o ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guia de self-hosting</a></strong>
</div>

## Início rápido self-hosted em 60 segundos

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Por que equipes escolhem o ScanDrix

- **Independente de modelo**: Use Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama ou qualquer endpoint compatível com OpenAI.
- **Zero markup nos custos de LLM**: Use suas próprias credenciais de provedor (BYOK) diretamente ou ScanDrix Credits pré-pagos pelo custo do provedor. Sem multiplicadores ocultos.
- **Aprende com seu contexto**: O Drixy se adapta à arquitetura do seu repositório, ao grafo de símbolos AST, aos padrões e ao fluxo de trabalho da equipe.
- **Você define as regras**: Defina regras personalizadas de revisão do Drixy em linguagem natural ou no `.scandrix.yml` e aplique por organização, repositório ou caminho de arquivo.
- **Privacidade e segurança**: O código-fonte nunca é usado para treinar modelos fundacionais, o isolamento entre tenants é garantido com PostgreSQL Row-Level Security (`FORCE RLS`), os segredos são criptografados com AES-256-GCM (`KMS`) e runners self-hosted ou isolados (air-gapped) são suportados. Instâncias self-hosted enviam um heartbeat anônimo por dia UTC contendo apenas contadores agregados — sem código, nomes ou identificadores. Desative com `SCANDRIX_TELEMETRY_DISABLED=true`. Veja [Tratamento de dados](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Fluxo Git nativo**: Funciona diretamente nos PRs do GitHub, GitLab, Bitbucket, Azure DevOps e Forgejo.
- **Pronto para CI/CD e MCP**: Integre gates de política AST + LLM, regras Drixy e ferramentas Model Context Protocol (MCP) nos fluxos de trabalho da sua equipe.
- **Impacto operacional**: Acompanhe métricas de entrega no Cockpit, consolidações DORA, eficácia das Drixy Rules e achados não resolvidos nos pull requests.

## Destaques de revisão de código com IA self-hosted, BYOK e MCP

<details>
  <summary><strong>🔑 Traga sua própria chave (Bring Your Own Key)</strong></summary>
<br />
Conecte suas próprias credenciais de provedor e escolha os modelos por trás das revisões do ScanDrix: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral ou endpoints self-hosted de vLLM e Ollama. As credenciais são criptografadas com AES-256-GCM e a cobrança do provedor permanece diretamente na sua conta, sem markup de LLM.

<br />
<br />

Saiba mais no [Guia BYOK](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Uso de tokens</strong></summary>
<br />
Acompanhe o consumo de tokens nas revisões de código com IA, inspecione os fatores de custo por repositório, configure limites de gastos e de rajada (burst) e mantenha o uso de modelos previsível conforme a adoção cresce.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
As Drixy Rules permitem que equipes definam instruções de revisão e segurança em linguagem natural (pelo painel ou em <code>.scandrix.yml</code> / <code>.drixy/rules</code>) e as apliquem a organizações, repositórios, padrões de caminho ou fontes globais de regras. O Drixy usa essas regras como contexto ao revisar pull requests e permite pré-visualizar o impacto com Dry Runs em PRs históricos antes da aplicação.

<br />
<br />

Saiba mais no [Guia de Drixy Rules](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
O Cockpit ajuda equipes a acompanhar a cobertura de revisões do ScanDrix, métricas de engenharia DORA, tempo de ciclo de PRs, prontidão da fila de merge, taxas de acerto das Drixy Rules e a saúde do pipeline de entrega em toda a organização.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Rastreie automaticamente sugestões não implementadas de pull requests fechados por status, severidade, categoria e repositório, e deixe o Drixy marcá-las automaticamente como resolvidas quando uma correção chegar em um PR futuro.

</details>

## Comece agora

Escolha o fluxo que combina com a forma como você deseja usar o ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ Experimentar o ScanDrix Cloud</h3>
      Comece a revisar pull requests em minutos sem gerenciar infraestrutura, com BYOK ou ScanDrix Credits e métricas de entrega no Cockpit.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Criar conta gratuita</a> ·
      <a href="https://www.scandrix.dev/pricing">Ver preços</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 Fazer self-hosting do ScanDrix</h3>
      Implante no Docker Compose, Kubernetes ou AWS ECS Terraform com GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo e Ollama/vLLM.
      <br />
      <sub>Requisitos: ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis e RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guia de instalação</a> ·
      <a href="https://www.scandrix.dev/book">Agendar uma demonstração</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Explorar a documentação</h3>
      Conecte repositórios, configure BYOK ou modelos locais, escreva Drixy Rules personalizadas e consulte análises de segurança e DORA.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Início rápido</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Contribuir localmente</h3>
      Execute localmente a API backend em Go, o worker, o gateway de webhooks e os serviços de apoio:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Guia de contribuição</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Docs de início rápido</a>
    </td>
  </tr>
</table>

## Estrutura do repositório

O ScanDrix é organizado em torno de um monorepo modular em Go (`github.com/scandrix/backend`), acompanhado pelos repositórios de frontend (`ScanDrix-Dashboard`) e de marketing/documentação (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Servidor API REST HTTP com Chi
│   ├── server/           # Binário combinado do control plane (entrypoint do Docker)
│   ├── worker/           # Consumidor do pipeline de revisão, agendador cron e relay outbox
│   ├── webhooks/         # Verificador de assinaturas e ingestão de webhooks Git
│   └── mcp-manager/      # Catálogo de conexões MCP e gerenciador OAuth
├── internal/
│   ├── review/           # Pipeline de revisão de PR em 16 etapas e harness de verificação
│   ├── agentharness/     # Loop de agente multicrítico independente de provedor
│   ├── llm/              # Gateway LLM multiprovedor e camada BYOK criptografada
│   ├── platform/         # Adaptadores SCM (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Regras determinísticas, analisadores AST e motor de regras Drixy
│   └── database/         # Repositórios pgx/v5 com isolamento de tenants PostgreSQL RLS
├── migrations/           # Migrações SQL (001–101) e scripts de roles de menor privilégio
├── skills/               # Skills embutidas para agentes de editores IA (SKILL.md)
├── evals/                # Harness de avaliação determinística offline
├── monitoring/           # Dashboards Grafana, alertas SLO e guias Axiom APL
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose e configs de contêiner
```

| Caminho | Finalidade |
| --- | --- |
| `cmd/api` & `cmd/server` | API Go principal para autenticação, organizações, Drixy Rules, faturamento, SSO/SCIM, integrações e orquestração de revisões. |
| `cmd/worker` | Consumidor em segundo plano para execução de revisões de PR, consolidações DORA, resolução de sugestões, relay outbox e beacon de telemetria. |
| `cmd/webhooks` | Gateway de ingestão de webhooks que verifica assinaturas e enfileira eventos do GitHub, GitLab, Bitbucket, Azure DevOps e Forgejo. |
| `internal/review` & `internal/agentharness` | Pipeline de revisão de PR em múltiplas etapas, pontuação de complexidade AST, firewall de segurança e loop de verificação adversarial. |
| `internal/llm` | Gateway LLM integrado ao repositório e camada BYOK criptografada compatível com 20+ provedores hospedados e locais. |

Para instruções completas de configuração, siga [`CONTRIBUTING.md`](./CONTRIBUTING.md) ou a [documentação de início rápido](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Recurso | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Preço | Gratuito | $10/dev mensal ou $8/dev anual (₹850/dev mensal ou ₹680/dev anual) + créditos pré-pagos opcionais | Sob consulta |
| Licença | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Hospedagem | Self-hosted **ou** ScanDrix Cloud | ScanDrix Cloud (teste grátis de 14 dias) | VPC self-hosted / air-gapped **ou** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| Uso de PRs | PRs ilimitados usando sua própria chave API | PRs ilimitados usando BYOK ou ScanDrix Credits | PRs ilimitados (BYOK, LLM interno ou gerenciado pelo ScanDrix) |
| Membros do workspace | Ilimitados | Ilimitados (assento cobrado apenas para autores ativos de revisões com IA) | Ilimitados |
| Drixy Rules | Até 10 regras ativas | Ilimitadas + Fontes globais de regras | Ilimitadas + Fontes globais de regras |
| Plugins conectados | Até 3 | Ilimitados | Ilimitados |
| Drixy Issues e Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, gates pré-merge e commits de correção verificados | ❌ | ✅ | ✅ |
| Métricas de engenharia / Cockpit e DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO e provisionamento SCIM | ❌ | ❌ | ✅ |
| RBAC granular, logs de auditoria e sincronização com data warehouse | ❌ | ❌ | ✅ |
| Implantação e suporte | Suporte da comunidade no Discord | Comunidade no Discord + suporte por e-mail · Fila prioritária e IP de saída fixo | Air-gapped / VPC privada + onboarding dedicado e SLA de 99.9% |

[Comparar todos os planos →](https://www.scandrix.dev/pricing)

## Recursos

| Recurso | Descrição |
| --- | --- |
| [Site](https://www.scandrix.dev) | Saiba mais sobre o ScanDrix, recursos e preços. |
| [Documentação](https://docs.scandrix.dev) | Guias de configuração, documentação do produto e instruções de self-hosting. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Comece a revisar pull requests sem gerenciar infraestrutura. |
| [Guia de self-hosting](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Implante o ScanDrix no Docker Compose, Kubernetes ou VPCs air-gapped. |
| [Comunidade no Discord](https://discord.gg/scandrix) | Tire dúvidas, obtenha ajuda na configuração e fale com a equipe ScanDrix. |
| [Preços](https://www.scandrix.dev/pricing) | Compare as edições Community, Teams e Enterprise. |
| [Agendar uma demonstração](https://www.scandrix.dev/book) | Fale com a equipe ScanDrix sobre configuração, self-hosting ou demandas enterprise. |

## Licença

O ScanDrix é um software open-source de licença única distribuído sob a **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Contribuição

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

Recebemos contribuições de todos os tamanhos sob **AGPL-3.0**!

Corrija um erro de digitação, melhore a documentação, reporte um bug, sugira um recurso ou abra um pull request para algo que você acha que deveria existir. Veja [`CONTRIBUTING.md`](./CONTRIBUTING.md) para começar localmente.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Segurança</a> ·
  <a href="https://www.scandrix.dev/terms">Termos</a> ·
  <a href="https://www.scandrix.dev/privacy">Privacidade</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Subprocessadores</a>
</div>
