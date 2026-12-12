# ScanDrix Threat Boundaries & Data Flow Diagram

```
[Untrusted Webhook Sender] (GitHub / GitLab / Bitbucket / Azure)
   │ (Untrusted Payload, Headers, Diffs)
   ▼
[Ingress / WAF] ──▶ [HMAC Signature Verification & Timestamp Check]
                      │ (Validated Provider Event)
                      ▼
               [Transactional Outbox DB Write] (PostgreSQL)
                      │
                      ▼
               [RabbitMQ Quorum Queue]
                      │
                      ▼
             [Review Pipeline Worker]
                ├─▶ [Untrusted PR Diff Parser] ──▶ PathGuard & NetGuard Sanitization
                ├─▶ [Untrusted repo config (.scandrix.yml)] ──▶ Strict YAML AST Validator
                ├─▶ [Context Retrieval] ──▶ Vector DB (RLS Tenant Scoped)
                ├─▶ [Prompt Assembly] ──▶ Prompt Injection Barrier / Guardrails
                ├─▶ [LLM Gateway] ──▶ OpenAI / Anthropic / Bedrock
                ├─▶ [Untrusted LLM Output] ──▶ JSON Schema Strict Verifier & Exploit Checker
                └─▶ [Git Provider Adapter] ──▶ Post review comments
```
