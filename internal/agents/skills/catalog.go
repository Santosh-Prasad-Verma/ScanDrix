// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package skills

// BundledSkill defines an embedded agent skill specification used by server-side
// review workflows and the /skills REST catalog.
type BundledSkill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Filename    string `json:"filename"`
	Content     string `json:"content"`
}

// BundledSkillsCatalog returns built-in ScanDrix security and review skill prompts.
func BundledSkillsCatalog() []BundledSkill {
	return []BundledSkill{
		{
			Name:        "scandrix-security-core",
			Description: "Real-time enterprise security guard, secret scanner, and zero-tolerance vulnerability enforcer",
			Filename:    "scandrix-security-core.md",
			Content: `---
name: scandrix-security-core
description: Real-time enterprise security guard, secret scanner, and zero-tolerance vulnerability enforcer.
---

# ScanDrix Security Core Guard
1. Zero Secret Exposure: Never commit credentials; runtime env injection only.
2. Universal Injection Prevention: Parameterized queries only; no shell string evaluation.
3. Fail-Closed Authorization: Default deny on missing context, errors, or timeouts.
4. Client Hygiene: Redact internal stack traces; generic client errors.
`,
		},
		{
			Name:        "scandrix-sec-crypto",
			Description: "Cryptographic standards, secure key management, and data encryption policies",
			Filename:    "scandrix-sec-crypto.md",
			Content: `---
name: scandrix-sec-crypto
description: Cryptographic standards, secure key management, and data encryption policies.
---

# ScanDrix Crypto Standards
1. Approved Primitives: AES-256-GCM, ChaCha20-Poly1305, Ed25519, Argon2id.
2. Disallow: MD5, SHA-1, DES, RC4, raw SHA-256 for passwords.
3. CSPRNG: Always use crypto/rand; never seedable PRNGs for tokens/IVs.
4. Nonce/IV: Never reuse an IV with the same key.
`,
		},
		{
			Name:        "scandrix-sec-infra",
			Description: "Container hardening, Dockerfiles, Kubernetes, cloud posture, and network exposure",
			Filename:    "scandrix-sec-infra.md",
			Content: `---
name: scandrix-sec-infra
description: Container hardening, Dockerfiles, Kubernetes, cloud posture, and network exposure.
---

# ScanDrix Infrastructure & Cloud Hardening
1. Non-Root Execution: Always specify USER nonroot:nonroot or numeric UID.
2. Base Images: Minimal distroless or Alpine base.
3. Read-Only Root Filesystem: readOnlyRootFilesystem: true in k8s security context.
4. Security Headers: Enforce CSP, HSTS, X-Content-Type-Options: nosniff.
`,
		},
		{
			Name:        "scandrix-sec-input-web",
			Description: "Input sanitization, schema enforcement, XSS, CSRF, and file upload protection",
			Filename:    "scandrix-sec-input-web.md",
			Content: `---
name: scandrix-sec-input-web
description: Input sanitization, schema enforcement, XSS, CSRF, and file upload protection.
---

# ScanDrix Web Security & Input Validation
1. Schemas: Validate all incoming payloads against schemas (Zod, Pydantic, JSON Schema).
2. XSS: Context-aware output encoding; no dangerouslySetInnerHTML.
3. File Uploads: Magic byte verification (libmagic); UUID filenames outside web root.
4. Cookies: HttpOnly; Secure; SameSite=Strict (SameSite=Lax for OAuth/SSO redirects).
`,
		},
		{
			Name:        "scandrix-sec-supplychain",
			Description: "Dependency management, SBOM verification, and pipeline integrity",
			Filename:    "scandrix-sec-supplychain.md",
			Content: `---
name: scandrix-sec-supplychain
description: Dependency management, SBOM verification, and pipeline integrity.
---

# ScanDrix Supply Chain Guard
1. Deterministic Builds: Commit lockfiles (go.sum, package-lock.json, pnpm-lock.yaml).
2. Auditing: Mandate govulncheck, npm audit, trivy fs.
3. Minimal Surface: Prefer standard library over external dependencies.
4. Typosquatting: Check package namespaces and verification status.
`,
		},
		{
			Name:        "scandrix-security-audit",
			Description: "Multi-phase autonomous security audit and vulnerability discovery harness",
			Filename:    "scandrix-security-audit.md",
			Content: `---
name: scandrix-security-audit
description: Autonomous multi-phase security audit and vulnerability harness for codebases, APIs, and LLM systems. Use for comprehensive security reviews, vulnerability discovery, or pen-testing.
---

# ScanDrix Security Audit Harness
1. Reconnaissance: Map architecture, trust boundaries, public surfaces, and deterministic coverage units in architecture.md and coverage-ledger.json.
2. Coverage-Led Hunting: Assign isolated hunters across attack classes (AI/LLM, Auth, RLS, Webhooks, Sandbox, Client-Side).
3. Adversarial Validation: Every candidate finding is independently tested by a verifier seeking to disprove it.
4. Structured Output: Write confirmed, needs_validation, and rejected records to findings.json validated by report-schema.json.
5. Reporting: Derive REPORT.md, FINDINGS-DETAIL.md, and NEEDS-VALIDATION.md with actionable remediation steps.
`,
		},
	}
}
