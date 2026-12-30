<div align="center">
  <img alt="ScanDrix" src="assets/ScanDrix_logo_img3.png" />
  <h1>ScanDrix — オープンソース AI コードレビュー &amp; セキュリティゲート</h1>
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
  <strong>日本語</strong> ·
  <a href="./README.fr.md">Français</a> ·
  <a href="./README.de.md">Deutsch</a> ·
  <a href="./README.pt-BR.md">Português (BR)</a> ·
  <a href="./README.ko.md">한국어</a> ·
  <a href="./README.ar.md">العربية</a> ·
  <a href="./README.ru.md">Русский</a>
</div>

<br />

<div align="center"><strong>すべての pull request に対応する高速・オープンソースの AI コードレビュー &amp; SAST セキュリティゲート。あなたのコード、あなたの LLM、あなたのルール。</strong></div>

<br />

<div align="center">
  ScanDrix は GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo 上の pull request をレビューします。
  Docker、Kubernetes、または独自の LLM（Ollama / vLLM / BYOK）でセルフホストすることも、ScanDrix Cloud を利用することもできます。
</div>

---

<div align="center">
  <a href="https://www.scandrix.dev">ウェブサイト</a> ·
  <a href="https://discord.gg/scandrix">コミュニティ</a> ·
  <a href="https://docs.scandrix.dev">ドキュメント</a> ·
  <strong><a href="https://app.scandrix.dev">ScanDrix Cloud を試す</a></strong> ·
  <strong><a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">セルフホストガイド</a></strong>
</div>

## 60 秒セルフホスト クイックスタート

```bash
git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git && cd ScanDrix
cp .env.example .env && make docker-up && make build
```

## チームが ScanDrix を選ぶ理由

- **モデル非依存**: Claude、GPT、Gemini、DeepSeek、Llama、Mistral、Groq、vLLM、Ollama、または任意の OpenAI 互換エンドポイントを使用できます。
- **LLM コストへの上乗せゼロ**: 自身のプロバイダー認証情報（BYOK）を直接使うか、プロバイダー原価のプリペイド ScanDrix Credits を利用できます。隠れた手数料はありません。
- **コンテキストから学習**: Drixy はリポジトリのアーキテクチャ、AST シンボルグラフ、規約、ワークフローに適応します。
- **ルールはあなたが決定**: 自然言語または `.scandrix.yml` でカスタム Drixy レビュールールを定義し、組織・リポジトリ・ファイルパス単位で適用できます。
- **プライバシーとセキュリティ**: ソースコードは基盤モデルの学習に一切使用されず、PostgreSQL Row-Level Security（`FORCE RLS`）でテナントを分離し、シークレットは AES-256-GCM（`KMS`）で暗号化され、セルフホストやエアギャップ環境にも対応しています。セルフホストインスタンスは 1 UTC 日あたり 1 回、集計カウンターのみを含む匿名ハートビートを送信します（コード・名前・識別子は含みません）。`SCANDRIX_TELEMETRY_DISABLED=true` でオプトアウトできます。詳細は[データ取り扱い](https://docs.scandrix.dev/how-to-use/security/data-handling)をご覧ください。
- **ネイティブ Git ワークフロー**: GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo の PR で直接動作します。
- **CI/CD & MCP 対応**: AST + LLM ポリシーゲート、Drixy ルール、Model Context Protocol (MCP) ツールをチームのワークフローに統合できます。
- **運用へのインパクト**: Cockpit のデリバリー指標、DORA 集計、Drixy Rule の効果、pull request 上の未解決の指摘事項を追跡できます。

## セルフホスト AI コードレビュー、BYOK、MCP の主な機能

<details>
  <summary><strong>🔑 自分のキーを持ち込む（Bring Your Own Key）</strong></summary>
<br />
自身のプロバイダー認証情報を接続し、ScanDrix レビューで使用するモデルを選択できます：OpenAI、Anthropic、Google Gemini、Vertex AI、Amazon Bedrock、Azure OpenAI、OpenRouter、Groq、DeepSeek、Novita、Moonshot、Mistral、またはセルフホストの vLLM / Ollama エンドポイント。認証情報は AES-256-GCM で暗号化され、LLM の上乗せなしでプロバイダーの請求が直接あなたのアカウントに行われます。

<br />
<br />

詳細は [BYOK ガイド](https://docs.scandrix.dev/how-to-use/byok)をご覧ください。

</details>

<br />

<details>
  <summary><strong>📈 トークン使用量</strong></summary>
<br />
AI コードレビュー全体のトークン消費を追跡し、リポジトリ別のコスト要因を確認し、支出ガードレールとバースト上限を設定して、導入拡大時もモデル利用コストを予測可能に保てます。

</details>

<br />

<details>
  <summary><strong>⚙️ Drixy Rules</strong></summary>
<br />
Drixy Rules を使うと、レビューおよびセキュリティ指示を自然言語で（ダッシュボードまたは <code>.scandrix.yml</code> / <code>.drixy/rules</code> から）定義し、組織・リポジトリ・パスパターン・グローバルルールソースに適用できます。Drixy は pull request のレビュー時にそれらのルールをコンテキストとして活用し、適用前に過去の PR に対する Dry Runs で影響をプレビューできます。

<br />
<br />

詳細は [Drixy Rules ガイド](https://docs.scandrix.dev/how-to-use/code-review/drixy-rules)をご覧ください。

</details>

<br />

<details>
  <summary><strong>📊 Cockpit</strong></summary>
<br />
Cockpit は組織全体で ScanDrix のレビューカバレッジ、DORA エンジニアリング指標、PR サイクルタイム、マージキュー準備状況、Drixy Rule ヒット率、デリバリーパイプラインの健全性を追跡するのに役立ちます。

</details>

<br />

<details>
  <summary><strong>🧩 Drixy Issues</strong></summary>
<br />
クローズされた pull request の未対応の提案をステータス・重大度・カテゴリ・リポジトリ別に自動追跡し、将来の PR で修正がマージされると Drixy が自動的に解決済みとしてマークします。

</details>

## はじめに

ScanDrix の利用方法に合ったワークフローを選択してください。

<table>
  <tr>
    <td width="50%" valign="top">
      <h3>☁️ ScanDrix Cloud を試す</h3>
      インフラ管理不要で、BYOK または ScanDrix Credits と Cockpit デリバリー指標を使って数分で pull request のレビューを始められます。
      <br /><br />
      <a href="https://app.scandrix.dev/sign-up">無料アカウントを作成</a> ·
      <a href="https://www.scandrix.dev/pricing">料金を見る</a>
    </td>
    <td width="50%" valign="top">
      <h3>🐳 ScanDrix をセルフホストする</h3>
      GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo、Ollama/vLLM に対応し、Docker Compose、Kubernetes、または AWS ECS Terraform にデプロイできます。
      <br />
      <sub>要件: ≥ 4 vCPU、8 GB RAM、PostgreSQL 16（<code>pgvector</code>）、Redis、RabbitMQ。</sub>
      <br /><br />
      <a href="https://docs.scandrix.dev/how-to-deploy/self-hosted">インストールガイド</a> ·
      <a href="https://www.scandrix.dev/book">デモを予約</a>
    </td>
  </tr>
  <tr>
    <td width="50%" valign="top">
      <h3>📚 ドキュメントを見る</h3>
      リポジトリの接続、BYOK やローカルモデルの設定、カスタム Drixy Rules の作成、セキュリティおよび DORA 分析の確認方法を学べます。
      <br /><br />
      <a href="https://docs.scandrix.dev/en/how_to_use/quickstart">クイックスタート</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/code_review/configs/drixy_rules">Drixy Rules</a> ·
      <a href="https://docs.scandrix.dev/en/how_to_use/byok">BYOK</a>
    </td>
    <td width="50%" valign="top">
      <h3>🛠️ ローカルでコントリビュート</h3>
      Go バックエンド API、ワーカー、Webhook ゲートウェイ、依存サービスをローカルで実行します：
      <br /><br />
      <code>git clone https://github.com/Santosh-Prasad-Verma/ScanDrix.git</code><br />
      <code>cd ScanDrix &amp;&amp; cp .env.example .env &amp;&amp; make docker-up build</code>
      <br /><br />
      <a href="./CONTRIBUTING.md">コントリビューションガイド</a> ·
      <a href="https://docs.scandrix.dev/how-to-use/quickstart">クイックスタートドキュメント</a>
    </td>
  </tr>
</table>

## リポジトリ構成

ScanDrix はモジュラーな Go モノレポ（`github.com/scandrix/backend`）を中心に、フロントエンド（`ScanDrix-Dashboard`）とマーケティング／ドキュメント（`ScanDrix-website`）のリポジトリで構成されています。

```txt
ScanDrix/
├── cmd/
│   ├── api/              # Chi HTTP REST API サーバー
│   ├── server/           # 統合コントロールプレーンバイナリ（Docker エントリポイント）
│   ├── worker/           # レビューパイプラインコンシューマー、cron スケジューラー、outbox リレー
│   ├── webhooks/         # Git プロバイダー Webhook 署名検証および受信ゲートウェイ
│   └── mcp-manager/      # MCP 接続カタログおよび OAuth マネージャー
├── internal/
│   ├── review/           # 16 ステージ PR レビューパイプラインおよび検証ハーネス
│   ├── agentharness/     # プロバイダー非依存のマルチクリティックエージェントループ
│   ├── llm/              # マルチプロバイダー LLM ゲートウェイおよび暗号化 BYOK レイヤー
│   ├── platform/         # SCM アダプター（GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo）
│   ├── rules/ & drixy/   # 決定論的ルール、AST アナライザー、Drixy ルールエンジン
│   └── database/         # PostgreSQL RLS テナント分離を備えた pgx/v5 リポジトリ
├── migrations/           # SQL マイグレーション（001–101）および最小権限ランタイムロールスクリプト
├── skills/               # 同梱 AI エディターエージェントスキル（SKILL.md）
├── evals/                # オフライン決定論的評価ハーネス
├── monitoring/           # Grafana ダッシュボード、SLO アラート、Axiom APL ガイド
└── infra/ & docker/      # AWS Terraform（infra/terraform/）、Compose、コンテナ設定
```

| パス | 用途 |
| --- | --- |
| `cmd/api` & `cmd/server` | 認証、組織、Drixy Rules、請求、SSO/SCIM、連携、レビューオーケストレーションを担うメイン Go API。 |
| `cmd/worker` | PR レビュー実行、DORA 集計、提案解決、outbox リレー、テレメトリビーコンを処理するバックグラウンドコンシューマー。 |
| `cmd/webhooks` | GitHub、GitLab、Bitbucket、Azure DevOps、Forgejo の署名を検証してイベントをキューイングする Webhook 受信ゲートウェイ。 |
| `internal/review` & `internal/agentharness` | マルチステージ PR レビューパイプライン、AST 複雑度スコアリング、セキュリティファイアウォール、敵対的検証ループ。 |
| `internal/llm` | 20+ のホスト型およびローカル推論プロバイダーに対応するリポジトリ内蔵 LLM ゲートウェイと暗号化 BYOK レイヤー。 |

詳細なセットアップ手順は [`CONTRIBUTING.md`](./CONTRIBUTING.md) または[クイックスタートドキュメント](https://docs.scandrix.dev/how-to-use/quickstart)を参照してください。

## Community vs. Teams vs. Enterprise

| 機能 | <div align="center"><img src="assets/drixy/drixy_listening_music.png" alt="Drixy Community" height="140" /><br /><strong>Community</strong></div> | <div align="center"><img src="assets/drixy/drixy_cool_thumbs_up.png" alt="Drixy Teams" height="140" /><br /><strong>Teams</strong></div> | <div align="center"><img src="assets/drixy/drixy_confident_crossed_arms.png" alt="Drixy Enterprise" height="140" /><br /><strong>Enterprise</strong></div> |
| :--- | :---: | :---: | :---: |
| 料金 | 無料 | $10/開発者 月額 または $8/開発者 年額（₹850/開発者 月額 または ₹680/開発者 年額）+ 任意のプリペイドクレジット | カスタム |
| ライセンス | GNU AGPL-3.0 | GNU AGPL-3.0 | GNU AGPL-3.0 |
| ホスティング | セルフホスト **または** ScanDrix Cloud | ScanDrix Cloud（14 日間無料トライアル） | セルフホスト VPC / エアギャップ **または** ScanDrix Cloud |
| Bring Your Own Key (BYOK) | ✅ | ✅ | ✅ |
| PR 利用量 | 自身の API キーで無制限 PR | BYOK または ScanDrix Credits で無制限 PR | 無制限 PR（BYOK、内部 LLM、または ScanDrix マネージド） |
| ワークスペースメンバー | 無制限 | 無制限（アクティブな AI レビュー作成者のみ課金対象） | 無制限 |
| Drixy Rules | 最大 10 個の有効なルール | 無制限 + グローバルルールソース | 無制限 + グローバルルールソース |
| 接続済みプラグイン | 最大 3 個 | 無制限 | 無制限 |
| Drixy Issues & Security Memory | ✅ | ✅ | ✅ |
| Heavy Mode、マージ前ゲート、検証済み修正コミット | ❌ | ✅ | ✅ |
| エンジニアリング指標 / Cockpit & DORA | ❌ | ✅ | ✅ |
| SAML 2.0 SSO & SCIM プロビジョニング | ❌ | ❌ | ✅ |
| きめ細かい RBAC、監査ログ、データウェアハウス同期 | ❌ | ❌ | ✅ |
| デプロイ & サポート | Discord コミュニティサポート | Discord コミュニティ + メールサポート · 優先キュー & 固定エグレス IP | エアギャップ / プライベート VPC + 専任オンボーディング & 99.9% SLA |

[すべてのプランを比較 →](https://www.scandrix.dev/pricing)

## リソース

| リソース | 説明 |
| --- | --- |
| [ウェブサイト](https://www.scandrix.dev) | ScanDrix の機能や料金について詳しく見る。 |
| [ドキュメント](https://docs.scandrix.dev) | セットアップガイド、製品ドキュメント、セルフホスト手順。 |
| [ScanDrix Cloud](https://app.scandrix.dev) | インフラを管理せずに pull request のレビューを開始。 |
| [セルフホストガイド](https://docs.scandrix.dev/how-to-deploy/self-hosted) | Docker Compose、Kubernetes、エアギャップ VPC に ScanDrix をデプロイ。 |
| [Discord コミュニティ](https://discord.gg/scandrix) | 質問、セットアップ支援、ScanDrix チームとの交流。 |
| [料金](https://www.scandrix.dev/pricing) | Community、Teams、Enterprise エディションを比較。 |
| [デモを予約](https://www.scandrix.dev/book) | セットアップ、セルフホスト、エンタープライズ要件について ScanDrix チームに相談。 |

## ライセンス

ScanDrix は **[GNU Affero General Public License v3.0 (AGPL-3.0)](./LICENSE)** の下で単一ライセンスとして公開されているオープンソースソフトウェアです。

## コントリビューション

<div align="center">
  <img src="assets/drixy/drixy_floating_waving.png" alt="Drixy contributing" width="180" />
</div>

**AGPL-3.0** の下で、大小さまざまなコントリビューションを歓迎します！

誤字修正、ドキュメント改善、バグ報告、機能提案、あるべき機能の pull request 作成など、何でもお寄せください。ローカル環境の構築手順は [`CONTRIBUTING.md`](./CONTRIBUTING.md) をご覧ください。

---

<div align="center">
  <a href="https://www.scandrix.dev/security">セキュリティ</a> ·
  <a href="https://www.scandrix.dev/terms">利用規約</a> ·
  <a href="https://www.scandrix.dev/privacy">プライバシー</a> ·
  <a href="https://www.scandrix.dev/subprocessors">サブプロセッサ</a>
</div>
