---
name: scandrix-playbook-sast
description: Source-aware whole-repository SAST methodology covering ingress-to-sink tracing, cross-component semantics, and evidence verification
---

# Source-Aware Static Analysis & Taint Tracing

Effective deep scanning prioritizes real ingress-to-sink execution paths and cross-component trust boundaries over noisy single-line regex alerts.

## Analysis Workflow

1. **Map Trust Boundaries & Attack Surfaces:** Identify HTTP/GraphQL/gRPC routes, webhook handlers, background job consumers, auth/RBAC middleware, file uploaders, outbound HTTP clients, and DB/exec sinks.
2. **Trace Lifecycle Across Components:** Follow untrusted input through parsing -> normalization -> auth check -> business logic -> persistence/sink. Watch for parser differentials where validation checks one representation and the sink consumes another.
3. **Prioritize Critical Paths:**
   - Unauthenticated / webhook routes reaching DB writes, redirects, or external fetchers.
   - Admin/billing/tenant mutations missing server-side `workspace_id` or role checks.
   - Multi-step check-then-act state changes lacking DB locks or unique constraints.
   - Secrets, KMS/token handling, or child-process execution in workers/sandboxes.
4. **Verify Controls Before Ruling Out:** When a surface looks safe, cite the exact middleware, query filter, or sanitizer enforcing the control in the codebase rather than assuming upstream protection.
