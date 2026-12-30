<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — ओपन-सोर्स AI कोड रिव्यू और सुरक्षा गेट</h1>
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
  <strong>हिन्दी</strong> ·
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

<div align="center"><strong>हर pull request के लिए तेज़, ओपन-सोर्स AI कोड रिव्यू और SAST सुरक्षा गेट। आपका कोड, आपका LLM, आपके नियम।</strong></div>

<br />

<div align="center">
  ScanDrix GitHub, GitLab, Bitbucket, Azure DevOps, और Forgejo पर pull requests का रिव्यू करता है।
  Docker, Kubernetes, या अपने खुद के LLM (Ollama / vLLM / BYOK) के साथ सेल्फ़-होस्ट करें, या ScanDrix Cloud का उपयोग करें।
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">वेबसाइट</a> ·
  <a href="https://discord.gg/scandrix">कम्युनिटी</a> ·
  <a href="https://docs.scandrix.dev">डॉक्यूमेंटेशन</a> ·
  <strong><a href="https://app.scandrix.dev">ScanDrix Cloud आज़माएं</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">सेल्फ़-होस्ट गाइड</a></strong>
</div>

## 60-सेकंड में सेल्फ़-होस्टेड क्विकस्टार्ट

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## टीमें ScanDrix क्यों चुनती हैं

- **मॉडल-स्वतंत्र (Model Agnostic)**: Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama, या किसी भी OpenAI-कम्पैटिबल एंडपॉइंट का उपयोग करें।
- **LLM लागत पर शून्य मार्कअप**: सीधे अपने प्रोवाइडर क्रेडेंशियल (BYOK) या प्रोवाइडर की लागत पर प्रीपेड ScanDrix Credits का उपयोग करें। कोई छिपे हुए शुल्क नहीं।
- **आपके कॉन्टेक्स्ट से सीखता है**: Drixy आपकी रिपॉज़िटरी आर्किटेक्चर, AST सिंबल ग्राफ़, मानकों और वर्कफ़्लो के अनुसार ढलता है।
- **नियम आप तय करते हैं**: सामान्य भाषा में या `.scandrix.yml` में कस्टम Drixy रिव्यू नियम परिभाषित करें और उन्हें orgs, repos, या फ़ाइल पाथ पर लागू करें।
- **गोपनीयता और सुरक्षा**: सोर्स कोड का उपयोग फ़ाउंडेशन मॉडल को ट्रेन करने के लिए कभी नहीं किया जाता, PostgreSQL Row-Level Security (`FORCE RLS`) से टेनेंट आइसोलेशन सुनिश्चित होता है, सीक्रेट्स AES-256-GCM (`KMS`) से एन्क्रिप्टेड रहते हैं, और सेल्फ़-होस्टेड या एयर-गैप्ड रनर समर्थित हैं। सेल्फ़-होस्टेड इंस्टेंस प्रति UTC दिन केवल एग्रीगेटेड काउंटर के साथ एक अनाम हार्टबीट भेजते हैं — कोई कोड, नाम, या पहचानकर्ता नहीं। ऑप्ट-आउट करने के लिए `SCANDRIX_TELEMETRY_DISABLED=true` सेट करें। देखें [डेटा हैंडलिंग](https://docs.scandrix.dev/how-to-use/security/data-handling)।
- **नेटिव Git वर्कफ़्लो**: GitHub, GitLab, Bitbucket, Azure DevOps, और Forgejo के PRs में सीधे काम करता है।
- **CI/CD और MCP तैयार**: अपनी टीम वर्कफ़्लो में AST + LLM पॉलिसी गेट्स, Drixy नियम, और Model Context Protocol (MCP) टूलिंग एकीकृत करें।
- **ऑपरेशनल प्रभाव**: Cockpit डिलीवरी मेट्रिक्स, DORA रोलअप, Drixy Rule प्रभावशीलता और pull requests में अनसुलझी कमियों को ट्रैक करें।

## सेल्फ़-होस्टेड AI कोड रिव्यू, BYOK और MCP मुख्य विशेषताएँ

<details>
  <summary><strong>🔑 अपनी खुद की कुंजी लाएँ (Bring Your Own Key)</strong></summary>
<br />
अपने खुद के प्रोवाइडर क्रेडेंशियल जोड़ें और ScanDrix रिव्यू के लिए मॉडल चुनें: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral, या सेल्फ़-होस्टेड vLLM और Ollama एंडपॉइंट। क्रेडेंशियल AES-256-GCM से एन्क्रिप्ट होते हैं और प्रोवाइडर बिलिंग बिना किसी LLM मार्कअप के सीधे आपके खाते में रहती है।

<br />
<br />

अधिक जानकारी के लिए [BYOK गाइड](https://docs.scandrix.dev/how-to-use/byok) पढ़ें।

</details>

<br />

<details>
  <summary><strong>📈 टोकन उपयोग (Token Usage)</strong></summary>
<br />
AI कोड रिव्यू में टोकन खपत ट्रैक करें, प्रति-रिपॉज़िटरी लागत के कारणों की जाँच करें, खर्च की सीमाएँ (spend guardrails) और बर्स्ट लिमिट्स सेट करें, और उपयोग बढ़ने पर भी मॉडल लागत को अनुमानित बनाए रखें।

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules टीमों को सामान्य भाषा में (डैशबोर्ड या <code>.scandrix.yml</code> / <code>.drixy/rules</code> से) रिव्यू और सुरक्षा निर्देश परिभाषित करने तथा उन्हें संगठनों, रिपॉज़िटरी, पाथ पैटर्न या ग्लोबल रूल सोर्स पर लागू करने की सुविधा देते हैं। Drixy pull requests के रिव्यू के समय इन नियमों को कॉन्टेक्स्ट के रूप में उपयोग करता है और लागू करने से पहले पुराने PRs पर Dry Runs से प्रभाव का पूर्वावलोकन करने देता है।

<br />
<br />

अधिक जानकारी के लिए [Drixy Rules गाइड](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules) पढ़ें।

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit टीमों को पूरे संगठन में ScanDrix रिव्यू कवरेज, DORA इंजीनियरिंग मेट्रिक्स, PR साइकिल टाइम, मर्ज क्यू की तैयारी, Drixy Rule हिट रेट्स और डिलीवरी पाइपलाइन के स्वास्थ्य को ट्रैक करने में मदद करता है।

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
बंद हुए pull requests से लागू न हुए सुझावों को स्थिति, गंभीरता, श्रेणी और रिपॉज़िटरी के अनुसार अपने आप ट्रैक करें, और भविष्य के किसी PR में फिक्स आने पर Drixy उन्हें स्वचालित रूप से हल (resolved) चिह्नित कर देता है।

</details>

## शुरुआत करें

वह वर्कफ़्लो चुनें जो ScanDrix के उपयोग के आपके तरीके से मेल खाता हो।

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ ScanDrix Cloud आज़माएं</h3>
      बिना किसी इन्फ़्रास्ट्रक्चर प्रबंधन, BYOK या ScanDrix Credits, और Cockpit डिलीवरी मेट्रिक्स के साथ मिनटों में pull requests का रिव्यू शुरू करें।
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">मुफ़्त खाता बनाएँ</a> ·
      <a href="https://www.scandrix.dev/pricing">कीमतें देखें</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 ScanDrix सेल्फ़-होस्ट करें</h3>
      GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo, और Ollama/vLLM के साथ Docker Compose, Kubernetes, या AWS ECS Terraform पर डिप्लॉय करें।
      <br />
      <sub>आवश्यकताएँ: ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16 (<code>pgvector</code>), Redis, और RabbitMQ।</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">इंस्टॉलेशन गाइड</a> ·
      <a href="https://www.scandrix.dev/book">डेमो शेड्यूल करें</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 डॉक्यूमेंटेशन देखें</h3>
      रिपॉज़िटरी जोड़ें, BYOK या लोकल मॉडल कॉन्फ़िगर करें, कस्टम Drixy Rules लिखें, और सुरक्षा व DORA एनालिटिक्स देखें।
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">क्विकस्टार्ट</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ लोकल योगदान दें</h3>
      Go बैकएंड API, वर्कर, वेबहुक गेटवे और बैकिंग सेवाएँ लोकल रूप से चलाएँ:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">योगदान गाइड</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">क्विकस्टार्ट डॉक्स</a>
    </td>
  </tr>
</table>

## रिपॉज़िटरी संरचना

ScanDrix एक मॉड्यूलर Go मोनोरेपो (`github.com/scandrix/backend`) के साथ-साथ सहयोगी फ़्रंटएंड (`ScanDrix-Dashboard`) और मार्केटिंग/डॉक्स (`ScanDrix-website`) रिपॉज़िटरी के रूप में व्यवस्थित है।

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST API सर्वर
│   ├── server/           # संयुक्त कंट्रोल-प्लेन बाइनरी (Docker एंट्रीपॉइंट)
│   ├── worker/           # रिव्यू पाइपलाइन कंज्यूमर, क्रॉन शेड्यूलर और आउटबॉक्स रिले
│   ├── webhooks/         # Git प्रोवाइडर वेबहुक सिग्नेचर वेरीफ़ायर और इंजेशन
│   └── mcp-manager/      # MCP कनेक्शन कैटलॉग और OAuth मैनेजर
├── internal/
│   ├── review/           # 16-स्टेज PR रिव्यू पाइपलाइन और वेरीफ़िकेशन हार्नेस
│   ├── agentharness/     # प्रोवाइडर-स्वतंत्र मल्टी-क्रिटिक एजेंट लूप
│   ├── llm/              # मल्टी-प्रोवाइडर LLM गेटवे और एन्क्रिप्टेड BYOK लेयर
│   ├── platform/         # SCM एडॉप्टर (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # डिटरमिनिस्टिक नियम, AST एनालाइज़र और Drixy रूल इंजन
│   └── database/         # PostgreSQL RLS टेनेंट आइसोलेशन के साथ pgx/v5 रिपॉज़िटरी
├── migrations/           # SQL माइग्रेशन (001–101) और न्यूनतम-विशेषाधिकार रनटाइम रोल स्क्रिप्ट्स
├── skills/               # बंडल किए गए AI एडिटर एजेंट स्किल्स (SKILL.md)
├── evals/                # ऑफ़लाइन डिटरमिनिस्टिक इवैल्यूएशन हार्नेस
├── monitoring/           # Grafana डैशबोर्ड, SLO अलर्ट और Axiom APL गाइड
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose और कंटेनर कॉन्फ़िग
```

| पाथ | उद्देश्य |
| --- | --- |
| `cmd/api` & `cmd/server` | auth, संगठनों, Drixy Rules, बिलिंग, SSO/SCIM, इंटीग्रेशन और रिव्यू ऑर्केस्ट्रेशन के लिए मुख्य Go API। |
| `cmd/worker` | PR रिव्यू निष्पादन, DORA रोलअप, सुझाव समाधान, आउटबॉक्स रिले और टेलीमेट्री बीकन के लिए बैकग्राउंड कंज्यूमर। |
| `cmd/webhooks` | GitHub, GitLab, Bitbucket, Azure DevOps और Forgejo से सिग्नेचर सत्यापित करने और इवेंट्स को क्यू करने वाला वेबहुक इंजेशन गेटवे। |
| `internal/review` & `internal/agentharness` | मल्टी-स्टेज PR रिव्यू पाइपलाइन, AST कॉम्प्लेक्सिटी स्कोरिंग, सुरक्षा फ़ायरवॉल और एडवरसरियल वेरीफ़ायर लूप। |
| `internal/llm` | 20+ होस्टेड और लोकल इंफ़रेंस प्रोवाइडरों का समर्थन करने वाला इन-रेपो LLM गेटवे और एन्क्रिप्टेड BYOK लेयर। |

पूर्ण सेटअप निर्देशों के लिए [`CONTRIBUTING.md`](./CONTRIBUTING.md) या [क्विकस्टार्ट डॉक्स](https://docs.scandrix.dev/how-to-use/quickstart) का पालन करें।

## Community बनाम Teams बनाम Enterprise

| फ़ीचर | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| कीमत | मुफ़्त | $10/डेव मासिक या $8/डेव वार्षिक (₹850/डेव मासिक या ₹680/डेव वार्षिक) + वैकल्पिक प्रीपेड क्रेडिट | कस्टम |
| लाइसेंस | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| होस्टिंग | सेल्फ़-होस्टेड **या** ScanDrix Cloud | ScanDrix Cloud (14-दिन का मुफ़्त ट्रायल) | सेल्फ़-होस्टेड VPC / एयर-गैप्ड **या** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR उपयोग | आपकी अपनी API कुंजी से असीमित PRs | BYOK या ScanDrix Credits से असीमित PRs | असीमित PRs (BYOK, आंतरिक LLM, या ScanDrix-प्रबंधित) |
| वर्कस्पेस सदस्य | असीमित | असीमित (सीट बिलिंग केवल सक्रिय AI रिव्यू लेखकों के लिए) | असीमित |
| Drixy Rules | 10 सक्रिय नियमों तक | असीमित + ग्लोबल रूल सोर्स | असीमित + ग्लोबल रूल सोर्स |
| कनेक्टेड प्लगइन्स | 3 तक | असीमित | असीमित |
| Drixy Issues और Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, प्री-मर्ज गेट्स और सत्यापित फिक्स कमिट्स | ❌ | ✅ | ✅ |
| इंजीनियरिंग मेट्रिक्स / Cockpit और DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO और SCIM प्रोविज़निंग | ❌ | ❌ | ✅ |
| ग्रैन्यूलर RBAC, ऑडिट लॉग और डेटा वेयरहाउस सिंक | ❌ | ❌ | ✅ |
| डिप्लॉयमेंट और सहायता | Discord कम्युनिटी सहायता | Discord कम्युनिटी + ईमेल सहायता · प्रायोरिटी क्यू और निश्चित ईग्रेस IP | एयर-गैप्ड / प्राइवेट VPC + समर्पित ऑनबोर्डिंग और 99.9% SLA |

[सभी प्लान की तुलना करें →](https://www.scandrix.dev/pricing)

## संसाधन

| संसाधन | विवरण |
| --- | --- |
| [वेबसाइट](https://www.scandrix.dev) | ScanDrix, इसकी क्षमताओं और कीमतों के बारे में अधिक जानें। |
| [डॉक्यूमेंटेशन](https://docs.scandrix.dev) | सेटअप गाइड, प्रोडक्ट डॉक्स और सेल्फ़-होस्टिंग निर्देश। |
| [ScanDrix Cloud](https://app.scandrix.dev) | बिना इन्फ़्रास्ट्रक्चर प्रबंधित किए pull requests का रिव्यू शुरू करें। |
| [सेल्फ़-होस्ट गाइड](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Docker Compose, Kubernetes या एयर-गैप्ड VPCs में ScanDrix डिप्लॉय करें। |
| [Discord कम्युनिटी](https://discord.gg/scandrix) | प्रश्न पूछें, सेटअप सहायता पाएँ और ScanDrix टीम से बात करें। |
| [कीमतें](https://www.scandrix.dev/pricing) | Community, Teams और Enterprise संस्करणों की तुलना करें। |
| [डेमो शेड्यूल करें](https://www.scandrix.dev/book) | सेटअप, सेल्फ़-होस्टिंग या एंटरप्राइज़ आवश्यकताओं के लिए ScanDrix टीम से बात करें। |

## लाइसेंस

ScanDrix **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)** के अंतर्गत जारी सिंगल-लाइसेंस्ड ओपन-सोर्स सॉफ़्टवेयर है।

## योगदान

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

हम **AGPL-3.0** के अंतर्गत हर आकार के योगदान का स्वागत करते हैं!

कोई टाइपो ठीक करें, डॉक्स बेहतर करें, बग रिपोर्ट करें, किसी फ़ीचर का सुझाव दें, या जो कुछ आपको लगता है मौजूद होना चाहिए उसके लिए pull request खोलें। लोकल रूप से शुरुआत करने के लिए [`CONTRIBUTING.md`](./CONTRIBUTING.md) देखें।

---

<div align="center">
  <a href="https://www.scandrix.dev/security">सुरक्षा</a> ·
  <a href="https://www.scandrix.dev/terms">शर्तें</a> ·
  <a href="https://www.scandrix.dev/privacy">गोपनीयता</a> ·
  <a href="https://www.scandrix.dev/subprocessors">सबप्रोसेसर्स</a>
</div>
