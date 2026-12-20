# Changelog

All notable changes to the **ScanDrix AI Code Review** IDE extension are documented in this file.

## [0.1.2] - 2026-12-20

### Fixed
- Added cross-window refresh-token locking (`withCrossWindowRefreshLock`) and a `SecretStorage` re-read check before refreshing or clearing local credentials, preventing two open editor windows from racing single-use `/v1/auth/ide/refresh` rotations and signing each other out.
- Cleared local session state directly when `/v1/auth/ide/refresh` rejects a token (`401`/`403`) instead of issuing a redundant `/v1/auth/ide/logout` call with the already-rejected token.

## [0.1.1] - 2026-12-20

### Added
- Structured product README covering key features, supported coding agents, notifications, sound playback, local file safeguards, configuration reference, integrations, and FAQs.
- Added `CHANGELOG.md` so release notes appear in the **Changelog** tab on VS Code, the VS Code Marketplace, and Open VSX.
- Included `AGPL-3.0-only` license metadata (`LICENSE`), repository, homepage, and issue tracker links in `package.json`.

## [0.1.0] - 2026-12-19

### Added
- Initial public release for VS Code (`>=1.93.0`), Cursor, Windsurf, Antigravity, Kiro, and VSCodium.
- OAuth 2.0 PKCE (`S256`) sign-in with OS keychain storage (`SecretStorage`), manual browser code fallback (`ScanDrix: Paste Sign-In Code from Browser`), and self-hosted API/web URL configuration.
- Multi-repository and Git worktree support with `All`, `Committed`, and `Uncommitted` diff scopes and branch comparison.
- SSE-streamed inline comment threads alongside **Findings**, **Nitpicks**, and **History** sidebar views, plus a reviewed diff viewer.
- Finding triage actions: **Apply Suggestion** (with drift-window matching), **Ignore Finding**, **Unresolve Finding**, and **Provide Feedback**.
- **Fix with AI**, **Fix All with AI**, and **Fix All Nitpicks with AI** handoffs supporting `native`, `claude-code`, `codex-cli`, `opencode`, `cline`, `roo`, `kilo-code`, `augment-code`, and `clipboard`.
- Automatic detection of workspace rule files (`.scandrix/rules.*`, `.drixy/rules.*`, `AGENTS.md`, `CLAUDE.md`, `.cursorrules`, `.windsurfrules`, `.github/copilot-instructions.md`).
- Local safeguards: `.gitignore` handling for untracked files, credential/lockfile/minified/binary exclusions, symlink containment checks, pattern-based secret redaction, 2 MB per-file / 3.5 MB total upload caps, and Restricted Mode restrictions.
- Optional post-commit review mode (`prompt`, `auto`, `disabled`), completion notifications, and local desktop completion sound.
