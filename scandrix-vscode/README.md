# ScanDrix AI Code Review

Review uncommitted changes, local commits, and branch diffs for bugs and security issues before opening a pull request. Findings stream into inline comment threads and dedicated sidebar views inside VS Code and VS Code-compatible editors.

Requires **VS Code 1.93.0 or newer** (or a compatible editor such as Cursor, Windsurf, Antigravity, Kiro, or VSCodium) and the built-in **Git** extension (`vscode.git`).

## Installation

- **VS Code Marketplace:** [scandrix.scandrix-vscode](https://marketplace.visualstudio.com/items?itemName=scandrix.scandrix-vscode)
- **Open VSX Registry** (Cursor, Windsurf, Antigravity, Kiro, VSCodium): [scandrix.scandrix-vscode](https://open-vsx.org/extension/scandrix/scandrix-vscode)

Or search for **`ScanDrix AI Code Review`** in your editor's Extensions panel.

## Getting Started

1. Open a folder containing a Git repository.
2. Open the **ScanDrix** icon in the Activity Bar.
3. Run **`ScanDrix: Sign In`** (OAuth 2.0 with PKCE `S256` via your browser).
   - If browser redirect callbacks are unavailable in your environment, run **`ScanDrix: Paste Sign-In Code from Browser`**.
   - For self-hosted deployments, run **`ScanDrix: Configure Self-Hosted URL & Sign In`**.
4. Choose which changes to inspect (`All`, `Committed`, or `Uncommitted`), select files, and start a review.

## What It Does

- **Review scope & multi-repo support:** Switch between repositories and Git worktrees, filter changed files, and compare against a base branch or `HEAD`.
- **Streamed inline comments:** Findings arrive over Server-Sent Events and appear as inline comment threads alongside **Findings**, **Nitpicks**, and **History** views.
- **Reviewed diff view:** Open the reviewed diff directly from any finding.
- **Apply suggestions & triage:** Apply suggested code edits (with drift-window line matching; disabled in Restricted Mode), ignore or unresolve findings, and send feedback on individual findings.
- **Coding agent handoff:** Hand off single findings, all issues, or all nitpicks via **Fix with AI** to your configured target (`native`, `claude-code`, `codex-cli`, `opencode`, `cline`, `roo`, `kilo-code`, `augment-code`, or `clipboard`).
- **Post-commit review prompt:** Optionally prompt for review after a local Git commit, auto-start, or disable completely.

## Privacy & Local Safeguards

Selected diffs are sent over HTTPS to the ScanDrix API for your selected region (`https://api.scandrix.dev`, `https://eu.api.scandrix.dev`, or your configured self-hosted URL). Before any upload happens, the extension applies these local checks:

- **Credential storage:** Access and refresh tokens are stored using VS Code `SecretStorage` (your OS keychain), not in workspace settings.
- **Repository containment:** Symlinks resolving outside the repository root are rejected.
- **File exclusions:** Skips common credential files (`.env`, `.env.*`, `.pem`, `.key`, `.p12`, `.pfx`, `.jks`, `.keystore`, `id_rsa`, `id_ed25519`, `id_ecdsa`, `.npmrc`, `.pypirc`), lockfiles, minified bundles (`.min.js`, `.min.css`, `.bundle.js`), and binary files. Respects `.gitignore` for untracked files by default.
- **Pattern-based secret redaction:** Masks matching patterns before upload (private key blocks, AWS access keys, GitHub/GitLab PATs, Stripe/Anthropic/OpenAI/Slack tokens, JWTs, database connection URIs, GCP `private_key_id`, and generic secret assignments). Pattern matching lowers accidental exposure risk but cannot guarantee every secret format is caught.
- **Payload limits:** Enforces a 2 MB per-file limit and 3.5 MB total upload limit.
- **Restricted Mode:** In untrusted workspaces, `scandrix.apiBaseUrl`, `scandrix.agentType`, `scandrix.autoStartTask`, and `scandrix.autoReviewMode` are disabled, along with applying suggestions.

## Configuration

| Setting | Default | Description |
| --- | --- | --- |
| `scandrix.accountRegion` | `"us"` | API data residency region (`us` or `eu`). |
| `scandrix.apiBaseUrl` | `""` | Custom self-hosted API base URL (HTTPS required outside loopback; disabled in Restricted Mode). |
| `scandrix.webBaseUrl` | `""` | Custom self-hosted dashboard URL for browser PKCE sign-in. |
| `scandrix.respectGitIgnore` | `true` | Exclude untracked files matched by `.gitignore` from reviews. |
| `scandrix.autoReviewMode` | `"prompt"` | Post-commit behavior: `prompt`, `auto` (10-second cancel countdown), or `disabled`. |
| `scandrix.agentType` | `"native"` | Target for **Fix with AI** handoffs (`native`, `claude-code`, `codex-cli`, `opencode`, `cline`, `roo`, `kilo-code`, `augment-code`, `clipboard`). |
| `scandrix.autoStartTask` | `false` | Automatically submit prompts to the target agent (`false` prefills for review first). |
| `scandrix.completionNotifications` | `true` | Show a desktop notification when an asynchronous review finishes. |
| `scandrix.reviewCompletionSound` | `false` | Play a chime when a review completes. |

## Links & Support

- **Documentation:** https://docs.scandrix.dev/en/how_to_use/overview
- **Website:** https://www.scandrix.dev/ide-extension
- **Issues & Source:** https://github.com/Santosh-Prasad-Verma/ScanDrix
- **Discord:** https://discord.gg/UEdxv7DkJ
- **License:** [AGPL-3.0-only](./LICENSE)
