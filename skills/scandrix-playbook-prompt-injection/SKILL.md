---
name: scandrix-playbook-prompt-injection
description: LLM prompt injection & agentic tool abuse playbook covering indirect injection, confused-deputy tools, and unsafe model outputs
---

# LLM Prompt Injection & Agentic Security

Untrusted content ingested by LLMs (PR descriptions, code comments, RAG documents, filenames, web pages, MCP tool results) can steer model reasoning, abuse privileged tools, or inject unsafe payloads into downstream sinks.

## High-Risk Code Patterns

- Concatenating untrusted repository files, PR comments, issue titles, or external tool outputs into prompts alongside system instructions without explicit boundary delimiters or Unicode-smuggling sanitization.
- Relying on system prompt wording ("only query your own workspace") as the sole authorization boundary instead of enforcing tenant/actor checks inside every tool execution handler.
- Passing raw model outputs or tool-call arguments directly into SQL queries, shell commands, HTML/DOM sinks, Markdown links/images (exfiltration via image URLs), or HTTP fetchers without server-side validation.
- Dynamically loading or enabling untrusted in-repo agent skills or MCP servers without manifest validation, path confinement, and schema checks.

## Verification Checklist

1. Confirm untrusted inputs are sanitized (control/BiDi characters stripped) and separated from system directives.
2. Confirm every agent tool enforces strict argument validation, path confinement, and workspace authorization server-side regardless of what the LLM asks.
3. Verify model output rendered in UI or emails is escaped/sanitized and never triggers privileged side effects without explicit human or policy confirmation.
