---
name: scandrix-playbook-smuggling
description: HTTP request smuggling & header normalization playbook covering CL/TE desync, proxy header confusion, and cache poisoning
---

# HTTP Request Smuggling & Parser Differentials

Disagreements between CDNs, ingress proxies, gateways, and application servers over framing headers, forwarded identity headers, or URL normalization let attackers smuggle requests or forge trust boundaries.

## High-Risk Code Patterns

- Accepting both `Content-Length` and `Transfer-Encoding` or forwarding hop-by-hop headers blindly in custom reverse proxies (`httputil.ReverseProxy`).
- Trusting `X-Forwarded-For`, `X-Real-IP`, `X-Forwarded-Host`, `X-Original-URL`, or `X-Rewrite-URL` for rate limiting, IP allowlists, webhook routing, or SSRF guards without stripping untrusted client headers at trusted proxy hops.
- Authentication/RBAC middleware normalizing `r.URL.Path` differently from the router (`//admin`, `/api/../admin`, trailing slash, encoded `%2f` / `;`).
- `CRLF` (`\r`, `\n`) injection into response headers (`Location`, `Content-Disposition`, `Set-Cookie`) or custom upstream proxy requests.

## Verification Checklist

1. Verify proxy/gateway handlers sanitize hop-by-hop headers and strip/overwrite client-supplied identity/forwarding headers unless arriving from trusted CIDRs.
2. Confirm URL path matching for auth/allowlists runs on the canonicalized route seen by the router handler.
3. Verify header writers strip/reject `\r` and `\n` on any user-influenced header value.
4. Ensure consistent strict `Content-Type` / body framing checks on webhook and proxy endpoints.
