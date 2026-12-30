<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Revisión de Código con IA y Puerta de Seguridad de Código Abierto</h1>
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
  <strong>Español</strong> ·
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

<div align="center"><strong>Revisión de código con IA y puerta de seguridad SAST rápida y de código abierto para cada pull request. Tu código, tu LLM, tus reglas.</strong></div>

<br />

<div align="center">
  ScanDrix revisa pull requests en GitHub, GitLab, Bitbucket, Azure DevOps y Forgejo.
  Autoalójalo con Docker, Kubernetes o tu propio LLM (Ollama / vLLM / BYOK), o usa ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Sitio web</a> ·
  <a href="https://discord.gg/scandrix">Comunidad</a> ·
  <a href="https://docs.scandrix.dev">Documentación</a> ·
  <strong><a href="https://app.scandrix.dev">Probar ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guía de autoalojamiento</a></strong>
</div>

## Inicio rápido autoalojado en 60 segundos

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Por qué los equipos eligen ScanDrix

- **Independiente del modelo**: Usa Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama o cualquier endpoint compatible con OpenAI.
- **Sin margen adicional en costos de LLM**: Usa directamente tus propias credenciales de proveedor (BYOK) o ScanDrix Credits prepagados al costo del proveedor. Sin multiplicadores ocultos.
- **Aprende de tu contexto**: Drixy se adapta a la arquitectura de tu repositorio, el grafo de símbolos AST, tus estándares y tu flujo de trabajo.
- **Tú defines las reglas**: Define reglas personalizadas de revisión de Drixy en lenguaje natural o en `.scandrix.yml` y aplícalas por organización, repositorio o ruta de archivo.
- **Privacidad y seguridad**: El código fuente nunca se utiliza para entrenar modelos fundacionales, el aislamiento entre inquilinos se garantiza con PostgreSQL Row-Level Security (`FORCE RLS`), los secretos se cifran con AES-256-GCM (`KMS`) y se admiten runners autoalojados o aislados (air-gapped). Las instancias autoalojadas envían un latido anónimo por día UTC únicamente con contadores agregados — sin código, nombres ni identificadores. Desactívalo con `SCANDRIX_TELEMETRY_DISABLED=true`. Consulta [Manejo de datos](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Flujo de trabajo Git nativo**: Funciona directamente en PRs de GitHub, GitLab, Bitbucket, Azure DevOps y Forgejo.
- **Listo para CI/CD y MCP**: Integra puertas de políticas AST + LLM, reglas de Drixy y herramientas de Model Context Protocol (MCP) en los flujos de trabajo de tu equipo.
- **Impacto operativo**: Monitorea las métricas de entrega de Cockpit, resúmenes DORA, eficacia de Drixy Rules y hallazgos sin resolver en los pull requests.

## Aspectos destacados de revisión de código con IA autoalojada, BYOK y MCP

<details>
  <summary><strong>🔑 Trae tu propia clave (Bring Your Own Key)</strong></summary>
<br />
Conecta tus propias credenciales de proveedor y elige los modelos detrás de las revisiones de ScanDrix: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral o endpoints autoalojados de vLLM y Ollama. Las credenciales se cifran con AES-256-GCM y la facturación del proveedor permanece directamente bajo tu cuenta sin márgenes adicionales en LLM.

<br />
<br />

Obtén más información en la [Guía BYOK](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Uso de tokens</strong></summary>
<br />
Supervisa el consumo de tokens en las revisiones de código con IA, analiza los factores de costo por repositorio, configura límites de gasto y ráfagas, y mantén predecible el uso del modelo a medida que crece la adopción.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules permite a los equipos definir instrucciones de revisión y seguridad en lenguaje natural (desde el panel o en <code>.scandrix.yml</code> / <code>.drixy/rules</code>) y aplicarlas en organizaciones, repositorios, patrones de ruta o fuentes de reglas globales. Drixy utiliza esas reglas como contexto al revisar pull requests y te permite previsualizar su impacto con Dry Runs sobre PRs históricos antes de aplicarlas.

<br />
<br />

Obtén más información en la [Guía de Drixy Rules](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit ayuda a los equipos a seguir la cobertura de revisiones de ScanDrix, las métricas de ingeniería DORA, el tiempo de ciclo de PR, la preparación de la cola de fusión, las tasas de acierto de Drixy Rules y la salud del pipeline de entrega en toda la organización.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Rastrea automáticamente las sugerencias no implementadas de pull requests cerrados por estado, gravedad, categoría y repositorio, y deja que Drixy las marque automáticamente como resueltas cuando se incorpore la corrección en un PR futuro.

</details>

## Primeros pasos

Elige el flujo de trabajo que se adapte a cómo deseas usar ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ Probar ScanDrix Cloud</h3>
      Empieza a revisar pull requests en minutos sin gestionar infraestructura, con BYOK o ScanDrix Credits y métricas de entrega de Cockpit.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Crear una cuenta gratuita</a> ·
      <a href="https://www.scandrix.dev/pricing">Ver precios</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 Autoalojar ScanDrix</h3>
      Despliega en Docker Compose, Kubernetes o AWS ECS Terraform con GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo y Ollama/vLLM.
      <br />
      <sub>Requiere ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis y RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Guía de instalación</a> ·
      <a href="https://www.scandrix.dev/book">Programar una demo</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Explorar la documentación</h3>
      Conecta repositorios, configura BYOK o modelos locales, escribe Drixy Rules personalizadas y revisa análisis de seguridad y DORA.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Inicio rápido</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Contribuir localmente</h3>
      Ejecuta localmente la API backend en Go, el worker, la puerta de enlace de webhooks y los servicios de respaldo:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Guía de contribución</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Docs de inicio rápido</a>
    </td>
  </tr>
</table>

## Estructura del repositorio

ScanDrix está organizado en torno a un monorepo modular en Go (`github.com/scandrix/backend`) junto con los repositorios complementarios del frontend (`ScanDrix-Dashboard`) y del sitio web/documentación (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Servidor API REST HTTP con Chi
│   ├── server/           # Binario combinado del plano de control (entrypoint de Docker)
│   ├── worker/           # Consumidor del pipeline de revisión, cron y retransmisor outbox
│   ├── webhooks/         # Verificador de firmas e ingesta de webhooks de proveedores Git
│   └── mcp-manager/      # Catálogo de conexiones MCP y gestor de OAuth
├── internal/
│   ├── review/           # Pipeline de revisión de PR de 16 etapas y arnés de verificación
│   ├── agentharness/     # Bucle de agente multicrítico independiente del proveedor
│   ├── llm/              # Pasarela LLM multiproveedor y capa BYOK cifrada
│   ├── platform/         # Adaptadores SCM (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Reglas deterministas, analizadores AST y motor de reglas Drixy
│   └── database/         # Repositorios pgx/v5 con aislamiento de inquilinos PostgreSQL RLS
├── migrations/           # Migraciones SQL (001–101) y scripts de roles de mínimo privilegio
├── skills/               # Skills empaquetadas para agentes de editores IA (SKILL.md)
├── evals/                # Arnés de evaluación determinista sin conexión
├── monitoring/           # Paneles de Grafana, alertas SLO y guías Axiom APL
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose y configuraciones de contenedores
```

| Ruta | Propósito |
| --- | --- |
| `cmd/api` & `cmd/server` | API principal en Go para autenticación, organizaciones, Drixy Rules, facturación, SSO/SCIM, integraciones y orquestación de revisiones. |
| `cmd/worker` | Consumidor en segundo plano para ejecución de revisiones de PR, resúmenes DORA, resolución de sugerencias, retransmisión outbox y baliza de telemetría. |
| `cmd/webhooks` | Puerta de enlace de ingesta de webhooks que verifica firmas y encola eventos de GitHub, GitLab, Bitbucket, Azure DevOps y Forgejo. |
| `internal/review` & `internal/agentharness` | Pipeline multietapa de revisión de PR, puntuación de complejidad AST, cortafuegos de seguridad y bucle de verificación adversarial. |
| `internal/llm` | Pasarela LLM integrada en el repositorio y capa BYOK cifrada compatible con 20+ proveedores alojados y locales. |

Para instrucciones completas de configuración, sigue [`CONTRIBUTING.md`](./CONTRIBUTING.md) o la [documentación de inicio rápido](https://docs.scandrix.dev/how-to-use/quickstart).

## Community frente a Teams frente a Enterprise

| Característica | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Precio | Gratis | $10/dev mensual o $8/dev anual (₹850/dev mensual o ₹680/dev anual) + créditos prepagados opcionales | Personalizado |
| Licencia | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Alojamiento | Autoalojado **o** ScanDrix Cloud | ScanDrix Cloud (prueba gratuita de 14 días) | VPC autoalojada / air-gapped **o** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| Uso de PRs | PRs ilimitados usando tu propia clave API | PRs ilimitados usando BYOK o ScanDrix Credits | PRs ilimitados (BYOK, LLM interno o gestionado por ScanDrix) |
| Miembros del espacio de trabajo | Ilimitados | Ilimitados (asiento facturado solo para autores activos de revisiones con IA) | Ilimitados |
| Drixy Rules | Hasta 10 reglas activas | Ilimitadas + Fuentes de reglas globales | Ilimitadas + Fuentes de reglas globales |
| Plugins conectados | Hasta 3 | Ilimitados | Ilimitados |
| Drixy Issues y Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, puertas previas a la fusión y commits de corrección verificados | ❌ | ✅ | ✅ |
| Métricas de ingeniería / Cockpit y DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO y aprovisionamiento SCIM | ❌ | ❌ | ✅ |
| RBAC granular, registros de auditoría y sincronización con data warehouse | ❌ | ❌ | ✅ |
| Despliegue y soporte | Soporte comunitario en Discord | Comunidad en Discord + soporte por correo · Cola prioritaria e IP de salida fija | Air-gapped / VPC privada + incorporación dedicada y SLA del 99.9% |

[Comparar todos los planes →](https://www.scandrix.dev/pricing)

## Recursos

| Recurso | Descripción |
| --- | --- |
| [Sitio web](https://www.scandrix.dev) | Conoce más sobre ScanDrix, sus capacidades y precios. |
| [Documentación](https://docs.scandrix.dev) | Guías de configuración, docs del producto e instrucciones de autoalojamiento. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Empieza a revisar pull requests sin gestionar infraestructura. |
| [Guía de autoalojamiento](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Despliega ScanDrix en Docker Compose, Kubernetes o VPCs air-gapped. |
| [Comunidad de Discord](https://discord.gg/scandrix) | Haz preguntas, recibe ayuda de configuración y habla con el equipo de ScanDrix. |
| [Precios](https://www.scandrix.dev/pricing) | Compara las ediciones Community, Teams y Enterprise. |
| [Programar una demo](https://www.scandrix.dev/book) | Habla con el equipo de ScanDrix sobre configuración, autoalojamiento o necesidades empresariales. |

## Licencia

ScanDrix es software de código abierto de licencia única publicado bajo la **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Contribuciones

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

¡Damos la bienvenida a contribuciones de todos los tamaños bajo **AGPL-3.0**!

Corrige un error tipográfico, mejora la documentación, informa un error, sugiere una funcionalidad o abre un pull request para algo que creas que debería existir. Consulta [`CONTRIBUTING.md`](./CONTRIBUTING.md) para comenzar localmente.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Seguridad</a> ·
  <a href="https://www.scandrix.dev/terms">Términos</a> ·
  <a href="https://www.scandrix.dev/privacy">Privacidad</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Subprocesadores</a>
</div>
