# ─────────────────────────────────────────────────────────────
# ECS Cluster
# ─────────────────────────────────────────────────────────────
resource "aws_ecs_cluster" "main" {
  name = "${var.project_name}-${var.environment}-cluster"

  setting {
    name  = "containerInsights"
    value = "enabled"
  }

  tags = {
    Name = "${var.project_name}-${var.environment}-ecs"
  }
}

# ─────────────────────────────────────────────────────────────
# ECR Repositories with Lifecycle Cleanup
# ─────────────────────────────────────────────────────────────
resource "aws_ecr_repository" "api" {
  name                 = "${var.project_name}-api"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_repository" "worker" {
  name                 = "${var.project_name}-worker"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_repository" "webhooks" {
  name                 = "${var.project_name}-webhooks"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "api" {
  repository = aws_ecr_repository.api.name

  policy = jsonencode({
    rules = [
      {
        rulePriority = 1
        description  = "Keep last 10 images to conserve storage costs"
        selection = {
          tagStatus   = "any"
          countType   = "imageCountMoreThan"
          countNumber = 10
        }
        action = {
          type = "expire"
        }
      }
    ]
  })
}

resource "aws_ecr_lifecycle_policy" "worker" {
  repository = aws_ecr_repository.worker.name

  policy = jsonencode({
    rules = [
      {
        rulePriority = 1
        description  = "Keep last 10 images to conserve storage costs"
        selection = {
          tagStatus   = "any"
          countType   = "imageCountMoreThan"
          countNumber = 10
        }
        action = {
          type = "expire"
        }
      }
    ]
  })
}

resource "aws_ecr_lifecycle_policy" "webhooks" {
  repository = aws_ecr_repository.webhooks.name

  policy = jsonencode({
    rules = [
      {
        rulePriority = 1
        description  = "Keep last 10 images to conserve storage costs"
        selection = {
          tagStatus   = "any"
          countType   = "imageCountMoreThan"
          countNumber = 10
        }
        action = {
          type = "expire"
        }
      }
    ]
  })
}

# ─────────────────────────────────────────────────────────────
# Task Definitions (Fargate awsvpc)
# ─────────────────────────────────────────────────────────────
resource "aws_ecs_task_definition" "api" {
  family                   = "${var.project_name}-${var.environment}-api"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.api_cpu
  memory                   = var.api_memory
  execution_role_arn       = aws_iam_role.ecs_execution_role.arn
  task_role_arn            = aws_iam_role.ecs_task_role.arn

  # Graviton ARM64: ~20% cheaper than x86. Go binaries are multi-arch.
  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }

  container_definitions = jsonencode(concat([
    {
      name        = "api"
      image       = "${aws_ecr_repository.api.repository_url}:${var.api_image_tag}"
      essential   = true
      stopTimeout = 120

      # The shared image hardcodes a Dockerfile HEALTHCHECK on 8080, which is
      # correct here but wrong for the worker. ECS ignores the image health
      # check, so each task definition states its own. AUDIT_REMEDIATION.md F-64.
      healthCheck = {
        command     = ["CMD-SHELL", "wget -qO- http://localhost:8080/healthz || exit 1"]
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 30
      }

      portMappings = [
        {
          containerPort = 8080
          hostPort      = 8080
          protocol      = "tcp"
        }
      ]

      environment = [
        { name = "ENVIRONMENT", value = var.environment },
        { name = "PORT", value = "8080" },
        { name = "API_PORT", value = "8080" },
        { name = "API_CLOUD_MODE", value = "true" },
        { name = "SCANDRIX_CLOUD_MODE", value = "true" },
        { name = "REQUIRE_EMAIL_VERIFICATION", value = "true" },
        { name = "BIGDATACLOUD_API_URL", value = "https://api-bdc.net/data" },
        { name = "BIGDATACLOUD_BLOCK_TOR", value = "true" },
        { name = "BIGDATACLOUD_BLOCK_HOSTING", value = "false" },
        { name = "ZOHO_DESK_API_DOMAIN", value = "https://desk.zoho.in" }
      ]

      secrets = [
        { name = "DATABASE_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:DATABASE_URL::" },
        { name = "RABBITMQ_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RABBITMQ_URL::" },
        { name = "REDIS_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:REDIS_URL::" },
        { name = "JWT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JWT_SECRET::" },
        { name = "SENTRY_DSN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENTRY_DSN::" },
        { name = "RESEND_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RESEND_API_KEY::" },
        { name = "ZOHO_CRM_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_CLIENT_ID::" },
        { name = "ZOHO_CRM_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_CLIENT_SECRET::" },
        { name = "ZOHO_CRM_REFRESH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_REFRESH_TOKEN::" },
        { name = "POSTHOG_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:POSTHOG_API_KEY::" },
        { name = "TURNSTILE_SECRET_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:TURNSTILE_SECRET_KEY::" },
        { name = "ZOHO_DESK_ORG_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_DESK_ORG_ID::" },
        { name = "ZOHO_DESK_DEPARTMENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_DESK_DEPARTMENT_ID::" },
        { name = "ZOHO_DESK_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_DESK_CLIENT_ID::" },
        { name = "ZOHO_DESK_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_DESK_CLIENT_SECRET::" },
        { name = "ZOHO_DESK_REFRESH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_DESK_REFRESH_TOKEN::" },
        { name = "BIGDATACLOUD_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:BIGDATACLOUD_API_KEY::" },
        { name = "AXIOM_INGEST_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_INGEST_TOKEN::" },
        { name = "AXIOM_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ENDPOINT::" },
        { name = "AXIOM_ORG_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ORG_ID::" },
        { name = "AXIOM_LOGS_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_LOGS_DATASET::" },
        { name = "AXIOM_TRACES_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_TRACES_DATASET::" },
        { name = "GRAFANA_OTLP_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_OTLP_ENDPOINT::" },
        { name = "GRAFANA_STACK_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_STACK_ID::" },
        { name = "GRAFANA_API_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_API_TOKEN::" },
        { name = "METRICS_SCRAPE_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:METRICS_SCRAPE_TOKEN::" },
        { name = "GDPR_PSEUDONYM_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GDPR_PSEUDONYM_SECRET::" },
        { name = "PROVENANCE_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:PROVENANCE_SIGNING_KEY::" },
        { name = "KMS_MASTER_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:KMS_MASTER_KEY::" },
        { name = "SCANDRIX_ENCRYPTION_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SCANDRIX_ENCRYPTION_KEY::" },
        { name = "INTEGRATION_ENCRYPTION_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:INTEGRATION_ENCRYPTION_KEY::" },
        { name = "INTERNAL_PROXY_HMAC_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:INTERNAL_PROXY_HMAC_SECRET::" },
        { name = "JWT_PRIVATE_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JWT_PRIVATE_KEY::" },
        { name = "JWT_PUBLIC_KEYS", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JWT_PUBLIC_KEYS::" },
        { name = "ANTHROPIC_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ANTHROPIC_API_KEY::" },
        { name = "OPENAI_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:OPENAI_API_KEY::" },
        { name = "GEMINI_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GEMINI_API_KEY::" },
        { name = "OPENROUTER_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:OPENROUTER_API_KEY::" },
        { name = "GITHUB_APP_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_APP_ID::" },
        { name = "GITHUB_APP_PRIVATE_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_APP_PRIVATE_KEY::" },
        { name = "GITHUB_OAUTH_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_OAUTH_CLIENT_ID::" },
        { name = "GITHUB_OAUTH_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_OAUTH_CLIENT_SECRET::" },
        { name = "GOOGLE_OAUTH_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GOOGLE_OAUTH_CLIENT_ID::" },
        { name = "GOOGLE_OAUTH_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GOOGLE_OAUTH_CLIENT_SECRET::" },
        { name = "GITLAB_OAUTH_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITLAB_OAUTH_CLIENT_ID::" },
        { name = "GITLAB_OAUTH_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITLAB_OAUTH_CLIENT_SECRET::" },
        { name = "SCIM_BEARER_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SCIM_BEARER_TOKEN::" },
        { name = "STRIPE_SECRET_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_SECRET_KEY::" },
        { name = "STRIPE_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_WEBHOOK_SECRET::" },
        { name = "STRIPE_PRICE_ID_TEAM_USD", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_PRICE_ID_TEAM_USD::" },
        { name = "STRIPE_PRICE_ID_ENTERPRISE_ANNUAL_USD", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_PRICE_ID_ENTERPRISE_ANNUAL_USD::" },
        { name = "S3_BUCKET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_BUCKET::" },
        { name = "S3_REGION", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_REGION::" },
        { name = "S3_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ENDPOINT::" },
        { name = "S3_ACCESS_KEY_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ACCESS_KEY_ID::" },
        { name = "S3_SECRET_ACCESS_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_SECRET_ACCESS_KEY::" },
        { name = "S3_FORCE_PATH_STYLE", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_FORCE_PATH_STYLE::" },
        { name = "NEON_REALTIME_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_URL::" },
        { name = "NEON_REALTIME_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_SECRET::" },
        { name = "CLOUDFLARE_WORKFLOW_CALLBACK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:CLOUDFLARE_WORKFLOW_CALLBACK_SECRET::" },
        { name = "QSTASH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_TOKEN::" },
        { name = "QSTASH_CURRENT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_CURRENT_SIGNING_KEY::" },
        { name = "QSTASH_NEXT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_NEXT_SIGNING_KEY::" },
        { name = "WORKER_QSTASH_DISPATCH_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:WORKER_QSTASH_DISPATCH_URL::" },
        { name = "GITHUB_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_WEBHOOK_SECRET::" },
        { name = "GITLAB_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITLAB_WEBHOOK_SECRET::" },
        { name = "BITBUCKET_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:BITBUCKET_WEBHOOK_SECRET::" },
        { name = "AZURE_DEVOPS_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AZURE_DEVOPS_WEBHOOK_SECRET::" },
        { name = "FORGEJO_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:FORGEJO_WEBHOOK_SECRET::" },
        { name = "JIRA_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JIRA_WEBHOOK_SECRET::" },
        { name = "LINEAR_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:LINEAR_WEBHOOK_SECRET::" },
        { name = "SLACK_SIGNING_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SLACK_SIGNING_SECRET::" },
        { name = "TEAMS_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:TEAMS_WEBHOOK_SECRET::" },
        { name = "DISCORD_PUBLIC_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:DISCORD_PUBLIC_KEY::" },
        { name = "RAZORPAY_KEY_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RAZORPAY_KEY_ID::" },
        { name = "RAZORPAY_KEY_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RAZORPAY_KEY_SECRET::" },
        { name = "RAZORPAY_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RAZORPAY_WEBHOOK_SECRET::" },
        { name = "MAILERSEND_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILERSEND_API_KEY::" },
        { name = "SENDER_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENDER_API_KEY::" },
        { name = "MAILGUN_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILGUN_API_KEY::" },
        { name = "MAILGUN_DOMAIN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILGUN_DOMAIN::" },
        { name = "BREVO_SMTP_PASSWORD", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:BREVO_SMTP_PASSWORD::" },
        { name = "S3_BUCKET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_BUCKET::" },
        { name = "S3_REGION", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_REGION::" },
        { name = "S3_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ENDPOINT::" },
        { name = "S3_ACCESS_KEY_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ACCESS_KEY_ID::" },
        { name = "S3_SECRET_ACCESS_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_SECRET_ACCESS_KEY::" },
        { name = "S3_FORCE_PATH_STYLE", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_FORCE_PATH_STYLE::" },
        { name = "NEON_REALTIME_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_URL::" },
        { name = "NEON_REALTIME_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_SECRET::" },
        { name = "STRIPE_SECRET_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_SECRET_KEY::" },
        { name = "QSTASH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_TOKEN::" },
        { name = "QSTASH_CURRENT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_CURRENT_SIGNING_KEY::" },
        { name = "QSTASH_NEXT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_NEXT_SIGNING_KEY::" },
        { name = "E2B_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:E2B_API_KEY::" },
        { name = "E2B_FALLBACK_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:E2B_FALLBACK_API_KEY::" }
      ]

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.api.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "api"
        }
      }
    }
    ], local.cloudflare_enabled ? [
    {
      # Cloudflare Tunnel sidecar: outbound-only, no public ALB needed.
      # TUNNEL_TOKEN is automatically provisioned and managed via SecretsManager.
      name      = "cloudflared"
      image     = "cloudflare/cloudflared:2025.2.1"
      essential = false
      command   = ["tunnel", "--no-autoupdate", "run"]

      secrets = [
        { name = "TUNNEL_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:TUNNEL_TOKEN::" }
      ]

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.api.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "cloudflared"
        }
      }
    }
  ] : []))
}

resource "aws_ecs_task_definition" "webhooks" {
  family                   = "${var.project_name}-${var.environment}-webhooks"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.webhooks_cpu
  memory                   = var.webhooks_memory
  execution_role_arn       = aws_iam_role.ecs_execution_role.arn
  task_role_arn            = aws_iam_role.ecs_task_role.arn

  container_definitions = jsonencode([
    {
      name        = "webhooks"
      image       = "${aws_ecr_repository.webhooks.repository_url}:${var.webhooks_image_tag}"
      essential   = true
      stopTimeout = 60

      healthCheck = {
        command     = ["CMD-SHELL", "wget -qO- http://localhost:8081/healthz || exit 1"]
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 30
      }

      portMappings = [
        {
          containerPort = 8081
          hostPort      = 8081
          protocol      = "tcp"
        }
      ]

      environment = [
        { name = "ENVIRONMENT", value = var.environment },
        { name = "PORT", value = "8081" },
        { name = "WEBHOOKS_PORT", value = "8081" }
      ]

      secrets = [
        { name = "DATABASE_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:DATABASE_URL::" },
        { name = "RABBITMQ_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RABBITMQ_URL::" },
        { name = "REDIS_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:REDIS_URL::" },
        { name = "JWT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JWT_SECRET::" },
        { name = "GITHUB_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_WEBHOOK_SECRET::" },
        { name = "GITLAB_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITLAB_WEBHOOK_SECRET::" },
        { name = "BITBUCKET_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:BITBUCKET_WEBHOOK_SECRET::" },
        { name = "AZURE_DEVOPS_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AZURE_DEVOPS_WEBHOOK_SECRET::" },
        { name = "FORGEJO_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:FORGEJO_WEBHOOK_SECRET::" },
        { name = "JIRA_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:JIRA_WEBHOOK_SECRET::" },
        { name = "LINEAR_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:LINEAR_WEBHOOK_SECRET::" },
        { name = "SLACK_SIGNING_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SLACK_SIGNING_SECRET::" },
        { name = "TEAMS_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:TEAMS_WEBHOOK_SECRET::" },
        { name = "STRIPE_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_WEBHOOK_SECRET::" },
        { name = "RAZORPAY_WEBHOOK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RAZORPAY_WEBHOOK_SECRET::" },
        { name = "CLOUDFLARE_WORKFLOW_CALLBACK_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:CLOUDFLARE_WORKFLOW_CALLBACK_SECRET::" },
        { name = "QSTASH_CURRENT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_CURRENT_SIGNING_KEY::" },
        { name = "QSTASH_NEXT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_NEXT_SIGNING_KEY::" },
        { name = "WORKER_QSTASH_DISPATCH_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:WORKER_QSTASH_DISPATCH_URL::" },
        { name = "SENTRY_DSN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENTRY_DSN::" },
        { name = "AXIOM_INGEST_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_INGEST_TOKEN::" },
        { name = "AXIOM_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ENDPOINT::" },
        { name = "AXIOM_ORG_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ORG_ID::" },
        { name = "AXIOM_LOGS_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_LOGS_DATASET::" },
        { name = "AXIOM_TRACES_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_TRACES_DATASET::" },
        { name = "GRAFANA_OTLP_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_OTLP_ENDPOINT::" },
        { name = "GRAFANA_STACK_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_STACK_ID::" },
        { name = "GRAFANA_API_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_API_TOKEN::" },
        { name = "METRICS_SCRAPE_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:METRICS_SCRAPE_TOKEN::" }
      ]

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.webhooks.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "webhooks"
        }
      }
    }
  ])
}

resource "aws_ecs_task_definition" "worker" {
  family                   = "${var.project_name}-${var.environment}-worker"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.worker_cpu
  memory                   = var.worker_memory
  execution_role_arn       = aws_iam_role.ecs_execution_role.arn
  task_role_arn            = aws_iam_role.ecs_task_role.arn

  # Graviton ARM64: worker is interrupt-tolerant (DLQ + delayed retry in
  # cmd/worker runConsumer), so Spot + ARM is safe and ~70% + ~20% cheaper.
  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }

  container_definitions = jsonencode([
    {
      name        = "worker"
      image       = "${aws_ecr_repository.worker.repository_url}:${var.worker_image_tag}"
      essential   = true
      stopTimeout = 120

      # The worker serves its probe on 8082 (WORKER_HEALTH_PORT), not the 8080
      # default baked into the shared Dockerfile. AUDIT_REMEDIATION.md F-64.
      healthCheck = {
        command     = ["CMD-SHELL", "wget -qO- http://localhost:8082/health || exit 1"]
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 30
      }

      portMappings = [
        {
          containerPort = 8082
          hostPort      = 8082
          protocol      = "tcp"
        }
      ]

      environment = concat([
        { name = "ENVIRONMENT", value = var.environment },
        { name = "WORKER_HEALTH_PORT", value = "8082" },
        { name = "HEALTH_PROBE_PORT", value = "8082" },
        { name = "API_CLOUD_MODE", value = "true" },
        { name = "SCANDRIX_CLOUD_MODE", value = "true" }
        ], var.enable_clone_enclave ? [
        { name = "CLONE_ENCLAVE_URL", value = "http://clone-enclave.${var.project_name}-${var.environment}.local:8091" }
      ] : [])

      secrets = concat([
        { name = "DATABASE_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:DATABASE_URL::" },
        { name = "RABBITMQ_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RABBITMQ_URL::" },
        { name = "REDIS_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:REDIS_URL::" },
        { name = "SENTRY_DSN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENTRY_DSN::" },
        { name = "RESEND_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:RESEND_API_KEY::" },
        { name = "ZOHO_CRM_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_CLIENT_ID::" },
        { name = "ZOHO_CRM_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_CLIENT_SECRET::" },
        { name = "ZOHO_CRM_REFRESH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ZOHO_CRM_REFRESH_TOKEN::" },
        { name = "POSTHOG_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:POSTHOG_API_KEY::" },
        { name = "AXIOM_INGEST_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_INGEST_TOKEN::" },
        { name = "AXIOM_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ENDPOINT::" },
        { name = "AXIOM_ORG_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_ORG_ID::" },
        { name = "AXIOM_LOGS_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_LOGS_DATASET::" },
        { name = "AXIOM_TRACES_DATASET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:AXIOM_TRACES_DATASET::" },
        { name = "GRAFANA_OTLP_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_OTLP_ENDPOINT::" },
        { name = "GRAFANA_STACK_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_STACK_ID::" },
        { name = "GRAFANA_API_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GRAFANA_API_TOKEN::" },
        { name = "PROVENANCE_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:PROVENANCE_SIGNING_KEY::" },
        { name = "KMS_MASTER_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:KMS_MASTER_KEY::" },
        { name = "SCANDRIX_ENCRYPTION_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SCANDRIX_ENCRYPTION_KEY::" },
        { name = "INTEGRATION_ENCRYPTION_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:INTEGRATION_ENCRYPTION_KEY::" },
        { name = "ANTHROPIC_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:ANTHROPIC_API_KEY::" },
        { name = "OPENAI_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:OPENAI_API_KEY::" },
        { name = "GEMINI_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GEMINI_API_KEY::" },
        { name = "OPENROUTER_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:OPENROUTER_API_KEY::" },
        { name = "GROQ_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GROQ_API_KEY::" },
        { name = "COHERE_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:COHERE_API_KEY::" },
        { name = "MISTRAL_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MISTRAL_API_KEY::" },
        { name = "GITHUB_APP_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_APP_ID::" },
        { name = "GITHUB_APP_PRIVATE_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:GITHUB_APP_PRIVATE_KEY::" },
        { name = "MAILERSEND_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILERSEND_API_KEY::" },
        { name = "SENDER_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENDER_API_KEY::" },
        { name = "SENDPULSE_CLIENT_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENDPULSE_CLIENT_ID::" },
        { name = "SENDPULSE_CLIENT_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:SENDPULSE_CLIENT_SECRET::" },
        { name = "EMAILLABS_APP_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:EMAILLABS_APP_KEY::" },
        { name = "EMAILLABS_SECRET_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:EMAILLABS_SECRET_KEY::" },
        { name = "EMAILLABS_SMTP_ACCOUNT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:EMAILLABS_SMTP_ACCOUNT::" },
        { name = "MAILTRAP_API_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILTRAP_API_TOKEN::" },
        { name = "MAILGUN_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILGUN_API_KEY::" },
        { name = "MAILGUN_DOMAIN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:MAILGUN_DOMAIN::" },
        { name = "BREVO_SMTP_PASSWORD", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:BREVO_SMTP_PASSWORD::" },
        { name = "S3_BUCKET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_BUCKET::" },
        { name = "S3_REGION", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_REGION::" },
        { name = "S3_ENDPOINT", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ENDPOINT::" },
        { name = "S3_ACCESS_KEY_ID", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_ACCESS_KEY_ID::" },
        { name = "S3_SECRET_ACCESS_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_SECRET_ACCESS_KEY::" },
        { name = "S3_FORCE_PATH_STYLE", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:S3_FORCE_PATH_STYLE::" },
        { name = "NEON_REALTIME_URL", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_URL::" },
        { name = "NEON_REALTIME_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:NEON_REALTIME_SECRET::" },
        { name = "STRIPE_SECRET_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:STRIPE_SECRET_KEY::" },
        { name = "QSTASH_TOKEN", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_TOKEN::" },
        { name = "QSTASH_CURRENT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_CURRENT_SIGNING_KEY::" },
        { name = "QSTASH_NEXT_SIGNING_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:QSTASH_NEXT_SIGNING_KEY::" },
        { name = "E2B_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:E2B_API_KEY::" },
        { name = "E2B_FALLBACK_API_KEY", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:E2B_FALLBACK_API_KEY::" }
        ], var.enable_clone_enclave ? [
        { name = "CLONE_ENCLAVE_SHARED_SECRET", valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:CLONE_ENCLAVE_SHARED_SECRET::" }
      ] : [])

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.worker.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "worker"
        }
      }
    }
  ])
}

# ─────────────────────────────────────────────────────────────
# ECS Services
# ─────────────────────────────────────────────────────────────
resource "aws_ecs_service" "api" {
  name            = "${var.project_name}-${var.environment}-api"
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.api.arn
  desired_count   = var.api_desired_count
  launch_type     = "FARGATE"

  # NAT-less $100 path: public subnets + public IP, outbound direct to
  # Neon/CloudAMQP. NAT path: private subnets, no public IP.
  network_configuration {
    subnets          = var.enable_nat_gateway ? aws_subnet.private[*].id : aws_subnet.public[*].id
    security_groups  = [aws_security_group.ecs.id]
    assign_public_ip = !var.enable_nat_gateway
  }

  dynamic "load_balancer" {
    for_each = var.enable_alb ? [1] : []
    content {
      target_group_arn = aws_lb_target_group.api[0].arn
      container_name   = "api"
      container_port   = 8080
    }
  }

  deployment_controller {
    type = "ECS"
  }

  depends_on = [aws_iam_role.ecs_execution_role]
}

resource "aws_ecs_service" "webhooks" {
  name            = "${var.project_name}-${var.environment}-webhooks"
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.webhooks.arn
  desired_count   = var.enable_webhooks_service ? var.webhooks_desired_count : 0
  launch_type     = "FARGATE"

  network_configuration {
    subnets          = var.enable_nat_gateway ? aws_subnet.private[*].id : aws_subnet.public[*].id
    security_groups  = [aws_security_group.ecs.id]
    assign_public_ip = !var.enable_nat_gateway
  }

  dynamic "load_balancer" {
    for_each = var.enable_alb && var.enable_webhooks_service ? [1] : []
    content {
      target_group_arn = aws_lb_target_group.webhooks[0].arn
      container_name   = "webhooks"
      container_port   = 8081
    }
  }

  deployment_controller {
    type = "ECS"
  }

  depends_on = [aws_iam_role.ecs_execution_role]
}

resource "aws_ecs_service" "worker" {
  name            = "${var.project_name}-${var.environment}-worker"
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.worker.arn
  desired_count   = var.worker_desired_count

  # Keep base worker capacity on on-demand FARGATE so active long-running
  # reviews are not preempted mid-flight; burst tasks can scale onto FARGATE_SPOT.
  capacity_provider_strategy {
    capacity_provider = "FARGATE"
    weight            = 1
    base              = 1
  }

  dynamic "capacity_provider_strategy" {
    for_each = var.worker_spot_weight > 0 ? [1] : []
    content {
      capacity_provider = "FARGATE_SPOT"
      weight            = var.worker_spot_weight
      base              = 0
    }
  }

  network_configuration {
    subnets          = var.enable_nat_gateway ? aws_subnet.private[*].id : aws_subnet.public[*].id
    security_groups  = [aws_security_group.ecs.id]
    assign_public_ip = !var.enable_nat_gateway
  }

  deployment_controller {
    type = "ECS"
  }
}

# ─────────────────────────────────────────────────────────────
# Worker Auto Scaling (1-4 tasks based on CPU utilization)
# ─────────────────────────────────────────────────────────────
resource "aws_appautoscaling_target" "worker" {
  max_capacity       = var.worker_max_capacity
  min_capacity       = var.worker_min_capacity
  resource_id        = "service/${aws_ecs_cluster.main.name}/${aws_ecs_service.worker.name}"
  scalable_dimension = "ecs:service:DesiredCount"
  service_namespace  = "ecs"
}

resource "aws_appautoscaling_policy" "worker_cpu" {
  name               = "${var.project_name}-${var.environment}-worker-cpu-scaling"
  policy_type        = "TargetTrackingScaling"
  resource_id        = aws_appautoscaling_target.worker.resource_id
  scalable_dimension = aws_appautoscaling_target.worker.scalable_dimension
  service_namespace  = aws_appautoscaling_target.worker.service_namespace

  target_tracking_scaling_policy_configuration {
    predefined_metric_specification {
      predefined_metric_type = "ECSServiceAverageCPUUtilization"
    }
    target_value       = 70.0
    scale_in_cooldown  = 300
    scale_out_cooldown = 60
  }
}
