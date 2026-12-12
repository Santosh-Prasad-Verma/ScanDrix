---
title: "Terms of Service"
description: "Terms governing access to ScanDrix Cloud, Self-Hosted Enterprise, documentation, and AGPL-3.0 open-source components."
---

# Terms of Service — ScanDrix

_Effective Date: December 8, 2026_

By accessing or using **ScanDrix Cloud**, **Self-Hosted ScanDrix Enterprise**, or the public website at `scandrix.dev`, `app.scandrix.dev`, and `docs.scandrix.dev` (collectively, the "Service"), operated by ScanDrix AI, you ("Customer") agree to these Terms of Service ("Terms"). Where Customer has a signed Enterprise Order Form or Data Processing Addendum (`https://www.scandrix.dev/legal/dpa`), those executed agreements govern in the event of a conflict.

## 1. Eligibility & License Scope

- You must be at least 16 years old and authorized to bind the organization you represent.
- ScanDrix provides automated pull request code reviews, AST/static security analysis, pre-merge release gates, and optional automated fix generation across supported Git providers (GitHub, GitLab, Bitbucket, Azure Repos, and Forgejo).
- Open-source ScanDrix software remains available under the **GNU Affero General Public License v3.0 (AGPL-3.0)**; nothing in these Terms restricts rights granted under AGPL-3.0 for open-source distributions.

## 2. Customer Data Ownership & Limited Operational License

- **Source Code Ownership:** Customer retains 100% of all right, title, and interest in its source code, repositories, pull requests, diffs, Drixy rules, and findings.
- **Limited Operational License:** Customer grants ScanDrix a limited, non-exclusive license to host, parse, analyze, and display Customer content solely to operate and support the Service. That license ends upon deletion or workspace closure in accordance with our [Privacy Policy](./PRIVACY_POLICY.md).
- **No AI Model Training:** Customer source code, diffs, and review prompts are **never** used to train foundation or third-party AI models.

## 3. Acceptable Use

Customer agrees not to:
- Analyze repositories Customer does not have authorization to process;
- Bypass or probe rate limits, authentication, sandbox isolation, or PostgreSQL Row-Level Security (`FORCE ROW LEVEL SECURITY`);
- Share or redistribute managed AI capacity across unauthorized workspaces or resell the hosted Service without written agreement;
- Use the Service to distribute malware or execute unauthorized security scanning against third-party infrastructure.

## 4. Subscriptions, Seats, Billing & Refunds

- **Plans & Seats:** Paid tiers (**Teams / Pro** and **Enterprise**) are billed in advance (monthly or annually) per assigned developer Git seat via **Razorpay** or Enterprise order form. Prices exclude applicable taxes.
- **Cancellation:** Customer may cancel renewals at any time from workspace billing settings or by emailing `legal@scandrix.dev`. Cancellation stops the next renewal cycle.
- **Refund Policy:** First-time paid subscribers may request a full refund within **7 days** of their initial charge (`https://www.scandrix.dev/refund`). After 7 days or on subsequent renewals, fees are non-refundable unless required by law.
- **Failed Payments:** After failed renewal retries, the workspace reverts to the Free plan without deleting repository history or rules.
- **BYOK Model Billing:** When using **Bring Your Own Key (BYOK)**, inference token fees are billed directly to Customer by the selected AI provider with zero ScanDrix markup.

## 5. Service Levels & Advisory Disclaimer

Unless otherwise guaranteed in a signed Enterprise Order Form:
- **Free plan:** Provided as-available with no uptime commitment.
- **Teams:** 99.9% monthly API availability target and priority support.
- **Enterprise:** 99.99% availability SLA with contractual service credits where specified in the order form.

Except as expressly stated in an Enterprise SLA, the Service is provided **"as-is"** and **"as-available"**. Automated reviews, taint traces, pre-merge gate evaluations, and generated patches are decision-support tools; Customer's engineering team retains responsibility for code merged or deployed to production.

## 6. Limitation of Liability

To the maximum extent permitted by applicable law, neither party is liable for indirect, incidental, special, consequential, or punitive damages, and each party's aggregate liability under these Terms is capped at the greater of fees paid in the prior 12 months or USD 100 (excluding liability that cannot be excluded by law or obligations under an executed Data Processing Addendum).

## 7. Termination & Data Erasure

Either party may terminate for uncured material breach after 30 days' written notice. Customer may uninstall Git integrations, revoke tokens, delete accounts (`DELETE /api/v1/user`), or suspend workspaces (`DELETE /api/v1/org`) at any time; suspended workspaces undergo automated hard deletion and storage cleanup after 30 days via `RetentionPurgeCron`, or sooner upon GDPR/DPDP request to `privacy@scandrix.dev`.

## 8. Contact

Legal notices, Enterprise agreements, and DPA requests: `legal@scandrix.dev`. Privacy & India DPDP Act inquiries: `privacy@scandrix.dev`.
