# ─────────────────────────────────────────────────────────────
# P0-05: Isolated, Secretless Git Clone Enclave (ECS Fargate)
# ─────────────────────────────────────────────────────────────
# Security invariants enforced at the infrastructure layer:
# 1. Empty runtime IAM task role (zero AWS Secrets Manager, KMS, S3, or DB permissions).
# 2. Dedicated security group isolated from Neon/RDS (5432/6543), Redis (6379),
#    RabbitMQ (5671/5672), and worker/API containers (8080/8081/8082).
# 3. Inbound TCP 8091 ONLY from aws_security_group.ecs + constant-time shared secret.
# 4. Egress restricted to VPC allowlist proxy (Squid :3128) or HTTPS/DNS only.
# 5. Receives NO app secrets, DB/Redis credentials, E2B keys, or GitHub App private key.

locals {
  clone_proxy_managed = var.enable_clone_enclave && var.enable_clone_enclave_proxy && trimspace(var.clone_enclave_proxy_url) == ""
  effective_clone_proxy_url = trimspace(var.clone_enclave_proxy_url) != "" ? trimspace(var.clone_enclave_proxy_url) : (
    local.clone_proxy_managed ? "http://clone-proxy.${var.project_name}-${var.environment}.local:3128" : ""
  )
}

resource "aws_ecr_repository" "clone_enclave" {
  name                 = "${var.project_name}-clone-enclave"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "clone_enclave" {
  repository = aws_ecr_repository.clone_enclave.name

  policy = jsonencode({
    rules = [
      {
        rulePriority = 1
        description  = "Keep last 10 clone-enclave images to conserve storage costs"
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

resource "aws_cloudwatch_log_group" "clone_enclave" {
  name              = "/ecs/${var.project_name}-${var.environment}-clone-enclave"
  retention_in_days = var.log_retention_days

  tags = {
    Name = "${var.project_name}-${var.environment}-clone-enclave-logs"
  }

  lifecycle {
    prevent_destroy = true
  }
}

# Intentionally EMPTY IAM role: the clone enclave parses untrusted git packfiles
# while holding a short-lived single-repo read token and must possess zero AWS API
# or Secrets Manager privileges at runtime.
resource "aws_iam_role" "clone_enclave_task_role" {
  name = "${var.project_name}-${var.environment}-clone-enclave-task-role"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Action = "sts:AssumeRole"
        Effect = "Allow"
        Principal = {
          Service = "ecs-tasks.amazonaws.com"
        }
      }
    ]
  })

  tags = {
    Name = "${var.project_name}-${var.environment}-clone-enclave-task-role"
  }
}

resource "aws_security_group" "clone_enclave" {
  count       = var.enable_clone_enclave ? 1 : 0
  name        = "${var.project_name}-${var.environment}-clone-enclave-sg"
  description = "Isolated SG for Git clone enclave: worker 8091 ingress only; no DB/Redis/MQ/worker egress"
  vpc_id      = aws_vpc.main.id

  ingress {
    description     = "Enclave clone API from ECS workers only"
    from_port       = 8091
    to_port         = 8091
    protocol        = "tcp"
    security_groups = [aws_security_group.ecs.id]
  }

  egress {
    description = "Outbound DNS TCP to VPC resolver"
    from_port   = 53
    to_port     = 53
    protocol    = "tcp"
    cidr_blocks = [var.vpc_cidr]
  }

  egress {
    description = "Outbound DNS UDP to VPC resolver"
    from_port   = 53
    to_port     = 53
    protocol    = "udp"
    cidr_blocks = [var.vpc_cidr]
  }

  dynamic "egress" {
    for_each = trimspace(local.effective_clone_proxy_url) != "" ? [1] : []
    content {
      description = "Outbound HTTP CONNECT strictly to internal VPC SCM allowlist proxy"
      from_port   = 3128
      to_port     = 3128
      protocol    = "tcp"
      cidr_blocks = [var.vpc_cidr]
    }
  }

  dynamic "egress" {
    for_each = trimspace(local.effective_clone_proxy_url) != "" && !var.enable_nat_gateway ? [1] : []
    content {
      description = "Outbound HTTPS to VPC interface endpoints only (no public 0.0.0.0/0)"
      from_port   = 443
      to_port     = 443
      protocol    = "tcp"
      cidr_blocks = [var.vpc_cidr]
    }
  }

  dynamic "egress" {
    for_each = trimspace(local.effective_clone_proxy_url) == "" ? [1] : []
    content {
      description = "Outbound HTTPS 443 (used only when dedicated VPC SCM allowlist proxy URL is unset)"
      from_port   = 443
      to_port     = 443
      protocol    = "tcp"
      cidr_blocks = ["0.0.0.0/0"]
    }
  }

  tags = {
    Name = "${var.project_name}-${var.environment}-clone-enclave-sg"
  }
}

resource "aws_service_discovery_private_dns_namespace" "enclave" {
  count       = var.enable_clone_enclave ? 1 : 0
  name        = "${var.project_name}-${var.environment}.local"
  description = "Private CloudMap namespace for ScanDrix internal worker -> clone enclave discovery"
  vpc         = aws_vpc.main.id
}

resource "aws_service_discovery_service" "clone_enclave" {
  count = var.enable_clone_enclave ? 1 : 0
  name  = "clone-enclave"

  dns_config {
    namespace_id = aws_service_discovery_private_dns_namespace.enclave[0].id

    dns_records {
      ttl  = 10
      type = "A"
    }

    routing_policy = "MULTIVALUE"
  }
}

resource "aws_ecs_task_definition" "clone_enclave" {
  count                    = var.enable_clone_enclave ? 1 : 0
  family                   = "${var.project_name}-${var.environment}-clone-enclave"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.clone_enclave_cpu
  memory                   = var.clone_enclave_memory
  execution_role_arn       = aws_iam_role.ecs_execution_role.arn
  task_role_arn            = aws_iam_role.clone_enclave_task_role.arn

  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }

  lifecycle {
    precondition {
      condition     = trimspace(var.clone_enclave_image_tag) != "disabled"
      error_message = "clone_enclave_image_tag must be set to an explicit immutable release/SHA tag when enable_clone_enclave is true."
    }
  }

  container_definitions = jsonencode([
    {
      name        = "clone-enclave"
      image       = "${aws_ecr_repository.clone_enclave.repository_url}:${var.clone_enclave_image_tag}"
      essential   = true
      stopTimeout = 30

      healthCheck = {
        command     = ["CMD", "/usr/local/bin/clone-enclave", "-healthcheck"]
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 15
      }

      portMappings = [
        {
          containerPort = 8091
          hostPort      = 8091
          protocol      = "tcp"
        }
      ]

      environment = [
        { name = "CLONE_ENCLAVE_ADDR", value = ":8091" },
        { name = "CLONE_ENCLAVE_PROXY_URL", value = local.effective_clone_proxy_url },
        { name = "AWS_EC2_METADATA_DISABLED", value = "true" }
      ]

      # Only the worker-to-enclave shared Bearer token; never DATABASE_URL, REDIS_URL,
      # KMS_MASTER_KEY, GITHUB_APP_PRIVATE_KEY, E2B_API_KEY, or LLM keys.
      secrets = [
        {
          name      = "CLONE_ENCLAVE_SHARED_SECRET"
          valueFrom = "${aws_secretsmanager_secret.app_secrets.arn}:CLONE_ENCLAVE_SHARED_SECRET::"
        }
      ]

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.clone_enclave.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "clone-enclave"
        }
      }
    }
  ])
}

resource "aws_ecs_service" "clone_enclave" {
  count           = var.enable_clone_enclave ? 1 : 0
  name            = "${var.project_name}-${var.environment}-clone-enclave"
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.clone_enclave[0].arn
  desired_count   = var.clone_enclave_desired_count

  capacity_provider_strategy {
    capacity_provider = "FARGATE"
    weight            = 1
    base              = 1
  }

  service_registries {
    registry_arn = aws_service_discovery_service.clone_enclave[0].arn
  }

  network_configuration {
    subnets          = var.enable_nat_gateway ? aws_subnet.private[*].id : aws_subnet.public[*].id
    security_groups  = [aws_security_group.clone_enclave[0].id]
    assign_public_ip = !var.enable_nat_gateway
  }

  deployment_controller {
    type = "ECS"
  }
}

# ─────────────────────────────────────────────────────────────
# P0-05: Dedicated Squid SCM Egress Allowlist Proxy (ECS Fargate)
# ─────────────────────────────────────────────────────────────
# Enforces HTTP CONNECT TLS inspection-free SNI/host gating strictly to
# github.com, gitlab.com, and bitbucket.org on TCP 443 while isolating
# clone-enclave from arbitrary outbound destinations or private VPC targets.

resource "aws_ecr_repository" "clone_egress_proxy" {
  name                 = "${var.project_name}-clone-egress-proxy"
  image_tag_mutability = "IMMUTABLE"

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "clone_egress_proxy" {
  repository = aws_ecr_repository.clone_egress_proxy.name

  policy = jsonencode({
    rules = [
      {
        rulePriority = 1
        description  = "Keep last 10 clone-egress-proxy images"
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

resource "aws_cloudwatch_log_group" "clone_egress_proxy" {
  name              = "/ecs/${var.project_name}-${var.environment}-clone-egress-proxy"
  retention_in_days = var.log_retention_days

  tags = {
    Name = "${var.project_name}-${var.environment}-clone-egress-proxy-logs"
  }

  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_security_group" "clone_egress_proxy" {
  count       = local.clone_proxy_managed ? 1 : 0
  name        = "${var.project_name}-${var.environment}-clone-egress-proxy-sg"
  description = "Isolated SG for Squid SCM proxy: clone-enclave 3128 ingress only; outbound 443 + DNS only"
  vpc_id      = aws_vpc.main.id

  ingress {
    description     = "HTTP CONNECT from clone-enclave tasks only"
    from_port       = 3128
    to_port         = 3128
    protocol        = "tcp"
    security_groups = [aws_security_group.clone_enclave[0].id]
  }

  egress {
    description = "Outbound DNS TCP to VPC resolver"
    from_port   = 53
    to_port     = 53
    protocol    = "tcp"
    cidr_blocks = [var.vpc_cidr]
  }

  egress {
    description = "Outbound DNS UDP to VPC resolver"
    from_port   = 53
    to_port     = 53
    protocol    = "udp"
    cidr_blocks = [var.vpc_cidr]
  }

  egress {
    description = "Outbound HTTPS 443 for allowlisted github.com/gitlab.com/bitbucket.org CONNECT tunnels and VPC endpoints"
    from_port   = 443
    to_port     = 443
    protocol    = "tcp"
    cidr_blocks = ["0.0.0.0/0"]
  }

  tags = {
    Name = "${var.project_name}-${var.environment}-clone-egress-proxy-sg"
  }
}

resource "aws_service_discovery_service" "clone_egress_proxy" {
  count = local.clone_proxy_managed ? 1 : 0
  name  = "clone-proxy"

  dns_config {
    namespace_id = aws_service_discovery_private_dns_namespace.enclave[0].id

    dns_records {
      ttl  = 10
      type = "A"
    }

    routing_policy = "MULTIVALUE"
  }
}

resource "aws_ecs_task_definition" "clone_egress_proxy" {
  count                    = local.clone_proxy_managed ? 1 : 0
  family                   = "${var.project_name}-${var.environment}-clone-egress-proxy"
  network_mode             = "awsvpc"
  requires_compatibilities = ["FARGATE"]
  cpu                      = var.clone_enclave_proxy_cpu
  memory                   = var.clone_enclave_proxy_memory
  execution_role_arn       = aws_iam_role.ecs_execution_role.arn
  task_role_arn            = aws_iam_role.clone_enclave_task_role.arn

  runtime_platform {
    operating_system_family = "LINUX"
    cpu_architecture        = "ARM64"
  }

  lifecycle {
    precondition {
      condition     = trimspace(var.clone_enclave_proxy_image_tag) != "disabled"
      error_message = "clone_enclave_proxy_image_tag must be set to an explicit immutable release/SHA tag when managed Squid proxy is enabled."
    }
  }

  container_definitions = jsonencode([
    {
      name        = "clone-egress-proxy"
      image       = "${aws_ecr_repository.clone_egress_proxy.repository_url}:${var.clone_enclave_proxy_image_tag}"
      essential   = true
      stopTimeout = 15

      healthCheck = {
        command     = ["CMD", "squid", "-k", "check", "-f", "/etc/squid/squid.conf"]
        interval    = 30
        timeout     = 5
        retries     = 3
        startPeriod = 10
      }

      portMappings = [
        {
          containerPort = 3128
          hostPort      = 3128
          protocol      = "tcp"
        }
      ]

      environment = [
        { name = "AWS_EC2_METADATA_DISABLED", value = "true" }
      ]

      logConfiguration = {
        logDriver = "awslogs"
        options = {
          "awslogs-group"         = aws_cloudwatch_log_group.clone_egress_proxy.name
          "awslogs-region"        = var.aws_region
          "awslogs-stream-prefix" = "clone-egress-proxy"
        }
      }
    }
  ])
}

resource "aws_ecs_service" "clone_egress_proxy" {
  count           = local.clone_proxy_managed ? 1 : 0
  name            = "${var.project_name}-${var.environment}-clone-egress-proxy"
  cluster         = aws_ecs_cluster.main.id
  task_definition = aws_ecs_task_definition.clone_egress_proxy[0].arn
  desired_count   = var.clone_enclave_desired_count

  capacity_provider_strategy {
    capacity_provider = "FARGATE"
    weight            = 1
    base              = 1
  }

  service_registries {
    registry_arn = aws_service_discovery_service.clone_egress_proxy[0].arn
  }

  network_configuration {
    subnets          = var.enable_nat_gateway ? aws_subnet.private[*].id : aws_subnet.public[*].id
    security_groups  = [aws_security_group.clone_egress_proxy[0].id]
    assign_public_ip = !var.enable_nat_gateway
  }

  deployment_controller {
    type = "ECS"
  }
}
