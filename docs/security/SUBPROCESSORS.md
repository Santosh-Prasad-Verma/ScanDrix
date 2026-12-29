---
title: "Subprocessors Registry"
description: "Authorized cloud infrastructure, database, sandbox, AI inference, observability, billing, and email subprocessors for ScanDrix Cloud."
---

# Subprocessors Registry — ScanDrix

_Effective Date: December 29, 2026_

This registry lists third-party infrastructure, sandbox, AI inference, observability, email, billing, and customer-authorized integration providers used to operate **ScanDrix Cloud**.

> **Self-Hosted & Air-Gapped Deployments:** Self-hosted Enterprise deployments run on customer-controlled infrastructure (your PostgreSQL + `pgvector`, Redis, RabbitMQ, MinIO/S3, Podman/Docker sandbox, and BYOK or local Ollama/vLLM endpoints). Setting `AIR_GAPPED=true` and `SCANDRIX_TELEMETRY_DISABLED=true` disables outbound public LLM and heartbeat egress.

## 1. Cloud Infrastructure, Storage & Queues
| Subprocessor | Role | Location | Scope |
| :--- | :--- | :--- | :--- |
| **Hostless Cloud** | Primary container compute for `scandrix-api` (including webhook ingress) and `scandrix-worker` | Europe (Helsinki, FI — `hel1`) | Cloud SaaS |
| **Cloudflare Inc.** | Hosting for `www.scandrix.dev` and `app.scandrix.dev` (Cloudflare Workers), DNS, WAF, Turnstile bot protection, plus optional R2/Queues failover | Global Edge | Cloud SaaS |
| **Neon** | Primary managed PostgreSQL (`pgvector`) and Neon Object Storage (avatars/media) | Asia-Pacific (Singapore — `aws-ap-southeast-1`) | Cloud SaaS |
| **Upstash** | Managed serverless Redis (rate limiting, distributed locks, budget/cache state) and optional QStash job dispatch | Global / project-selectable | Cloud SaaS |
| **CloudAMQP (RabbitMQ)** | Managed AMQP message broker for asynchronous review and webhook queues | Provider-selectable | Cloud SaaS |
| **Doppler** | Secrets management and environment variable injection for staging/production services (no customer source code) | United States | Cloud SaaS |
| **Amazon Web Services (AWS)** | Optional customer-configured S3 artifact storage, AWS KMS CMEK, and AWS Bedrock routing (no active primary API/worker compute) | US / EU / APAC (Configurable) | Optional / Customer-Configured |
| **Backblaze Inc. (B2)** | S3-compatible zstd review artifact storage rail when configured | US / EU | Cloud SaaS (Optional Rail) |

## 2. Execution Sandboxes
| Subprocessor | Role | Notes |
| :--- | :--- | :--- |
| **E2B / Vercel Sandbox / InstaBox / Sandscale** | Ephemeral isolated code execution & rule verification sandboxes on Cloud when enabled | `internal/sandbox/factory.go` cascades in `auto` mode (`E2B` → `E2B Fallback` → `Vercel Sandbox` → `InstaBox` → `Sandscale`). In production/staging, fallback tiers require explicit `SANDBOX_PROD_FALLBACK_PROVIDERS` allowlisting; currently disabled when `SANDBOX_PROVIDER=null`. |

## 3. AI Model & Inference Providers
ScanDrix Cloud operates inference under enterprise non-training API terms where offered by providers. Customers requiring dedicated contractual Zero Data Retention or regional isolation can supply **BYOK** credentials pinned via `StrictGDPR` or `PrivateVPCOnly`.

| Subprocessor | Role | Deployment Mode |
| :--- | :--- | :--- |
| **Anthropic PBC** | Claude model family code review reasoning & verification | Managed AI / BYOK |
| **OpenAI LLC** | GPT/o-series analysis & `pgvector` embeddings | Managed AI / BYOK |
| **Google Cloud (Gemini / Vertex AI)** | Gemini inference, EU `europe-*` Vertex residency pinning, GCP KMS CMEK | Managed AI / BYOK / CMEK |
| **Customer-Configured BYOK Providers** | AWS Bedrock, Azure OpenAI, DeepSeek, xAI Grok, Mistral, Groq, Cohere, OpenRouter, Novita, Moonshot, Z.ai, Ollama / vLLM / LM Studio | Customer-Selected Only |

## 4. Observability, Email, Billing & Product Telemetry
| Subprocessor | Role | Scope |
| :--- | :--- | :--- |
| **Functional Software (Sentry)** | Sanitized runtime exception tracking (secrets/diffs stripped) | Cloud SaaS |
| **Axiom / Grafana Cloud (OTLP) / BetterStack** | Sanitized structured logs, metrics/traces, uptime alerting | Cloud SaaS |
| **PostHog Inc.** | Optional web product usage analytics | Cloud SaaS (Optional) |
| **Resend / Brevo / SMTP** | Transactional emails (verification, OTP, invitations, alerts) | Cloud SaaS |
| **Razorpay Software Pvt Ltd** | Subscription billing, invoices, and credit ledger checkout | Cloud SaaS Billing |
| **Zoho Corporation / n8n** | Customer support ticketing & CRM (Zoho CRM / Zoho Desk) and optional webhook automation (`n8n`) | Support / Optional Webhook |
| **BigDataCloud** | Optional signup IP geolocation, ASN & Tor/anonymizer anti-abuse check on `/auth/register` when configured | Cloud SaaS Anti-Abuse (Optional) |

## 5. Customer-Authorized SCM & Project Management Platforms
Data flows strictly to the repositories and channels explicitly authorized by the Customer via OAuth/App installations:
- **Source Control:** GitHub, GitLab, Bitbucket, Azure DevOps, Forgejo
- **Project Management & Chat:** Jira, Linear, Slack, Microsoft Teams (only when connected by the workspace)

## Subprocessor Notifications
Enterprise customers under a signed DPA receive advance notice prior to authorizing new Cloud subprocessors handling Customer Data. Subscribe or request notices at `privacy@scandrix.dev`.
