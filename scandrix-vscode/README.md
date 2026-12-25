# ScanDrix: AI code reviews in your editor

AI coding tools help you write code faster, but reviews still happen later in pull requests. ScanDrix reviews uncommitted changes, local commits, and branch diffs directly inside VS Code, Cursor, Windsurf, Antigravity, Kiro, and VSCodium — catching bugs and security issues before you open a PR.

Requires **VS Code 1.93.0 or newer** (or a compatible editor) and the built-in **Git** extension (`vscode.git`).

- **VS Code Marketplace:** [scandrix.scandrix-vscode](https://marketplace.visualstudio.com/items?itemName=scandrix.scandrix-vscode)
- **Open VSX Registry:** [scandrix.scandrix-vscode](https://open-vsx.org/extension/scandrix/scandrix-vscode)

## ✨ Why ScanDrix

- **Reviews in the IDE:** Inspect uncommitted changes, local commits, or branch diffs without waiting for a pull request.
- **Works with your AI agent:** Hand off individual findings, all issues, or all nitpicks directly to your preferred coding agent or clipboard.
- **Bug & security focus:** Surfaces logic defects, security issues, and nitpicks as streamed inline comment threads tied to the exact lines changed.
- **Fix with AI:** Send a finding's fix prompt and context to your editor chat, terminal CLI agent, or coding assistant extension.
- **Follows your repo rules:** Automatically detects workspace rule and instruction files and includes them with your review request.
- **Language agnostic:** Reviews diffs from Git repositories across the languages your team uses.

## 🚀 Key Features

- **Streamed inline reviews:** Findings arrive over Server-Sent Events into inline comment threads plus dedicated **Findings**, **Nitpicks**, and **History** sidebar views.
- **Review uncommitted changes:** Switch between `All`, `Committed`, and `Uncommitted` scopes, compare against any branch or `HEAD`, and filter changed files before uploading.
- **Multi-repo & worktree support:** Switch between open Git repositories and worktrees right from the sidebar panel.
- **Reviewed diff view:** Open the reviewed diff directly from any finding to verify context before making changes.
- **Apply suggestions & triage:** Apply suggested code edits with drift-window line matching (disabled in Restricted Mode), ignore or unresolve findings, and send feedback.
- **Fix with AI & Fix All:** Trigger **Fix with AI** on a single finding, **Fix All with AI** for issues, or **Fix All Nitpicks with AI** from view headers.
- **Follows your coding guides:** Automatically picks up `.scandrix/rules.yaml` / `.yml` / `.json`, `.drixy/rules.yaml` / `.yml` / `.json`, `AGENTS.md`, `CLAUDE.md`, `.cursorrules`, `.windsurfrules`, and `.github/copilot-instructions.md`.
- **Post-commit review workflow:** Prompt after a local Git commit, auto-start after a 10-second cancel countdown, or disable completely.
- **Self-hosted & regional support:** Route requests to US (`api.scandrix.dev`), EU (`eu.api.scandrix.dev`), or your own self-hosted ScanDrix deployment.

## 🤖 Supported coding agents

- **Native** (default): Hands off to your editor's built-in chat when available, falling back to the clipboard.
- **Claude Code:** Opens the `anthropic.claude-code` extension when installed, or launches the `claude` CLI in a terminal.
- **Codex CLI:** Terminal handoff using the `codex` command.
- **opencode:** Terminal handoff using the `opencode` command.
- **Cline:** Opens the Cline extension (`saoudrizwan.claude-dev`) with the fix prompt copied to your clipboard.
- **Roo:** Opens Roo Code (`rooveterinaryinc.roo-cline`) with the fix prompt copied to your clipboard.
- **Kilo Code:** Opens Kilo Code (`kilocode.Kilo-Code`) with the fix prompt copied to your clipboard.
- **Augment Code:** Opens Augment Code (`augment.vscode-augment`) with the fix prompt copied to your clipboard.
- **Clipboard:** Universal fallback that copies fix instructions for any AI tool.

Works in **VS Code**, **Cursor**, **Windsurf**, **Antigravity**, **Kiro**, and **VSCodium**.

## 🏁 Getting Started

1. Install **ScanDrix AI Code Review** from the VS Code Marketplace or Open VSX.
2. Open a folder containing a Git repository and click the **ScanDrix** icon in the Activity Bar.
3. Run **`ScanDrix: Sign In`** to authenticate via browser OAuth 2.0 PKCE (`S256`).
   - If browser-to-editor URI redirects are blocked (for example on Linux, WSL, or Remote SSH), run **`ScanDrix: Paste Sign-In Code from Browser`** while your sign-in session is active.
   - For self-hosted instances, run **`ScanDrix: Configure Self-Hosted URL & Sign In`**.
4. Pick a review scope (`All`, `Committed`, or `Uncommitted`), select files, and click **Review Changes**.

## Review completion notifications

`scandrix.completionNotifications` is enabled by default (`true`). When a review completes, VS Code displays an information notification with the number of issues and nitpicks found. Set it to `false` in user settings to silence completion notifications.

## Review completion sound

Enable `scandrix.reviewCompletionSound` (`false` by default) to play a short system chime when a review completes in a local desktop session (skipped automatically in remote sessions such as SSH, WSL, or containers):

- **macOS:** plays `/System/Library/Sounds/Glass.aiff` via `afplay`.
- **Windows:** plays `SystemSounds::Asterisk` via PowerShell.
- **Linux:** plays `/usr/share/sounds/freedesktop/stereo/complete.oga` via `paplay`.

## Local review file selection

`scandrix.respectGitIgnore` defaults to `true` and excludes ignored **untracked** files from the changes Git supplies for review. Tracked files (including staged and committed changes) remain eligible according to Git semantics.

Before uploading any diff, the extension also applies:

- **Built-in exclusions:** Skips common credential files (`.env`, `.env.*`, `.pem`, `.key`, `.p12`, `.pfx`, `.jks`, `.keystore`, `id_rsa`, `id_ed25519`, `id_ecdsa`, `.npmrc`, `.pypirc`), lockfiles, minified bundles (`.min.js`, `.min.css`, `.bundle.js`), and binary files.
- **Repository containment:** Rejects symlinks that resolve outside the repository root.
- **Payload limits:** Enforces a 2 MB per-file cap and a 3.5 MB local upload budget (leaving headroom under the 4 MiB server limit).
- **Pattern-based secret redaction:** Masks matching credential patterns before upload (private key blocks, AWS access keys, GitHub/GitLab PATs, Stripe/Anthropic/OpenAI/Slack tokens, JWTs, database connection URIs, GCP `private_key_id`, and generic secret assignments). Pattern matching lowers accidental exposure risk but cannot guarantee every secret format is caught.

## Security & Restricted Mode

- **Credential storage:** Access and refresh tokens are stored using VS Code `SecretStorage` (your OS keychain), never in workspace settings.
- **Transport:** Requests use HTTPS (plain `http://` is permitted only for `localhost` / `127.0.0.1`).
- **Restricted Mode:** In untrusted workspaces, `scandrix.apiBaseUrl`, `scandrix.agentType`, `scandrix.autoStartTask`, and `scandrix.autoReviewMode` are disabled, along with **Apply Suggestion**. **Fix with AI** falls back to copying prompts to the clipboard instead of launching agents.

## Configuration

| Setting | Default | Scope | Description |
| --- | --- | --- | --- |
| `scandrix.accountRegion` | `"us"` | Application | API data residency region (`us` or `eu`). |
| `scandrix.apiBaseUrl` | `""` | Application | Custom self-hosted API base URL (disabled in Restricted Mode). |
| `scandrix.webBaseUrl` | `""` | Application | Custom self-hosted dashboard URL for browser PKCE sign-in. |
| `scandrix.respectGitIgnore` | `true` | Window | Exclude untracked files matched by `.gitignore` from reviews. |
| `scandrix.autoReviewMode` | `"prompt"` | Window | Post-commit behavior: `prompt`, `auto` (10s cancel countdown), or `disabled`. |
| `scandrix.agentType` | `"native"` | Window | Target coding agent for **Fix with AI** and **Fix All** handoffs. |
| `scandrix.autoStartTask` | `false` | Window | Automatically submit prompts to terminal CLI agents (`false` prefills first). |
| `scandrix.completionNotifications` | `true` | Application | Show a VS Code notification when a review finishes. |
| `scandrix.reviewCompletionSound` | `false` | Application | Play a system chime when a review completes locally. |

## 🔄 Integrations

ScanDrix supports pull request workflows across **GitHub**, **GitLab**, **Bitbucket**, **Azure Repos**, and **Forgejo**.

## ❓ Frequently Asked Questions

**Q: Is ScanDrix free to use?**
A: ScanDrix offers a free Community tier with plan-based usage limits. See [ScanDrix Pricing](https://www.scandrix.dev/pricing) for Teams and Enterprise plans, or contact support@scandrix.dev.

**Q: How is this different from Copilot, Cursor, or Claude Code?**
A: Those tools help you generate and edit code. ScanDrix reviews your diffs for bugs and security issues, then hands findings off to those same tools to apply fixes.

**Q: How are my diffs and tokens handled?**
A: Selected diffs are sent over HTTPS to your configured region (`us`, `eu`, or a self-hosted URL) after local file exclusions and pattern-based secret redaction. Auth tokens live in VS Code `SecretStorage` (your OS keychain).

**Q: Where can I inspect commands, settings, and views?**
A: Open the **Features** tab on this extension page to see all registered commands, settings, views, and activation events, or check **Changelog** for release notes.

## Links & Support

- **Documentation:** https://docs.scandrix.dev/en/how_to_use/overview
- **Website:** https://www.scandrix.dev/ide-extension
- **Issues & Source:** https://github.com/Santosh-Prasad-Verma/ScanDrix
- **Discord:** https://discord.gg/UEdxv7DkJ
- **License:** [AGPL-3.0-only](./LICENSE)
