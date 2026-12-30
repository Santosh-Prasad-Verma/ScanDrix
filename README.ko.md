<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — 오픈소스 AI 코드 리뷰 &amp; 보안 게이트</h1>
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
  <strong>한국어</strong> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>모든 pull request를 위한 빠른 오픈소스 AI 코드 리뷰 &amp; SAST 보안 게이트. 당신의 코드, 당신의 LLM, 당신의 규칙.</strong></div>

<br />

<div align="center">
  ScanDrix는 GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo의 pull request를 리뷰합니다.
  Docker, Kubernetes 또는 자체 LLM(Ollama / vLLM / BYOK)으로 셀프 호스팅하거나 ScanDrix Cloud를 사용하세요.
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">웹사이트</a> ·
  <a href="https://discord.gg/scandrix">커뮤니티</a> ·
  <a href="https://docs.scandrix.dev">문서</a> ·
  <strong><a href="https://app.scandrix.dev">ScanDrix Cloud 사용해 보기</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">셀프 호스팅 가이드</a></strong>
</div>

## 60초 셀프 호스팅 빠른 시작

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## 팀들이 ScanDrix를 선택하는 이유

- **모델 독립적**: Claude, GPT, Gemini, DeepSeek, Llama, Mistral, Groq, vLLM, Ollama 또는 모든 OpenAI 호환 엔드포인트를 사용할 수 있습니다.
- **LLM 비용 마진 제로**: 자체 제공자 자격 증명(BYOK)을 직접 사용하거나 제공자 원가 수준의 선불 ScanDrix Credits를 사용하세요. 숨겨진 할증이 없습니다.
- **컨텍스트 기반 학습**: Drixy는 저장소 아키텍처, AST 심볼 그래프, 규칙, 워크플로우에 적응합니다.
- **규칙은 직접 설정**: 자연어 또는 `.scandrix.yml`로 사용자 지정 Drixy 리뷰 규칙을 정의하고 조직, 저장소 또는 파일 경로별로 적용하세요.
- **개인정보 보호 및 보안**: 소스 코드는 파운데이션 모델 학습에 절대 사용되지 않으며, PostgreSQL Row-Level Security(`FORCE RLS`)로 테넌트를 격리하고, 시크릿은 AES-256-GCM(`KMS`)으로 암호화하며, 셀프 호스팅 및 에어갭(air-gapped) 러너를 지원합니다. 셀프 호스팅 인스턴스는 UTC 하루에 한 번 집계 카운터만 포함된 익명 하트비트를 전송합니다(코드, 이름, 식별자 제외). `SCANDRIX_TELEMETRY_DISABLED=true`로 비활성화할 수 있습니다. [데이터 처리](https://docs.scandrix.dev/how-to-use/security/data-handling)를 참고하세요.
- **네이티브 Git 워크플로우**: GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo의 PR에서 바로 동작합니다.
- **CI/CD 및 MCP 지원**: AST + LLM 정책 게이트, Drixy 규칙, Model Context Protocol (MCP) 도구를 팀 워크플로우에 통합하세요.
- **운영 효과**: Cockpit 딜리버리 지표, DORA 집계, Drixy Rule 효과, pull request의 미해결 항목을 추적하세요.

## 셀프 호스팅 AI 코드 리뷰, BYOK 및 MCP 주요 기능

<details>
  <summary><strong>🔑 자체 키 사용 (Bring Your Own Key)</strong></summary>
<br />
자체 제공자 자격 증명을 연결하고 ScanDrix 리뷰에 사용할 모델을 선택하세요: OpenAI, Anthropic, Google Gemini, Vertex AI, Amazon Bedrock, Azure OpenAI, OpenRouter, Groq, DeepSeek, Novita, Moonshot, Mistral 또는 셀프 호스팅 vLLM 및 Ollama 엔드포인트. 자격 증명은 AES-256-GCM으로 암호화되며, LLM 마진 없이 제공자 요금이 계정에 직접 청구됩니다.

<br />
<br />

자세한 내용은 [BYOK 가이드](https://docs.scandrix.dev/how-to-use/byok)에서 확인하세요.

</details>

<br />

<details>
  <summary><strong>📈 토큰 사용량</strong></summary>
<br />
AI 코드 리뷰 전반의 토큰 소비량을 추적하고, 저장소별 비용 요인을 확인하며, 지출 가드레일과 버스트 한도를 설정해 도입이 확대되어도 모델 사용량을 예측 가능하게 유지하세요.

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules를 사용하면 팀이 자연어로(대시보드 또는 <code>.scandrix.yml</code> / <code>.drixy/rules</code>에서) 리뷰 및 보안 지침을 정의하고 조직, 저장소, 경로 패턴 또는 전역 규칙 소스에 적용할 수 있습니다. Drixy는 pull request 리뷰 시 이 규칙들을 컨텍스트로 사용하며, 적용 전에 과거 PR을 대상으로 한 Dry Runs로 영향을 미리 확인할 수 있습니다.

<br />
<br />

자세한 내용은 [Drixy Rules 가이드](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules)에서 확인하세요.

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit은 조직 전체에서 ScanDrix 리뷰 커버리지, DORA 엔지니어링 지표, PR 사이클 타임, 병합 큐 준비 상태, Drixy Rule 적중률 및 딜리버리 파이프라인 상태를 추적하도록 도와줍니다.

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
닫힌 pull request에서 반영되지 않은 제안을 상태, 심각도, 카테고리, 저장소별로 자동 추적하고, 이후 PR에 수정 사항이 반영되면 Drixy가 자동으로 해결됨으로 표시합니다.

</details>

## 시작하기

ScanDrix를 사용하는 방식에 맞는 워크플로우를 선택하세요.

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ ScanDrix Cloud 사용해 보기</h3>
      인프라 관리 없이 BYOK 또는 ScanDrix Credits와 Cockpit 딜리버리 지표로 몇 분 만에 pull request 리뷰를 시작하세요.
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">무료 계정 만들기</a> ·
      <a href="https://www.scandrix.dev/pricing">요금 보기</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 ScanDrix 셀프 호스팅</h3>
      GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo 및 Ollama/vLLM과 함께 Docker Compose, Kubernetes 또는 AWS ECS Terraform에 배포하세요.
      <br />
      <sub>요구 사양: ≥ 4 vCPU, 8 GB RAM, PostgreSQL 16(<code>pgvector</code>), Redis, RabbitMQ.</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">설치 가이드</a> ·
      <a href="https://www.scandrix.dev/book">데모 예약</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 문서 살펴보기</h3>
      저장소 연결, BYOK 또는 로컬 모델 구성, 사용자 지정 Drixy Rules 작성, 보안 및 DORA 분석 확인 방법을 살펴보세요.
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">빠른 시작</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ 로컬에서 기여하기</h3>
      Go 백엔드 API, 워커, 웹훅 게이트웨이 및 백킹 서비스를 로컬에서 실행하세요:
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">기여 가이드</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">빠른 시작 문서</a>
    </td>
  </tr>
</table>

## 저장소 구조

ScanDrix는 모듈형 Go 모노레포(`github.com/scandrix/backend`)와 별도의 프런트엔드(`ScanDrix-Dashboard`) 및 마케팅/문서(`ScanDrix-website`) 저장소로 구성되어 있습니다.

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST API 서버
│   ├── server/           # 통합 컨트롤 플레인 바이너리 (Docker 엔트리포인트)
│   ├── worker/           # 리뷰 파이프라인 컨슈머, cron 스케줄러 & outbox 릴레이
│   ├── webhooks/         # Git 제공자 웹훅 서명 검증 및 수집 게이트웨이
│   └── mcp-manager/      # MCP 연결 카탈로그 & OAuth 매니저
├── internal/
│   ├── review/           # 16단계 PR 리뷰 파이프라인 & 검증 하네스
│   ├── agentharness/     # 제공자 독립적 멀티 크리틱 에이전트 루프
│   ├── llm/              # 멀티 프로바이더 LLM 게이트웨이 & 암호화된 BYOK 계층
│   ├── platform/         # SCM 어댑터 (GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo)
│   ├── rules/ & drixy/   # 결정론적 규칙, AST 분석기 & Drixy 규칙 엔진
│   └── database/         # PostgreSQL RLS 테넌트 격리가 적용된 pgx/v5 저장소
├── migrations/           # SQL 마이그레이션 (001–101) & 최소 권한 런타임 역할 스크립트
├── skills/               # 기본 제공 AI 에디터 에이전트 스킬 (SKILL.md)
├── evals/                # 오프라인 결정론적 평가 하네스
├── monitoring/           # Grafana 대시보드, SLO 알림 & Axiom APL 가이드
└── infra/ & docker/      # AWS Terraform (infra/terraform/), Compose & 컨테이너 설정
```

| 경로 | 역할 |
| --- | --- |
| `cmd/api` & `cmd/server` | 인증, 조직, Drixy Rules, 결제, SSO/SCIM, 연동 및 리뷰 오케스트레이션을 담당하는 메인 Go API. |
| `cmd/worker` | PR 리뷰 실행, DORA 집계, 제안 해결, outbox 릴레이, 텔레메트리 비콘을 처리하는 백그라운드 컨슈머. |
| `cmd/webhooks` | GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo의 서명을 검증하고 이벤트를 큐에 넣는 웹훅 수집 게이트웨이. |
| `internal/review` & `internal/agentharness` | 다단계 PR 리뷰 파이프라인, AST 복잡도 점수화, 보안 방화벽 및 적대적 검증 루프. |
| `internal/llm` | 20+ 호스팅 및 로컬 추론 제공자를 지원하는 내장 LLM 게이트웨이와 암호화된 BYOK 계층. |

전체 설정 안내는 [`CONTRIBUTING.md`](./CONTRIBUTING.md) 또는 [빠른 시작 문서](https://docs.scandrix.dev/how-to-use/quickstart)를 참고하세요.

## Community vs. Teams vs. Enterprise

| 기능 | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| 가격 | 무료 | $10/개발자 월간 또는 $8/개발자 연간 (₹850/개발자 월간 또는 ₹680/개발자 연간) + 선택형 선불 크레딧 | 맞춤 견적 |
| 라이선스 | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| 호스팅 | 셀프 호스팅 **또는** ScanDrix Cloud | ScanDrix Cloud (14일 무료 체험) | 셀프 호스팅 VPC / 에어갭 **또는** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR 사용량 | 자체 API 키로 무제한 PR | BYOK 또는 ScanDrix Credits로 무제한 PR | 무제한 PR (BYOK, 내부 LLM 또는 ScanDrix 관리형) |
| 워크스페이스 멤버 | 무제한 | 무제한 (활성 AI 리뷰 작성자에 대해서만 과금) | 무제한 |
| Drixy Rules | 최대 10개의 활성 규칙 | 무제한 + 전역 규칙 소스 | 무제한 + 전역 규칙 소스 |
| 연결된 플러그인 | 최대 3개 | 무제한 | 무제한 |
| Drixy Issues & Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode, 병합 전 게이트 및 검증된 수정 커밋 | ❌ | ✅ | ✅ |
| 엔지니어링 지표 / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & SCIM 프로비저닝 | ❌ | ❌ | ✅ |
| 세분화된 RBAC, 감사 로그 & 데이터 웨어하우스 동기화 | ❌ | ❌ | ✅ |
| 배포 및 지원 | Discord 커뮤니티 지원 | Discord 커뮤니티 + 이메일 지원 · 우선순위 큐 & 고정 이그레스 IP | 에어갭 / 프라이빗 VPC + 전담 온보딩 & 99.9% SLA |

[모든 플랜 비교하기 →](https://www.scandrix.dev/pricing)

## 리소스

| 리소스 | 설명 |
| --- | --- |
| [웹사이트](https://www.scandrix.dev) | ScanDrix의 기능과 요금에 대해 자세히 알아보세요. |
| [문서](https://docs.scandrix.dev) | 설정 가이드, 제품 문서 및 셀프 호스팅 안내. |
| [ScanDrix Cloud](https://app.scandrix.dev) | 인프라 관리 없이 pull request 리뷰를 시작하세요. |
| [셀프 호스팅 가이드](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Docker Compose, Kubernetes 또는 에어갭 VPC에 ScanDrix를 배포하세요. |
| [Discord 커뮤니티](https://discord.gg/scandrix) | 질문하고 설정 도움을 받으며 ScanDrix 팀과 소통하세요. |
| [요금](https://www.scandrix.dev/pricing) | Community, Teams, Enterprise 에디션을 비교하세요. |
| [데모 예약](https://www.scandrix.dev/book) | 설정, 셀프 호스팅 또는 엔터프라이즈 요구 사항에 대해 ScanDrix 팀과 상담하세요. |

## 라이선스

ScanDrix는 **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)** 하에 단일 라이선스로 배포되는 오픈소스 소프트웨어입니다.

## 기여하기

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

**AGPL-3.0** 하에 어떤 규모의 기여든 환영합니다!

오타 수정, 문서 개선, 버그 제보, 기능 제안, 또는 필요하다고 생각되는 변경 사항의 pull request를 열어 주세요. 로컬에서 시작하려면 [`CONTRIBUTING.md`](./CONTRIBUTING.md)를 참고하세요.

---

<div align="center">
  <a href="https://www.scandrix.dev/security">보안</a> ·
  <a href="https://www.scandrix.dev/terms">약관</a> ·
  <a href="https://www.scandrix.dev/privacy">개인정보</a> ·
  <a href="https://www.scandrix.dev/subprocessors">하위 처리자</a>
</div>
