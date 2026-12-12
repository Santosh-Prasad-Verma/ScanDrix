# ScanDrix Outbound & Inbound Integrations Inventory

## 1. SCM Git Providers
- **GitHub:** App authentication (JWT minting + installation access tokens), Octokit REST, GraphQL API, Webhook receiver (`X-Hub-Signature-256`)
- **GitLab:** OAuth2, Group access tokens, Project hooks (`X-Gitlab-Token`)
- **Bitbucket:** App passwords, Workspace webhooks (`X-Hub-Signature`)
- **Azure DevOps:** Personal Access Tokens (PAT), Service Hooks (Basic / Bearer Auth)
- **Forgejo / Gitea:** HMAC SHA256 signed webhooks, REST API v1

## 2. LLM Providers (Gateway Engine with BYOK)
- **OpenAI:** GPT-4o, GPT-4o-mini, o1, o3-mini
- **Anthropic:** Claude 3.5 Sonnet, Claude 3.5 Haiku, Claude 3 Opus
- **Google Gemini:** Gemini 1.5 Pro, Gemini 1.5 Flash, Gemini 2.0 Flash
- **DeepSeek:** DeepSeek-R1, DeepSeek-V3
- **Mistral:** Mistral Large, Codestral
- **xAI:** Grok-Beta, Grok-2
- **AWS Bedrock:** Claude 3.5 Sonnet via AWS Bedrock Converse API
- **Google Cloud Vertex AI:** Gemini via Service Account Bearer tokens

## 3. Billing & Payments
- **Razorpay:** Order creation, subscriptions, HMAC webhook verification (`x-razorpay-signature`), FinOps cost caps

## 4. Notifications & Issue Trackers
- **Slack:** Block Kit interactive messages, Action webhooks (`X-Slack-Signature`)
- **Microsoft Teams:** Adaptive Cards, Action webhooks (HMAC verification)
- **Jira:** Auto-issue creation, status webhooks (`X-Atlassian-Webhook-Identifier`)
- **Linear:** Issue sync, status webhooks (`Linear-Signature`)
- **Email:** SMTP / Mailpit with HTML templates and unsubscribe tokens

## 5. Sandboxes & Dynamic Execution
- **E2B Sandboxes:** Cloud isolated execution environment for syntax verification and exploit tests
- **Local Micro-Sandboxes:** Strict read-only containerized linters and syntax validators
