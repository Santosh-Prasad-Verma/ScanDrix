# Frontend Architecture (`scandrix-dashboard`)

Next.js 16 (`next@16.4.6`) App Router dashboard (port `3001`) backed by the Go REST/SSE API (`SCANDRIX_API_URL`, port `8080`), with `@tanstack/react-query`, strict CSP nonces, `httpOnly` cookie sessions, and a browser-safe BFF proxy.

> **Sibling site:** The marketing site (`ScanDrix-website`, port `3000`, `next@^15.5.29`) runs separately, while public product documentation lives in Mintlify under `docs/` (`https://docs.scandrix.dev/`).

## 1. Route surface

`scandrix-dashboard/src/app/` contains 101 `page.tsx` routes and 28 `layout.tsx` files across public auth flows (`/sign-in`, `/sign-up`, `/confirm-email`, `/reset-password`, legal pages) and authenticated workspace routes under `src/app/(app)/`:

| Area | Primary paths | Notes |
|---|---|---|
| Cockpit & Analytics | `/`, `/cockpit`, `/organization/cockpit` | Parallel slots (`@bugRatioAnalytics`, `@deployFrequencyAnalytics`, `@prCycleTimeChart`, etc.) |
| Pull Requests & Reviews | `/pull-requests`, `/pull-requests/[repositoryId]/[prNumber]`, `/review-suggestions`, `/issues` | Inline diffs, findings, suggestions, SSE streaming |
| Rules & Custom Agents | `/rules`, `/library/drixy-rules`, `/settings/code-review`, `/settings/code-review/[repositoryId]/risk` | Plain-language rules, library packs, dry-run previews |
| BYOK & Token Usage | `/byok`, `/byok/provider`, `/byok/manual` | Per-workspace encrypted provider keys, model routing, token metrics |
| Billing & Licensing | `/choose-plan`, `/billing`, `/settings/subscription`, `/referrals` | Razorpay plans (`COMMUNITY`, `TEAM`, `ENTERPRISE`), credits, seat management, signed license view |
| Org, SSO & Integrations | `/organization/sso`, `/organization/notifications`, `/integrations`, `/settings/git`, `/settings/integrations` | SAML 2.0 SSO, RBAC, SCM apps, notifications |
| BFF API Routes | `src/app/api/proxy/api/[...path]/route.ts`, `src/app/api/auth/*` | Origin check, path allowlist, `httpOnly` bearer injection, SSE passthrough |

## 2. Auth, session & BFF proxy flow

1. Authentication endpoints (`/api/auth/login`, `/api/auth/register`, `/api/auth/oauth/[provider]`, `/api/auth/oauth/complete`, `/api/auth/mfa/challenge`, `/api/auth/refresh`, `/api/auth/logout`) delegate credential validation and OAuth state handling directly to the Go backend (`SCANDRIX_API_URL`).
2. Sessions are stored exclusively in **`httpOnly: true`** cookies (`scandrix_token` 15m access JWT + `scandrix_refresh` 30d refresh token, `sameSite: "lax"`, `secure` in production).
3. `src/middleware.ts` generates per-request CSP nonces, verifies session JWTs via WebCrypto (`src/lib/auth-session.ts`), and enforces route-level role gates (`src/lib/permissions.ts`).
4. Browser requests go through `/api/proxy/api/[...path]` (`GET`, `POST`, `PUT`, `DELETE`, `PATCH`, plus `/events` & `/stream` SSE passthrough) with `hasValidOrigin` enforcement on mutations and server-side Bearer header injection.
5. `src/app/api/auth/dev-login/route.ts` fails closed with `404` outside `NODE_ENV === "development"` and requires explicit `DEV_LOGIN_EMAIL` / `DEV_LOGIN_PASSWORD` env vars (real backend login, no hardcoded bypass).

## 3. Data integrity & licensing

- **Zero synthetic metrics:** UI components surface API errors, loading skeletons, or explicit unavailable/empty states (`src/lib/format-metrics.ts`) instead of fabricating metric fallbacks.
- **Server-authoritative enforcement:** UI plan/RBAC checks mirror `/capabilities`, while Go `RequireFeature` and RBAC middleware enforce access control server-side.
- **License:** Open source under the **[GNU Affero General Public License v3.0 (AGPL-3.0)](../../LICENSE)**.
