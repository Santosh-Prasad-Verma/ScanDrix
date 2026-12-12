# ScanDrix Axiom Dashboards & Dataset Schema Guide

This reference documents the exact event fields emitted by ScanDrix (`scandrix-api`, `scandrix-webhooks`, `scandrix-worker`, `scandrix-server`) to Axiom so pre-built OpenTelemetry GenAI/LLM dashboards and custom Axiom log/trace boards match the live payload schema.

## 1. Required Axiom Environment Variables

Configure these in `.env` (local dev) or Doppler / AWS Secrets Manager (staging/prod):

- `AXIOM_INGEST_TOKEN` (ingest token; `AXIOM_API_TOKEN` or `AXIOM_TOKEN` also supported as fallbacks)
- `AXIOM_ENDPOINT` (optional, defaults to `https://api.axiom.co`)
- `AXIOM_ORG_ID` (optional; required only when using a personal/org-scoped API token instead of a dataset-bound ingest token)
- `AXIOM_LOGS_DATASET` (e.g. `scandrix-prd-logs`)
- `AXIOM_TRACES_DATASET` (e.g. `scandrix-prd-traces`)

## 2. GenAI / LLM Traces Dataset (`AXIOM_TRACES_DATASET`)

All Go LLM calls (`internal/llm/review_call.go`, `internal/llm/engine.go`) export OpenTelemetry spans (`v1/traces`) carrying both OTel GenAI v1.29+ and legacy attributes:

- `['attributes.custom']['gen_ai.provider.name']` / `['attributes.custom']['gen_ai.system']` (`openai`, `anthropic`, `google`, `openrouter`, `groq`, etc.)
- `['attributes.custom']['gen_ai.operation.name']` (`chat`)
- `['attributes.custom']['gen_ai.request.model']`, `['attributes.custom']['gen_ai.response.model']`
- `['attributes.custom']['gen_ai.usage.input_tokens']`, `['attributes.custom']['gen_ai.usage.output_tokens']`, `['attributes.custom']['gen_ai.usage.total_tokens']`, `['attributes.custom']['gen_ai.usage.reasoning_tokens']`
- `['attributes.custom']['gen_ai.usage.cost_usd']`
- `['attributes.custom']['gen_ai.response.finish_reasons']`, `['attributes.custom']['gen_ai.agent.name']`, `['attributes.custom']['error.type']`
- `['resource']['service.name']`, `['resource']['service.instance.id']`, `['resource']['deployment.environment']`

### Working Axiom APL Queries for LLM Dashboard

```apl
// LLM Calls, Token Usage & Cost by Provider/Model
['scandrix-prd-traces']
| where isnotnull(['attributes.custom']['gen_ai.operation.name'])
| extend provider = coalesce(['attributes.custom']['gen_ai.provider.name'], ['attributes.custom']['gen_ai.system'], "unknown"),
         model = tostring(['attributes.custom']['gen_ai.request.model']),
         in_toks = toreal(['attributes.custom']['gen_ai.usage.input_tokens']),
         out_toks = toreal(['attributes.custom']['gen_ai.usage.output_tokens']),
         cost_usd = toreal(['attributes.custom']['gen_ai.usage.cost_usd'])
| summarize calls=count(),
            errors=countif(['status.code'] == "ERROR" or isnotnull(['attributes.custom']['error.type'])),
            input_tokens=sum(in_toks),
            output_tokens=sum(out_toks),
            total_cost_usd=sum(cost_usd),
            p95_ms=percentile(duration / 1ms, 95)
          by provider, model
```

## 3. Structured Logs Dataset (`AXIOM_LOGS_DATASET`)

`telemetry.NewConfiguredJSONLogger` ships structured JSON records with `_time`, `service`, `service.name`, `service.instance.id`, `deployment.environment`, `level`, `message`, and active `trace_id` / `span_id`:

```apl
// Error & Slow Request Overview
['scandrix-prd-logs']
| where level in ("warn", "error")
| summarize count() by service, level, message, bin_auto(_time)
```
