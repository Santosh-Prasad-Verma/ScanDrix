---
name: scandrix-playbook-ssrf
description: Server-Side Request Forgery (SSRF) playbook covering metadata endpoints, redirect hops, DNS rebinding, and egress guards
---

# Server-Side Request Forgery (SSRF)

Outbound requests constructed from user-supplied URLs, webhook targets, avatar/link previewers, OAuth metadata URLs, or importer jobs allow attackers to probe internal control planes, cloud metadata services, or sidecars.

## High-Risk Code Patterns

- `http.Get`, `http.NewRequest`, `fetch`, `axios`, or `requests.get` called with an unvalidated or host-only string URL.
- Validation performed via regex/string prefix check (bypassed with `user@evil`, IPv6 forms, octal/hex IPs, URL parser differentials, or trailing dots).
- Pre-flight DNS lookup followed by a separate HTTP client call without pinning the resolved IP on the dialer (TOCTOU / DNS rebinding).
- Default HTTP client following `301`/`302`/`307` redirects into `169.254.169.254`, loopback (`127.0.0.1`, `[::1]`), or RFC1918 subnets (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`).
- Non-HTTP schemes permitted (`file://`, `gopher://`, `dict://`) or internal service ports reachable across shared cluster networks.

## Verification Checklist

1. Ensure scheme is strictly `https` (or explicitly allowlisted `http`/`https`).
2. Validate resolved IPs at dial time (`net.Dialer.Control` / `netguard`) rejecting loopback, link-local, multicast, unspecified, ULA, and private CIDRs.
3. Re-validate every HTTP redirect hop or disable auto-redirects (`CheckRedirect`).
4. Bound response body reads (`io.LimitReader`) and client timeouts so large/slow upstream responses cannot exhaust memory or workers.
