<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — مراجعة الكود بالذكاء الاصطناعي وبوابة أمان مفتوحة المصدر</h1>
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
  <strong>العربية</strong> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>مراجعة كود بالذكاء الاصطناعي وبوابة أمان SAST سريعة ومفتوحة المصدر لكل pull request. كودك، نموذجك LLM، قواعدك.</strong></div>

<br />

<div align="center">
  يراجع ScanDrix طلبات السحب (pull requests) على GitHub وGitLab وBitbucket وAzure DevOps وForgejo.
  استضفه ذاتيًا باستخدام Docker أو Kubernetes أو نموذج LLM الخاص بك (Ollama / vLLM / BYOK)، أو استخدم ScanDrix Cloud.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">الموقع الإلكتروني</a> ·
  <a href="https://discord.gg/scandrix">المجتمع</a> ·
  <a href="https://docs.scandrix.dev">التوثيق</a> ·
  <strong><a href="https://app.scandrix.dev">جرّب ScanDrix Cloud</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">دليل الاستضافة الذاتية</a></strong>
</div>

## البدء السريع للاستضافة الذاتية في 60 ثانية

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## لماذا تختار الفرق ScanDrix

- **غير مقيد بنموذج محدد**: استخدم Claude أو GPT أو Gemini أو DeepSeek أو Llama أو Mistral أو Groq أو vLLM أو Ollama أو أي نقطة نهاية متوافقة مع OpenAI.
- **بدون هامش ربح على تكاليف LLM**: استخدم بيانات اعتماد المزود الخاصة بك (BYOK) مباشرةً أو ScanDrix Credits المدفوعة مسبقًا بتكلفة المزود. دون رسوم خفية.
- **يتعلم من سياقك**: يتكيف Drixy مع معمارية المستودع ومخطط رموز AST ومعايير فريقك وسير العمل.
- **أنت تضع القواعد**: عرّف قواعد مراجعة Drixy المخصصة بلغة طبيعية أو في `.scandrix.yml` وحدد نطاقها عبر المؤسسات أو المستودعات أو مسارات الملفات.
- **الخصوصية والأمان**: لا يُستخدم الكود المصدري أبدًا لتدريب النماذج الأساسية، ويُفرض عزل المستأجرين عبر PostgreSQL Row-Level Security (`FORCE RLS`)، وتُشفّر الأسرار باستخدام AES-256-GCM (`KMS`)، مع دعم بيئات الاستضافة الذاتية والمعزولة عن الإنترنت (air-gapped). ترسل النسخ المستضافة ذاتيًا نبضة مجهولة الهوية مرة واحدة يوميًا حسب توقيت UTC تحتوي فقط على عدادات مجمّعة — بدون كود أو أسماء أو معرفات. يمكنك إيقافها عبر `SCANDRIX_TELEMETRY_DISABLED=true`. راجع [معالجة البيانات](https://docs.scandrix.dev/how-to-use/security/data-handling).
- **سير عمل Git أصلي**: يعمل مباشرةً داخل PRs على GitHub وGitLab وBitbucket وAzure DevOps وForgejo.
- **جاهز لـ CI/CD وMCP**: ادمج بوابات سياسات AST + LLM وقواعد Drixy وأدوات Model Context Protocol (MCP) ضمن سير عمل فريقك.
- **أثر تشغيلي واضح**: تتبّع مقاييس التسليم في Cockpit وتقارير DORA وفعالية Drixy Rules والنتائج غير المحلولة عبر طلبات السحب.

## أبرز مزايا مراجعة الكود بالذكاء الاصطناعي المستضافة ذاتيًا وBYOK وMCP

<details>
  <summary><strong>🔑 أحضر مفتاحك الخاص (Bring Your Own Key)</strong></summary>
<br />
اربط بيانات اعتماد المزود الخاصة بك واختر النماذج المستخدمة في مراجعات ScanDrix: OpenAI أو Anthropic أو Google Gemini أو Vertex AI أو Amazon Bedrock أو Azure OpenAI أو OpenRouter أو Groq أو DeepSeek أو Novita أو Moonshot أو Mistral أو نقاط نهاية vLLM وOllama المستضافة ذاتيًا. تُشفّر بيانات الاعتماد باستخدام AES-256-GCM وتبقى الفوترة مباشرةً عبر حساب المزود الخاص بك دون أي هامش ربح على LLM.

<br />
<br />

تعرّف على المزيد في [دليل BYOK](https://docs.scandrix.dev/how-to-use/byok).

</details>

<br />

<details>
  <summary><strong>📈 استهلاك الرموز (Token Usage)</strong></summary>
<br />
تتبّع استهلاك الرموز عبر مراجعات الكود بالذكاء الاصطناعي، وافحص محركات التكلفة لكل مستودع، واضبط حدود الإنفاق والذروة للحفاظ على قابلية التنبؤ بتكاليف النماذج مع توسع الاستخدام.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
تتيح Drixy Rules للفرق تعريف تعليمات المراجعة والأمان بلغة طبيعية (من لوحة التحكم أو عبر <code>.scandrix.yml</code> / <code>.drixy/rules</code>) وتطبيقها على المؤسسات أو المستودعات أو أنماط المسارات أو مصادر القواعد العامة. يستخدم Drixy هذه القواعد كسياق عند مراجعة pull requests ويتيح لك معاينة أثرها عبر Dry Runs على طلبات سحب سابقة قبل التفعيل.

<br />
<br />

تعرّف على المزيد في [دليل Drixy Rules](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules).

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
يساعد Cockpit الفرق على تتبّع تغطية مراجعات ScanDrix ومقاييس هندسة DORA وزمن دورة PR وجاهزية قائمة الدمج ومعدلات تطابق Drixy Rules وصحة مسار التسليم عبر المؤسسة.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
تتبّع تلقائيًا الاقتراحات غير المطبّقة من طلبات السحب المغلقة حسب الحالة والخطورة والفئة والمستودع، ودع Drixy يضع علامة الحل تلقائيًا عند وصول الإصلاح في PR مستقبلي.

</details>

## ابدأ الآن

اختر سير العمل الذي يناسب طريقتك في استخدام ScanDrix.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ جرّب ScanDrix Cloud</h3>
      ابدأ مراجعة pull requests خلال دقائق دون إدارة بنية تحتية، مع BYOK أو ScanDrix Credits ومقاييس التسليم في Cockpit.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">إنشاء حساب مجاني</a> ·
      <a href="https://www.scandrix.dev/pricing">عرض الأسعار</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 استضف ScanDrix ذاتيًا</h3>
      انشر على Docker Compose أو Kubernetes أو AWS ECS Terraform مع GitHub وGitLab وBitbucket وAzure DevOps وForgejo وOllama/vLLM.
      <br />
      <sub>المتطلبات: ≥ 4 vCPU و8 GB RAM وPostgreSQL 16 (<code>pgvector</code>) وRedis وRabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">دليل التثبيت</a> ·
      <a href="https://www.scandrix.dev/book">حجز عرض توضيحي</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 استكشف التوثيق</h3>
      اربط المستودعات، وأعدّ BYOK أو النماذج المحلية، واكتب قواعد Drixy Rules مخصصة، واستعرض تحليلات الأمان وDORA.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">البدء السريع</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ المساهمة محليًا</h3>
      شغّل واجهة Go الخلفية والعامل (worker) وبوابة webhooks والخدمات الداعمة محليًا:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">دليل المساهمة</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">توثيق البدء السريع</a>
    </td>
  </tr>
</table>

## بنية المستودع

يعتمد ScanDrix على مستودع أحادي معياري بلغة Go (`github.com/scandrix/backend`) إلى جانب مستودع الواجهة الأمامية (`ScanDrix-Dashboard`) ومستودع الموقع والتوثيق (`ScanDrix-website`).

```txt
ScanDrix/
├── cmd/
│   ├── api/              # خادم Chi HTTP REST API
│   ├── server/           # ملف تنفيذي مجمّع للوحة التحكم (نقطة دخول Docker)
│   ├── worker/           # مستهلك مسار المراجعة ومجدول cron ومُرحِّل outbox
│   ├── webhooks/         # مدقق تواقيع ومستقبل webhooks لمزودي Git
│   └── mcp-manager/      # دليل اتصالات MCP ومدير OAuth
├── internal/
│   ├── review/           # مسار مراجعة PR من 16 مرحلة وإطار التحقق
│   ├── agentharness/     # حلقة وكيل متعددة النقّاد مستقلة عن المزود
│   ├── llm/              # بوابة LLM متعددة المزودين وطبقة BYOK مشفرة
│   ├── platform/         # محولات SCM (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # قواعد حتمية ومحللات AST ومحرك قواعد Drixy
│   └── database/         # مستودعات pgx/v5 مع عزل المستأجرين عبر PostgreSQL RLS
├── migrations/           # ترحيلات SQL (001–101) وسكربتات أدوار أقل امتيازًا
├── skills/               # مهارات وكلاء محررات الذكاء الاصطناعي المدمجة (SKILL.md)
├── evals/                # إطار تقييم حتمي دون اتصال
├── monitoring/           # لوحات Grafana وتنبيهات SLO وأدلة Axiom APL
└── infra/ & docker/      # AWS Terraform (infra/terraform/) وإعدادات Compose والحاويات
```

| المسار | الغرض |
| --- | --- |
| `cmd/api` & `cmd/server` | واجهة Go الرئيسية للمصادقة والمؤسسات وDrixy Rules والفوترة وSSO/SCIM والتكاملات وتنسيق المراجعات. |
| `cmd/worker` | مستهلك بالخلفية لتنفيذ مراجعات PR وتجميعات DORA وحل الاقتراحات وترحيل outbox ونبضة القياس عن بُعد. |
| `cmd/webhooks` | بوابة استقبال webhooks للتحقق من التواقيع وإدخال الأحداث في الطابور من GitHub وGitLab وBitbucket وAzure DevOps وForgejo. |
| `internal/review` & `internal/agentharness` | مسار مراجعة PR متعدد المراحل وتقييم تعقيد AST وجدار حماية أمني وحلقة تحقق تنافسية. |
| `internal/llm` | بوابة LLM مدمجة وطبقة BYOK مشفرة تدعم أكثر من 20+ مزود استدلال مستضافًا ومحليًا. |

للاطلاع على تعليمات الإعداد الكاملة، اتبع [`CONTRIBUTING.md`](./CONTRIBUTING.md) أو [توثيق البدء السريع](https://docs.scandrix.dev/how-to-use/quickstart).

## Community مقابل Teams مقابل Enterprise

| الميزة | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| السعر | مجاني | $10/مطور شهريًا أو $8/مطور سنويًا (₹850/مطور شهريًا أو ₹680/مطور سنويًا) + رصيد مسبق الدفع اختياري | مخصص |
| الترخيص | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| الاستضافة | استضافة ذاتية **أو** ScanDrix Cloud | ScanDrix Cloud (تجربة مجانية لمدة 14 يومًا) | VPC مستضافة ذاتيًا / air-gapped **أو** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| استخدام PRs | طلبات PR غير محدودة باستخدام مفتاح API الخاص بك | طلبات PR غير محدودة باستخدام BYOK أو ScanDrix Credits | طلبات PR غير محدودة (BYOK أو LLM داخلي أو مُدار بواسطة ScanDrix) |
| أعضاء مساحة العمل | غير محدود | غير محدود (يُحتسب المقعد فقط لمؤلفي مراجعات الذكاء الاصطناعي النشطين) | غير محدود |
| Drixy Rules | حتى 10 قواعد نشطة | غير محدود + مصادر قواعد عامة | غير محدود + مصادر قواعد عامة |
| الإضافات المتصلة | حتى 3 | غير محدود | غير محدود |
| Drixy Issues وSecurity Memory | ✅ | ✅ | ✅ |
| Heavy Mode وبوابات ما قبل الدمج وتعديلات الإصلاح الموثقة | ❌ | ✅ | ✅ |
| مقاييس الهندسة / Cockpit وDORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO وتوفير SCIM | ❌ | ❌ | ✅ |
| RBAC دقيق وسجلات التدقيق ومزامنة مستودع البيانات | ❌ | ❌ | ✅ |
| النشر والدعم | دعم مجتمع Discord | مجتمع Discord + دعم عبر البريد الإلكتروني · طابور أولوية وعنوان IP خروج ثابت | Air-gapped / VPC خاصة + تهيئة مخصصة واتفاقية مستوى خدمة 99.9% SLA |

[قارن جميع الخطط →](https://www.scandrix.dev/pricing)

## الموارد

| المورد | الوصف |
| --- | --- |
| [الموقع الإلكتروني](https://www.scandrix.dev) | تعرّف على المزيد حول ScanDrix وقدراته وأسعاره. |
| [التوثيق](https://docs.scandrix.dev) | أدلة الإعداد وتوثيق المنتج وتعليمات الاستضافة الذاتية. |
| [ScanDrix Cloud](https://app.scandrix.dev) | ابدأ مراجعة pull requests دون إدارة بنية تحتية. |
| [دليل الاستضافة الذاتية](https://docs.scandrix.dev/how-to-deploy/self-hosted) | انشر ScanDrix على Docker Compose أو Kubernetes أو شبكات VPC المعزولة. |
| [مجتمع Discord](https://discord.gg/scandrix) | اطرح الأسئلة واحصل على مساعدة في الإعداد وتواصل مع فريق ScanDrix. |
| [الأسعار](https://www.scandrix.dev/pricing) | قارن بين نسخ Community وTeams وEnterprise. |
| [حجز عرض توضيحي](https://www.scandrix.dev/book) | تحدّث مع فريق ScanDrix حول الإعداد أو الاستضافة الذاتية أو احتياجات المؤسسات. |

## الترخيص

ScanDrix هو برنامج مفتوح المصدر بترخيص واحد صادر بموجب **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)**.

## المساهمة

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

نرحب بالمساهمات بجميع أحجامها بموجب **AGPL-3.0**!

صحّح خطأً إملائيًا، أو حسّن التوثيق، أو أبلغ عن خلل، أو اقترح ميزة، أو افتح pull request لشيء ترى أنه ينبغي أن يكون موجودًا. راجع [`CONTRIBUTING.md`](./CONTRIBUTING.md) للبدء محليًا.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">الأمان</a> ·
  <a href="https://www.scandrix.dev/terms">الشروط</a> ·
  <a href="https://www.scandrix.dev/privacy">الخصوصية</a> ·
  <a href="https://www.scandrix.dev/subprocessors">المعالجون الفرعيون</a>
</div>
