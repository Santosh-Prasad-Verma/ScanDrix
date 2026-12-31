# ─────────────────────────────────────────────────────────────
# AWS Secrets Manager
# ─────────────────────────────────────────────────────────────
resource "aws_secretsmanager_secret" "app_secrets" {
  name                    = "${var.project_name}/${var.environment}/app-secrets"
  description             = "Production environment secrets and connection strings for ScanDrix"
  recovery_window_in_days = 7

  tags = {
    Name = "${var.project_name}-${var.environment}-secrets"
  }
}

resource "aws_secretsmanager_secret_version" "app_secrets_initial" {
  secret_id = aws_secretsmanager_secret.app_secrets.id

  # Initial skeleton - sensitive values will be managed safely via AWS console or Doppler/CLI
  #
  # jwt_secret is the only value with no placeholder: it signs access tokens, so
  # a literal here would mean a fresh environment boots with a publicly known
  # signing key and every token is forgeable. It is a required sensitive
  # variable instead, validated for length and for the old placeholder
  # (AUDIT_REMEDIATION.md F-62).
  #
  # The remaining placeholders are intentionally left for an operator because
  # they fail loudly at connect time, unlike a signing key which fails silently
  # and only at exploit time.
  secret_string = jsonencode({
    DATABASE_URL                          = "postgresql://scandrix_runtime:REPLACE_IN_AWS_SECRETS@db.scandrix.internal:5432/scandrix?sslmode=require"
    DIRECT_URL                            = "postgresql://scandrix_migrator:REPLACE_IN_AWS_SECRETS@db.scandrix.internal:5432/scandrix?sslmode=require"
    RABBITMQ_URL                          = "amqps://REPLACE_IN_AWS_SECRETS@puffin.rmq2.cloudamqp.com/vhost"
    REDIS_URL                             = "redis://:REPLACE_IN_AWS_SECRETS@cache.scandrix.internal:6379/0"
    TUNNEL_TOKEN                          = local.cloudflare_enabled ? cloudflare_zero_trust_tunnel_cloudflared.main[0].tunnel_token : "REPLACE_IN_AWS_SECRETS"
    JWT_SECRET                            = var.jwt_secret
    SENTRY_DSN                            = ""
    EMAIL_FROM                            = "no-reply@scandrix.dev"
    API_NOTIFICATION_EMAIL_PROVIDER       = "resend"
    RESEND_API_KEY                        = ""
    RESEND_TEST_EMAIL                     = ""
    BREVO_API_KEY                         = ""
    BREVO_SMTP_HOST                       = "smtp-relay.brevo.com"
    BREVO_SMTP_PORT                       = "587"
    BREVO_SMTP_USERNAME                   = ""
    BREVO_SMTP_PASSWORD                   = ""
    BREVO_SMTP_FROM                       = "no-reply@scandrix.dev"
    MAILERSEND_API_KEY                    = ""
    SENDER_API_KEY                        = ""
    SENDPULSE_CLIENT_ID                   = ""
    SENDPULSE_CLIENT_SECRET               = ""
    EMAILLABS_APP_KEY                     = ""
    EMAILLABS_SECRET_KEY                  = ""
    EMAILLABS_SMTP_ACCOUNT                = ""
    MAILTRAP_API_TOKEN                    = ""
    MAILGUN_API_KEY                       = ""
    MAILGUN_DOMAIN                        = ""
    RAZORPAY_KEY_ID                       = ""
    RAZORPAY_KEY_SECRET                   = ""
    RAZORPAY_WEBHOOK_SECRET               = ""
    ZOHO_CRM_CLIENT_ID                    = ""
    ZOHO_CRM_CLIENT_SECRET                = ""
    ZOHO_CRM_REFRESH_TOKEN                = ""
    POSTHOG_API_KEY                       = ""
    TURNSTILE_SECRET_KEY                  = ""
    ZOHO_DESK_ORG_ID                      = ""
    ZOHO_DESK_DEPARTMENT_ID               = ""
    ZOHO_DESK_CLIENT_ID                   = ""
    ZOHO_DESK_CLIENT_SECRET               = ""
    ZOHO_DESK_REFRESH_TOKEN               = ""
    BIGDATACLOUD_API_KEY                  = ""
    AXIOM_INGEST_TOKEN                    = ""
    AXIOM_API_TOKEN                       = ""
    AXIOM_ORG_ID                          = ""
    AXIOM_ENDPOINT                        = "https://api.axiom.co"
    AXIOM_LOGS_DATASET                    = ""
    AXIOM_TRACES_DATASET                  = ""
    OTEL_EXPORTER_OTLP_ENDPOINT           = ""
    OTEL_EXPORTER_OTLP_HEADERS            = ""
    GRAFANA_OTLP_ENDPOINT                 = ""
    GRAFANA_STACK_ID                      = ""
    GRAFANA_API_TOKEN                     = ""
    METRICS_SCRAPE_TOKEN                  = ""
    GDPR_PSEUDONYM_SECRET                 = ""
    PROVENANCE_SIGNING_KEY                = ""
    KMS_MASTER_KEY                        = ""
    SCANDRIX_ENCRYPTION_KEY               = ""
    INTEGRATION_ENCRYPTION_KEY            = ""
    INTERNAL_PROXY_HMAC_SECRET            = ""
    JWT_PRIVATE_KEY                       = ""
    JWT_PUBLIC_KEYS                       = ""
    ANTHROPIC_API_KEY                     = ""
    OPENAI_API_KEY                        = ""
    GEMINI_API_KEY                        = ""
    OPENROUTER_API_KEY                    = ""
    GROQ_API_KEY                          = ""
    COHERE_API_KEY                        = ""
    MISTRAL_API_KEY                       = ""
    GITHUB_APP_ID                         = ""
    GITHUB_APP_PRIVATE_KEY                = ""
    GITHUB_OAUTH_CLIENT_ID                = ""
    GITHUB_OAUTH_CLIENT_SECRET            = ""
    GOOGLE_OAUTH_CLIENT_ID                = ""
    GOOGLE_OAUTH_CLIENT_SECRET            = ""
    GITLAB_OAUTH_CLIENT_ID                = ""
    GITLAB_OAUTH_CLIENT_SECRET            = ""
    SCIM_BEARER_TOKEN                     = ""
    STRIPE_SECRET_KEY                     = ""
    STRIPE_WEBHOOK_SECRET                 = ""
    STRIPE_PRICE_ID_TEAM_USD              = ""
    STRIPE_PRICE_ID_ENTERPRISE_ANNUAL_USD = ""
    S3_BUCKET                             = ""
    S3_REGION                             = ""
    S3_ENDPOINT                           = ""
    S3_ACCESS_KEY_ID                      = ""
    S3_SECRET_ACCESS_KEY                  = ""
    S3_FORCE_PATH_STYLE                   = ""
    NEON_REALTIME_URL                     = ""
    NEON_REALTIME_SECRET                  = ""
    CLOUDFLARE_WORKFLOW_CALLBACK_SECRET   = ""
    QSTASH_TOKEN                          = ""
    QSTASH_CURRENT_SIGNING_KEY            = ""
    QSTASH_NEXT_SIGNING_KEY               = ""
    WORKER_QSTASH_DISPATCH_URL            = ""
    GITHUB_WEBHOOK_SECRET                 = ""
    GITLAB_WEBHOOK_SECRET                 = ""
    BITBUCKET_WEBHOOK_SECRET              = ""
    AZURE_DEVOPS_WEBHOOK_SECRET           = ""
    FORGEJO_WEBHOOK_SECRET                = ""
    JIRA_WEBHOOK_SECRET                   = ""
    LINEAR_WEBHOOK_SECRET                 = ""
    SLACK_SIGNING_SECRET                  = ""
    TEAMS_WEBHOOK_SECRET                  = ""
    DISCORD_PUBLIC_KEY                    = ""
    E2B_API_KEY                           = ""
    E2B_FALLBACK_API_KEY                  = ""
    CLONE_ENCLAVE_URL                     = ""
    CLONE_ENCLAVE_SHARED_SECRET           = ""
  })

  lifecycle {
    ignore_changes = [
      secret_string
    ]
  }
}
