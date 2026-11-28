# ScanDrix Configuration & Secrets Inventory

## 1. Secrets (Must NEVER be logged or leaked)
- `POSTGRES_PASSWORD`: Database superuser & application password
- `REDIS_PASSWORD`: Redis protected mode access token
- `RABBITMQ_PASSWORD`: AMQP broker credential
- `JWT_SECRET`: HS256 / RS256 token signing key
- `INTEGRATION_ENCRYPTION_KEY`: AES-256-GCM key for encrypting stored OAuth tokens
- `GITHUB_WEBHOOK_SECRET`: Secret for validating GitHub HMAC signatures
- `GITLAB_WEBHOOK_SECRET`: Secret for validating GitLab tokens
- `BITBUCKET_WEBHOOK_SECRET`: Secret for validating Bitbucket payloads
- `AZURE_DEVOPS_WEBHOOK_SECRET`: Secret for Azure DevOps payloads
- `FORGEJO_WEBHOOK_SECRET`: Secret for Forgejo payloads
- `RAZORPAY_KEY_SECRET`: Razorpay API private key
- `RAZORPAY_WEBHOOK_SECRET`: Razorpay webhook validation secret
- `SLACK_SIGNING_SECRET`: Slack action signature validator
- `LLM API Keys`: `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`, `DEEPSEEK_API_KEY`

## 2. Public Config & Flags
- `PORT`: HTTP listen port (default: 8080)
- `APP_BASE_URL`: Public web application root (default: http://localhost:3000)
- `RELEASE_VERSION`: Active deployment build version
- `TEST_ENV`: Hard safety guard flag for test suites
- `S3_BUCKET`: Storage bucket name (`scandrix-artifacts`)
