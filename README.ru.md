<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — Open-Source AI-ревью кода и шлюз безопасности</h1>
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
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <strong>Русский</strong>
</div>

<br />

<div align="center"><strong>Быстрое open-source AI-ревью кода и SAST-шлюз безопасности для каждого pull request. Ваш код, ваша LLM, ваши правила.</strong></div>

<br />

<div align="center">
  ScanDrix проверяет pull request в GitHub, GitLab, Bitbucket, Azure DevOps и Forgejo.
  Разворачивайте самостоятельно с Docker, Kubernetes или собственной LLM (Ollama / vLLM / BYOK) либо используйте ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">Сайт</a> ·
  <a href="https://discord.gg/scandrix">Сообщество</a> ·
  <a href="https://docs.scandrix.dev">Документация</a> ·
  <strong><a href="https://app.scandrix.dev">Попробовать ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Руководство по self-hosting</a></strong>
</div>

## Быстрый старт (self-hosted) за 60 секунд

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## Почему команды выбирают ScanDrix

- **Независимость от моделей**: Используйте Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama или любой OpenAI-совместимый эндпоинт.
- **Нулевая наценка на LLM**: Используйте собственные учётные данные провайдера (BYOK) напрямую или предоплаченные ScanDrix Credits по цене провайдера. Без скрытых коэффициентов.
- **Обучается на вашем контексте**: Drixy адаптируется к архитектуре репозитория, графу символов AST, стандартам и рабочему процессу.
- **Правила задаёте вы**: Описывайте собственные правила ревью Drixy на естественном языке или в `.scandrix.yml` и задавайте область действия по организациям, репозиториям или путям к файлам.
- **Приватность и безопасность**: Исходный код никогда не используется для обучения базовых моделей, изоляция арендаторов обеспечивается через PostgreSQL Row-Level Security (`FORCE RLS`), секреты шифруются с помощью AES-256-GCM (`KMS`), поддерживаются self-hosted и изолированные (air-gapped) раннеры. Self-hosted инстансы отправляют один анонимный heartbeat в сутки (UTC) только с агрегированными счётчиками — без кода, имён и идентификаторов. Отключается через `SCANDRIX_TELEMETRY_DISABLED=true`. Подробнее см. [Обработка данных](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **Нативный Git-воркфлоу**: Работает прямо в PR на GitHub, GitLab, Bitbucket, Azure DevOps и Forgejo.
- **Готовность к CI/CD и MCP**: Интегрируйте шлюзы политик AST + LLM, правила Drixy и инструменты Model Context Protocol (MCP) в процессы команды.
- **Измеримый эффект**: Отслеживайте метрики доставки Cockpit, сводки DORA, эффективность Drixy Rules и неразрешённые замечания в pull request.

## Возможности self-hosted AI-ревью кода, BYOK и MCP

<details>
  <summary><strong>🔑 Свой API-ключ (Bring Your Own Key)</strong></summary>
<br />
Подключайте собственные учётные данные провайдера и выбирайте модели для ревью в ScanDrix: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral или self-hosted эндпоинты vLLM и Ollama. Учётные данные шифруются с помощью AES-256-GCM, а счета провайдера выставляются напрямую на ваш аккаунт без наценки на LLM.

<br />
<br />

Подробнее в [руководстве по BYOK](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 Использование токенов</strong></summary>
<br />
Отслеживайте расход токенов при AI-ревью кода, анализируйте драйверы затрат по репозиториям, задавайте лимиты расходов и пиковых нагрузок, сохраняя предсказуемость затрат по мере роста команды.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules позволяют командам задавать инструкции по ревью и безопасности на естественном языке (через панель управления или <code>.scandrix.yml</code> / <code>.drixy/rules</code>) и применять их к организациям, репозиториям, шаблонам путей или глобальным источникам правил. Drixy использует эти правила как контекст при проверке pull request и позволяет заранее оценить их влияние с помощью Dry Runs на исторических PR.

<br />
<br />

Подробнее в [руководстве по Drixy Rules](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit помогает командам отслеживать покрытие ревью ScanDrix, инженерные метрики DORA, время цикла PR, готовность очереди слияния, частоту срабатывания Drixy Rules и состояние пайплайна доставки по всей организации.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
Автоматически отслеживайте нереализованные предложения из закрытых pull request по статусу, критичности, категории и репозиторию, и позвольте Drixy автоматически помечать их как исправленные, когда фикс попадёт в будущий PR.

</details>

## Начало работы

Выберите сценарий, который подходит для вашей работы со ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ Попробовать ScanDrix Cloud</h3>
      Начните проверять pull request за считанные минуты без управления инфраструктурой — с BYOK или ScanDrix Credits и метриками доставки Cockpit.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">Создать бесплатный аккаунт</a> ·
      <a href="https://www.scandrix.dev/pricing">Посмотреть тарифы</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 Self-hosted ScanDrix</h3>
      Разворачивайте в Docker Compose, Kubernetes или AWS ECS Terraform с GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo и Ollama/vLLM.
      <br />
      <sub>Требования: ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis и RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">Руководство по установке</a> ·
      <a href="https://www.scandrix.dev/book">Запланировать демо</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 Изучить документацию</h3>
      Подключите репозитории, настройте BYOK или локальные модели, напишите свои Drixy Rules и изучите аналитику безопасности и DORA.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">Быстрый старт</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ Участвовать локально</h3>
      Запустите Go backend API, воркер, шлюз webhooks и сопутствующие сервисы локально:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">Руководство контрибьютора</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">Документация по быстрому старту</a>
    </td>
  </tr>
</table>

## Структура репозитория

ScanDrix организован как модульный Go-монорепозиторий (`github.com/scandrix/backend`) вместе с отдельными репозиториями фронтенда (`ScanDrix-Dashboard`) и сайта/документации (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # HTTP REST API сервер на Chi
│   ├── server/           # Объединённый бинарник control plane (точка входа Docker)
│   ├── worker/           # Воркер пайплайна ревью, cron-планировщик и outbox-релей
│   ├── webhooks/         # Проверка подписей и приём webhook-событий от Git-провайдеров
│   └── mcp-manager/      # Каталог подключений MCP и менеджер OAuth
├── internal/
│   ├── review/           # 16-этапный пайплайн ревью PR и модуль верификации
│   ├── agentharness/     # Независимый от провайдера цикл мульти-критического агента
│   ├── llm/              # Мультипровайдерный LLM-шлюз и шифрованный слой BYOK
│   ├── platform/         # Адаптеры SCM (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # Детерминированные правила, AST-анализаторы и движок Drixy Rules
│   └── database/         # Репозитории pgx/v5 с изоляцией арендаторов PostgreSQL RLS
├── migrations/           # SQL-миграции (001–101) и скрипты ролей с минимальными привилегиями
├── skills/               # Встроенные навыки для AI-агентов редакторов (SKILL.md)
├── evals/                # Офлайновый детерминированный стенд оценки
├── monitoring/           # Дашборды Grafana, SLO-алерты и руководства по Axiom APL
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose и конфиги контейнеров
```

| Путь | Назначение |
| --- | --- |
| `cmd/api` & `cmd/server` | Основной Go API для аутентификации, организаций, Drixy Rules, биллинга, SSO/SCIM, интеграций и оркестрации ревью. |
| `cmd/worker` | Фоновый воркер для выполнения ревью PR, расчёта DORA, разрешения предложений, outbox-релея и телеметрии. |
| `cmd/webhooks` | Шлюз приёма webhooks, проверяющий подписи и ставящий в очередь события от GitHub, GitLab, Bitbucket, Azure DevOps и Forgejo. |
| `internal/review` & `internal/agentharness` | Многоэтапный пайплайн ревью PR, оценка сложности AST, фаервол безопасности и цикл состязательной верификации. |
| `internal/llm` | Встроенный LLM-шлюз и шифрованный слой BYOK с поддержкой 20+ облачных и локальных провайдеров инференса. |

Подробные инструкции по настройке доступны в [`CONTRIBUTING.md`](./CONTRIBUTING.md) или в [документации по быстрому старту](https://docs.scandrix.dev/how-to-use/quickstart).

## Community vs. Teams vs. Enterprise

| Функция | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| Цена | Бесплатно | $10/разработчик в месяц или $8/разработчик в год (₹850/разработчик в месяц или ₹680/разработчик в год) + опциональные предоплаченные кредиты | По запросу |
| Лицензия | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| Хостинг | Self-hosted **или** ScanDrix Cloud | ScanDrix Cloud (14-дневный бесплатный триал) | Self-hosted VPC / air-gapped **или** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| Лимит PR | Безлимитные PR со своим API-ключом | Безлимитные PR с BYOK или ScanDrix Credits | Безлимитные PR (BYOK, внутренняя LLM или под управлением ScanDrix) |
| Участники рабочей области | Без ограничений | Без ограничений (оплата только за активных авторов AI-ревью) | Без ограничений |
| Drixy Rules | До 10 активных правил | Без ограничений + глобальные источники правил | Без ограничений + глобальные источники правил |
| Подключённые плагины | До 3 | Без ограничений | Без ограничений |
| Drixy Issues и Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, шлюзы перед слиянием и проверенные коммиты с исправлениями | ❌ | ✅ | ✅ |
| Инженерные метрики / Cockpit и DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO и SCIM-провижининг | ❌ | ❌ | ✅ |
| Гранулярный RBAC, журналы аудита и синхронизация с data warehouse | ❌ | ❌ | ✅ |
| Развёртывание и поддержка | Поддержка сообщества в Discord | Сообщество Discord + поддержка по email · Приоритетная очередь и фиксированный egress IP | Air-gapped / частная VPC + выделенный онбординг и SLA 99.9% |

[Сравнить все тарифы →](https://www.scandrix.dev/pricing)

## Ресурсы

| Ресурс | Описание |
| --- | --- |
| [Сайт](https://www.scandrix.dev) | Подробнее о ScanDrix, возможностях и тарифах. |
| [Документация](https://docs.scandrix.dev) | Руководства по настройке, документация по продукту и инструкции по self-hosting. |
| [ScanDrix Cloud](https://app.scandrix.dev) | Начните проверять pull request без управления инфраструктурой. |
| [Руководство по self-hosting](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Развёртывание ScanDrix в Docker Compose, Kubernetes или air-gapped VPC. |
| [Сообщество Discord](https://discord.gg/scandrix) | Задавайте вопросы, получайте помощь по настройке и общайтесь с командой ScanDrix. |
| [Тарифы](https://www.scandrix.dev/pricing) | Сравнение редакций Community, Teams и Enterprise. |
| [Запланировать демо](https://www.scandrix.dev/book) | Обсудите с командой ScanDrix настройку, self-hosting или корпоративные задачи. |

## Лицензия

ScanDrix — это программное обеспечение с открытым исходным кодом под единой лицензией **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## Участие в разработке

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

Мы приветствуем вклад любого масштаба под лицензией **AGPL-3.0**!

Исправьте опечатку, улучшите документацию, сообщите об ошибке, предложите функцию или откройте pull request с тем, чего, по вашему мнению, не хватает. Для локального запуска см. [`CONTRIBUTING.md`](./CONTRIBUTING.md).

---

<div align="center">
  <a href="https://www.scandrix.dev/security">Безопасность</a> ·
  <a href="https://www.scandrix.dev/terms">Условия</a> ·
  <a href="https://www.scandrix.dev/privacy">Конфиденциальность</a> ·
  <a href="https://www.scandrix.dev/subprocessors">Субпроцессоры</a>
</div>
