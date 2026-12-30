<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Open-Source-KI-Code-Review &amp; Security Gate</h1>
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
  <strong>Deutsch</strong> ·
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>Schnelles, quelloffenes KI-Code-Review &amp; SAST-Security-Gate für jeden Pull Request. Dein Code, dein LLM, deine Regeln.</strong></div>

<br />

<div align="center">
  ScanDrix prüft Pull Requests auf GitHub, GitLab, Bitbucket, Azure DevOps und Forgejo.
  Hoste es selbst mit Docker, Kubernetes oder deinem eigenen LLM (Ollama / vLLM / BYOK), oder nutze ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Website</a> ·
  <a href="https://discord.gg/scandrix">Community</a> ·
  <a href="https://docs.scandrix.dev">Dokumentation</a> ·
  <strong><a href="https://app.scandrix.dev">ScanDrix Cloud testen</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Self-Hosting-Anleitung</a></strong>
</div>

## 60-Sekunden-Schnellstart (Self-Hosted)

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Warum Teams sich für ScanDrix entscheiden

- **Modellunabhängig**: Nutze Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama oder jeden OpenAI-kompatiblen Endpunkt.
- **Kein Aufschlag auf LLM-Kosten**: Verwende deine eigenen Anbieter-Zugangsdaten (BYOK) direkt oder Prepaid-ScanDrix Credits zum Anbieterpreis. Keine versteckten Aufschläge.
- **Lernt aus deinem Kontext**: Drixy passt sich deiner Repository-Architektur, deinem AST-Symbolgraphen, deinen Standards und deinem Workflow an.
- **Du legst die Regeln fest**: Definiere eigene Drixy-Review-Regeln in natürlicher Sprache oder in `.scandrix.yml` und begrenze ihren Geltungsbereich auf Organisationen, Repositories oder Dateipfade.
- **Datenschutz & Sicherheit**: Quellcode wird niemals zum Training von Foundation-Modellen verwendet, Mandantentrennung wird mit PostgreSQL Row-Level Security (`FORCE RLS`) durchgesetzt, Secrets werden mit AES-256-GCM (`KMS`) verschlüsselt, und selbst gehostete oder Air-Gapped-Runner werden unterstützt. Selbst gehostete Instanzen senden pro UTC-Tag einen anonymen Heartbeat ausschließlich mit aggregierten Zählern — ohne Code, Namen oder Kennungen. Mit `SCANDRIX_TELEMETRY_DISABLED=true` deaktivierbar. Siehe [Datenverarbeitung](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Nativer Git-Workflow**: Funktioniert direkt in PRs auf GitHub, GitLab, Bitbucket, Azure DevOps und Forgejo.
- **CI/CD- & MCP-bereit**: Integriere AST- + LLM-Policy-Gates, Drixy-Regeln und Model Context Protocol (MCP)-Tools in deine Team-Workflows.
- **Operative Wirkung**: Verfolge Cockpit-Delivery-Metriken, DORA-Auswertungen, Wirksamkeit von Drixy Rules und ungelöste Befunde über alle Pull Requests hinweg.

## Highlights für Self-Hosted KI-Code-Review, BYOK & MCP

<details>
  <summary><strong>🔑 Bring Your Own Key</strong></summary>
<br />
Verbinde deine eigenen Anbieter-Zugangsdaten und wähle die Modelle für ScanDrix-Reviews: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral oder selbst gehostete vLLM- und Ollama-Endpunkte. Zugangsdaten werden mit AES-256-GCM verschlüsselt und die Abrechnung läuft ohne LLM-Aufschläge direkt über dein Anbieterkonto.

<br />
<br />

Mehr dazu im [BYOK-Leitfaden](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Token-Verbrauch</strong></summary>
<br />
Verfolge den Token-Verbrauch über alle KI-Code-Reviews hinweg, analysiere Kostentreiber pro Repository, konfiguriere Ausgabenlimits und Burst-Grenzen und halte die Modellnutzung bei wachsender Verbreitung planbar.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Mit Drixy Rules können Teams Review- und Sicherheitsanweisungen in natürlicher Sprache (im Dashboard oder über <code>.scandrix.yml</code> / <code>.drixy/rules</code>) definieren und auf Organisationen, Repositories, Pfadmuster oder globale Regelquellen anwenden. Drixy nutzt diese Regeln bei Pull-Request-Reviews als Kontext und ermöglicht vor der Durchsetzung eine Vorschau der Auswirkungen per Dry Runs auf historische PRs.

<br />
<br />

Mehr dazu im [Drixy-Rules-Leitfaden](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit unterstützt Teams dabei, die ScanDrix-Review-Abdeckung, DORA-Engineering-Metriken, PR-Durchlaufzeiten, Merge-Queue-Bereitschaft, Drixy-Rule-Trefferquoten und den Zustand der Delivery-Pipeline organisationsweit zu verfolgen.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Verfolge nicht umgesetzte Vorschläge aus geschlossenen Pull Requests automatisch nach Status, Schweregrad, Kategorie und Repository — und lass Drixy sie automatisch als gelöst markieren, sobald eine Korrektur in einem späteren PR landet.

</details>

## Erste Schritte

Wähle den Workflow, der zu deiner Nutzung von ScanDrix passt.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ ScanDrix Cloud testen</h3>
      Starte Pull-Request-Reviews in wenigen Minuten ohne Infrastrukturverwaltung, mit BYOK oder ScanDrix Credits und Cockpit-Delivery-Metriken.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Kostenloses Konto erstellen</a> ·
      <a href="https://www.scandrix.dev/pricing">Preise ansehen</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 ScanDrix selbst hosten</h3>
      Deploye mit Docker Compose, Kubernetes oder AWS ECS Terraform für GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo und Ollama/vLLM.
      <br />
      <sub>Voraussetzungen: ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis und RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Installationsanleitung</a> ·
      <a href="https://www.scandrix.dev/book">Demo vereinbaren</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Dokumentation erkunden</h3>
      Verbinde Repositories, konfiguriere BYOK oder lokale Modelle, schreibe eigene Drixy Rules und prüfe Sicherheits- sowie DORA-Analysen.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Schnellstart</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Lokal beitragen</h3>
      Starte Go-Backend-API, Worker, Webhooks-Gateway und benötigte Dienste lokal:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Beitragsrichtlinien</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Schnellstart-Docs</a>
    </td>
  </tr>
</table>

## Repository-Struktur

ScanDrix basiert auf einem modularen Go-Monorepo (`github.com/scandrix/backend`) sowie den begleitenden Repositories für Frontend (`ScanDrix-Dashboard`) und Marketing/Dokumentation (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST-API-Server
│   ├── server/           # Kombiniertes Control-Plane-Binary (Docker-Entrypoint)
│   ├── worker/           # Review-Pipeline-Consumer, Cron-Scheduler & Outbox-Relay
│   ├── webhooks/         # Signaturprüfung & Verarbeitung für Git-Anbieter-Webhooks
│   └── mcp-manager/      # MCP-Verbindungskatalog & OAuth-Manager
├── internal/
│   ├── review/           # 16-stufige PR-Review-Pipeline & Verifizierungs-Harness
│   ├── agentharness/     # Anbieterunabhängige Multi-Critic-Agent-Schleife
│   ├── llm/              # Multi-Provider-LLM-Gateway & verschlüsselte BYOK-Schicht
│   ├── platform/         # SCM-Adapter (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Deterministische Regeln, AST-Analyzer & Drixy-Regel-Engine
│   └── database/         # pgx/v5-Repositories mit PostgreSQL-RLS-Mandantentrennung
├── migrations/           # SQL-Migrationen (001–101) & Least-Privilege-Rollen-Skripte
├── skills/               # Mitgelieferte KI-Editor-Agent-Skills (SKILL.md)
├── evals/                # Deterministisches Offline-Evaluations-Harness
├── monitoring/           # Grafana-Dashboards, SLO-Alerts & Axiom-APL-Anleitungen
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose & Container-Configs
```

| Pfad | Zweck |
| --- | --- |
| `cmd/api` & `cmd/server` | Haupt-Go-API für Authentifizierung, Organisationen, Drixy Rules, Abrechnung, SSO/SCIM, Integrationen und Review-Orchestrierung. |
| `cmd/worker` | Hintergrund-Consumer für PR-Review-Ausführung, DORA-Auswertungen, Auflösung von Vorschlägen, Outbox-Relay und Telemetrie-Beacon. |
| `cmd/webhooks` | Webhook-Gateway zur Signaturprüfung und Einreihung von Ereignissen aus GitHub, GitLab, Bitbucket, Azure DevOps und Forgejo. |
| `internal/review` & `internal/agentharness` | Mehrstufige PR-Review-Pipeline, AST-Komplexitätsbewertung, Sicherheits-Firewall und adversarialer Verifizierungszyklus. |
| `internal/llm` | Integriertes LLM-Gateway und verschlüsselte BYOK-Schicht mit Unterstützung für 20+ gehostete und lokale Inferenz-Anbieter. |

Vollständige Einrichtungsanweisungen findest du in [`CONTRIBUTING.md`](./CONTRIBUTING.md) oder in den [Schnellstart-Docs](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Funktion | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Preis | Kostenlos | $10/Entwickler monatlich oder $8/Entwickler jährlich (₹850/Entwickler monatlich oder ₹680/Entwickler jährlich) + optionale Prepaid-Guthaben | Individuell |
| Lizenz | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Hosting | Self-Hosted **oder** ScanDrix Cloud | ScanDrix Cloud (14 Tage kostenlos testen) | Self-Hosted VPC / Air-Gapped **oder** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR-Nutzung | Unbegrenzte PRs mit eigenem API-Key | Unbegrenzte PRs mit BYOK oder ScanDrix Credits | Unbegrenzte PRs (BYOK, internes LLM oder ScanDrix-verwaltet) |
| Workspace-Mitglieder | Unbegrenzt | Unbegrenzt (Sitzplatz nur für aktive KI-Review-Autoren berechnet) | Unbegrenzt |
| Drixy Rules | Bis zu 10 aktive Regeln | Unbegrenzt + Globale Regelquellen | Unbegrenzt + Globale Regelquellen |
| Verbundene Plugins | Bis zu 3 | Unbegrenzt | Unbegrenzt |
| Drixy Issues & Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, Pre-Merge-Gates & verifizierte Fix-Commits | ❌ | ✅ | ✅ |
| Engineering-Metriken / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & SCIM-Bereitstellung | ❌ | ❌ | ✅ |
| Granulares RBAC, Audit-Logs & Data-Warehouse-Sync | ❌ | ❌ | ✅ |
| Deployment & Support | Discord-Community-Support | Discord-Community + E-Mail-Support · Prioritäts-Queue & feste Egress-IP | Air-Gapped / Private VPC + dediziertes Onboarding & 99.9% SLA |

[Alle Tarife vergleichen →](https://www.scandrix.dev/pricing)

## Ressourcen

| Ressource | Beschreibung |
| --- | --- |
| [Website](https://www.scandrix.dev) | Mehr über ScanDrix, Funktionen und Preise erfahren. |
| [Dokumentation](https://docs.scandrix.dev) | Einrichtungsanleitungen, Produktdocs und Self-Hosting-Infos. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Pull Requests prüfen, ohne Infrastruktur zu verwalten. |
| [Self-Hosting-Anleitung](https://docs.scandrix.dev/how-to-deploy/self-hosted) | ScanDrix in Docker Compose, Kubernetes oder Air-Gapped-VPCs deployen. |
| [Discord-Community](https://discord.gg/scandrix) | Fragen stellen, Einrichtungshilfe erhalten und mit dem ScanDrix-Team sprechen. |
| [Preise](https://www.scandrix.dev/pricing) | Community-, Teams- und Enterprise-Editionen vergleichen. |
| [Demo vereinbaren](https://www.scandrix.dev/book) | Mit dem ScanDrix-Team über Einrichtung, Self-Hosting oder Enterprise-Anforderungen sprechen. |

## Lizenz

ScanDrix ist unter der **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)** einfach lizenzierte Open-Source-Software.

## Mitwirken

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

Wir freuen uns über Beiträge jeder Größe unter **AGPL-3.0**!

Behebe einen Tippfehler, verbessere die Dokumentation, melde einen Bug, schlage eine Funktion vor oder öffne einen Pull Request für etwas, das deiner Meinung nach existieren sollte. Siehe [`CONTRIBUTING.md`](./CONTRIBUTING.md) für den lokalen Einstieg.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Sicherheit</a> ·
  <a href="https://www.scandrix.dev/terms">Bedingungen</a> ·
  <a href="https://www.scandrix.dev/privacy">Datenschutz</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Unterauftragsverarbeiter</a>
</div>
