# ─────────────────────────────────────────────────────────────
# Alarm notification target
#
# The three alarms below previously had no alarm_actions, so they transitioned
# to ALARM and notified nobody. AUDIT_REMEDIATION.md F-65.
# ─────────────────────────────────────────────────────────────
resource "aws_sns_topic" "alerts" {
  name = "${var.project_name}-${var.environment}-alerts"

  tags = {
    Name = "${var.project_name}-${var.environment}-alerts"
  }
}

# Optional. An email subscription needs an out-of-band confirmation click, so
# the address is a variable defaulting to empty rather than a hardcoded
# mailbox. Leave it unset to keep the topic created but un-subscribed.
variable "alert_email" {
  type        = string
  description = "Optional address subscribed to CloudWatch alarms. Requires confirming the AWS subscription email."
  default     = ""
}

resource "aws_sns_topic_subscription" "alert_email" {
  count = var.alert_email == "" ? 0 : 1

  topic_arn = aws_sns_topic.alerts.arn
  protocol  = "email"
  endpoint  = var.alert_email
}

check "production_alert_subscriber" {
  assert {
    condition     = var.environment != "production" || length(trimspace(var.alert_email)) > 0
    error_message = "Production environment should configure TF_VAR_alert_email so CloudWatch and AWS Budgets alarms notify an on-call recipient."
  }
}

variable "monthly_aws_budget_usd" {
  type        = number
  description = "Monthly AWS spend cap (USD) triggering warning/forecast alerts on the SNS alerts topic (PROD-003)."
  default     = 100
}

resource "aws_budgets_budget" "monthly_spend" {
  name         = "${var.project_name}-${var.environment}-monthly-budget"
  budget_type  = "COST"
  limit_amount = tostring(var.monthly_aws_budget_usd)
  limit_unit   = "USD"
  time_unit    = "MONTHLY"

  notification {
    comparison_operator       = "GREATER_THAN"
    threshold                 = 80
    threshold_type            = "PERCENTAGE"
    notification_type         = "ACTUAL"
    subscriber_sns_topic_arns = [aws_sns_topic.alerts.arn]
  }

  notification {
    comparison_operator       = "GREATER_THAN"
    threshold                 = 100
    threshold_type            = "PERCENTAGE"
    notification_type         = "FORECASTED"
    subscriber_sns_topic_arns = [aws_sns_topic.alerts.arn]
  }
}

# ─────────────────────────────────────────────────────────────
# CloudWatch Log Groups
#
# Retention was hardcoded to 14 days, which is often shorter than the interval
# between an incident and the investigation of it. It is now a variable, and
# the groups are protected from accidental deletion.
# AUDIT_REMEDIATION.md F-65.
# ─────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_group" "api" {
  name              = "/ecs/${var.project_name}-${var.environment}-api"
  retention_in_days = var.log_retention_days

  tags = {
    Name = "${var.project_name}-${var.environment}-api-logs"
  }

  # Logs are the only record of what a task did before it was replaced.
  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_cloudwatch_log_group" "worker" {
  name              = "/ecs/${var.project_name}-${var.environment}-worker"
  retention_in_days = var.log_retention_days

  tags = {
    Name = "${var.project_name}-${var.environment}-worker-logs"
  }

  # Logs are the only record of what a task did before it was replaced.
  lifecycle {
    prevent_destroy = true
  }
}

resource "aws_cloudwatch_log_group" "webhooks" {
  name              = "/ecs/${var.project_name}-${var.environment}-webhooks"
  retention_in_days = var.log_retention_days

  tags = {
    Name = "${var.project_name}-${var.environment}-webhooks-logs"
  }

  # Logs are the only record of what a task did before it was replaced.
  lifecycle {
    prevent_destroy = true
  }
}

# ─────────────────────────────────────────────────────────────
# Observability Alarms
# ─────────────────────────────────────────────────────────────
resource "aws_cloudwatch_metric_alarm" "api_cpu_high" {
  alarm_name          = "${var.project_name}-${var.environment}-api-cpu-high"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 2
  metric_name         = "CPUUtilization"
  namespace           = "AWS/ECS"
  period              = 60
  statistic           = "Average"
  threshold           = 85
  alarm_description   = "Triggered when API container CPU exceeds 85% for 2 minutes"
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]

  dimensions = {
    ClusterName = aws_ecs_cluster.main.name
    ServiceName = aws_ecs_service.api.name
  }
}

resource "aws_cloudwatch_metric_alarm" "api_memory_high" {
  alarm_name          = "${var.project_name}-${var.environment}-api-memory-high"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 2
  metric_name         = "MemoryUtilization"
  namespace           = "AWS/ECS"
  period              = 60
  statistic           = "Average"
  threshold           = 90
  alarm_description   = "Triggered when API container memory exceeds 90%"
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]

  dimensions = {
    ClusterName = aws_ecs_cluster.main.name
    ServiceName = aws_ecs_service.api.name
  }
}

resource "aws_cloudwatch_metric_alarm" "alb_5xx" {
  count               = var.enable_alb ? 1 : 0
  alarm_name          = "${var.project_name}-${var.environment}-alb-5xx-high"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "HTTPCode_Target_5XX_Count"
  namespace           = "AWS/ApplicationELB"
  period              = 300
  statistic           = "Sum"
  threshold           = 10
  alarm_description   = "Triggered when ALB target 5XX error count exceeds 10 in 5 minutes"
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]

  dimensions = {
    LoadBalancer = aws_lb.main[0].arn_suffix
  }
}

# ─────────────────────────────────────────────────────────────
# Cloudflare Tunnel Sidecar Monitoring
# ─────────────────────────────────────────────────────────────
resource "aws_cloudwatch_log_metric_filter" "cloudflared_errors" {
  count          = local.cloudflare_enabled ? 1 : 0
  name           = "${var.project_name}-${var.environment}-cloudflared-errors"
  log_group_name = aws_cloudwatch_log_group.api.name
  pattern        = "?ERR ?\"ERR \" ?\"error\" ?\"failed to connect\""

  metric_transformation {
    name          = "CloudflaredErrorCount"
    namespace     = "${var.project_name}/CloudflareTunnel"
    value         = "1"
    default_value = 0
  }
}

resource "aws_cloudwatch_metric_alarm" "cloudflared_errors" {
  count               = local.cloudflare_enabled ? 1 : 0
  alarm_name          = "${var.project_name}-${var.environment}-cloudflared-errors-high"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "CloudflaredErrorCount"
  namespace           = "${var.project_name}/CloudflareTunnel"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Triggered when cloudflared tunnel logs 5+ connection/tunnel errors within 5 minutes"
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]
}

# ─────────────────────────────────────────────────────────────
# P0-09: SEV-1 / SEV-2 Sandbox Security Alarms (CloudWatch Log Metric Filters)
# ─────────────────────────────────────────────────────────────
locals {
  sandbox_worker_sev_alerts = {
    preflight_cluster_pause = {
      pattern     = "\"SandboxPreflightClusterPause\""
      metric_name = "SandboxPreflightClusterPause"
      threshold   = 0
      period      = 60
      description = "SEV-1: E2B pre-flight failures tripped global_paused kill switch."
    }
    canary_drift_or_leak = {
      pattern     = "\"SandboxCanaryLeakOrMMDSDrift\""
      metric_name = "SandboxCanaryLeakOrMMDSDrift"
      threshold   = 0
      period      = 60
      description = "SEV-1: Multi-template sandbox canary detected MMDS drift, egress leak, or 403 bypass."
    }
    http_guard_blocked = {
      pattern     = "\"SandboxHTTPGuardOrBypassBlocked\""
      metric_name = "SandboxHTTPGuardOrBypassBlocked"
      threshold   = 0
      period      = 60
      description = "SEV-1: E2B HTTP PolicyGuardTransport blocked a disallowed route, host, or mutation."
    }
    kms_decrypt_anomaly = {
      pattern     = "\"KMSTokenDecryptAnomaly\""
      metric_name = "KMSTokenDecryptAnomaly"
      threshold   = 0
      period      = 60
      description = "SEV-2: KMS decrypt rate exceeded >20/min or failed AAD/CMK verification."
    }
    git_token_revoke_failed = {
      pattern     = "\"GitTokenRevocationFailed\""
      metric_name = "GitTokenRevocationFailed"
      threshold   = 0
      period      = 60
      description = "SEV-2: Failed to revoke single-repo GitHub clone token via DELETE /installation/token."
    }
    e2b_credit_threshold = {
      pattern     = "\"E2BHobbyCreditThreshold\""
      metric_name = "E2BHobbyCreditThreshold"
      threshold   = 0
      period      = 300
      description = "SEV-1/2: E2B credit consumption crossed 50/75/90% alert threshold."
    }
    redis_or_e2b_outage = {
      pattern     = "\"SandboxRedisOrE2BOutage\""
      metric_name = "SandboxRedisOrE2BOutage"
      threshold   = 2
      period      = 300
      description = "SEV-2: Redis concurrency semaphore errors or E2B API 429/5xx failures."
    }
  }
}

resource "aws_cloudwatch_log_metric_filter" "sandbox_worker_alerts" {
  for_each = local.sandbox_worker_sev_alerts

  name           = "${var.project_name}-${var.environment}-${each.key}"
  log_group_name = aws_cloudwatch_log_group.worker.name
  pattern        = each.value.pattern

  metric_transformation {
    name          = each.value.metric_name
    namespace     = "${var.project_name}/SandboxSecurity"
    value         = "1"
    default_value = 0
  }
}

resource "aws_cloudwatch_metric_alarm" "sandbox_worker_alerts" {
  for_each = local.sandbox_worker_sev_alerts

  alarm_name          = "${var.project_name}-${var.environment}-${each.value.metric_name}"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = each.value.metric_name
  namespace           = "${var.project_name}/SandboxSecurity"
  period              = each.value.period
  statistic           = "Sum"
  threshold           = each.value.threshold
  treat_missing_data  = "notBreaching"
  alarm_description   = each.value.description
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]
}

resource "aws_cloudwatch_log_metric_filter" "webhook_hmac_or_flood_spike" {
  name           = "${var.project_name}-${var.environment}-webhook-hmac-or-flood"
  log_group_name = aws_cloudwatch_log_group.webhooks.name
  pattern        = "\"WebhookHMACOrFloodSpike\""

  metric_transformation {
    name          = "WebhookHMACOrFloodSpike"
    namespace     = "${var.project_name}/SandboxSecurity"
    value         = "1"
    default_value = 0
  }
}

resource "aws_cloudwatch_metric_alarm" "webhook_hmac_or_flood_spike" {
  alarm_name          = "${var.project_name}-${var.environment}-WebhookHMACOrFloodSpike"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "WebhookHMACOrFloodSpike"
  namespace           = "${var.project_name}/SandboxSecurity"
  period              = 60
  statistic           = "Sum"
  threshold           = 30
  treat_missing_data  = "notBreaching"
  alarm_description   = "SEV-2: Webhook HMAC failure or per-IP/installation flood exceeded threshold."
  alarm_actions       = [aws_sns_topic.alerts.arn]
  ok_actions          = [aws_sns_topic.alerts.arn]
}

