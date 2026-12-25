# Changelog

All notable changes to the **ScanDrix AI Code Review** IDE extension are documented in this file.

## [0.1.3] - 2026-12-26

### Added
- **Problems panel & editor squiggles:** Open findings now sync to VS Code's `Diagnostics` (`ScanDrix` collection) with severity mapping (`CRITICAL`/`HIGH` → Error, `MEDIUM` → Warning, `LOW` → Information, `INFO`/nitpicks → Hint).
- **Status bar indicator:** Shows sign-in prompt, live review progress, failure state, or open issue/nitpick counts; click to focus ScanDrix.
- **Quick Fix lightbulb (`CodeActionProvider`):** Offers **Apply Suggestion** (trusted workspaces), **Fix with AI**, and **Ignore Finding** directly from `Ctrl+.` / `Cmd+.` on finding lines.
- **Review Current File & quick triggers:** Added `ScanDrix: Review Current File` (editor title bar + panel button) and a Source Control (`scm/title`) button for `ScanDrix: Review Changes`.
- **Retry / Resume controls:** Added **Retry Last Review** / **Resume Stream** buttons in the panel and inline actions in **History** for `FAILED`, `PARTIAL`, and interrupted `PROCESSING` reviews.
- **Rule file schema:** Shipped `schemas/scandrix-rules.schema.json` with built-in JSON validation for `.scandrix/rules.json` and `.drixy/rules.json`.

### Fixed
- Enforced repository path-containment and symlink checks in `InlineCommentManager`, `FindingsTreeProvider`, and `ReviewedDiffProvider` before opening or editing files.
- Fixed SSE stream disconnects: malformed JSON frames now warn and continue instead of killing the stream, and clean EOF before a terminal event reconnects with `Last-Event-ID` or marks the review failed instead of hanging in `PROCESSING`.
- Persisted `pendingPkce` briefly in `SecretStorage` (10-minute TTL) so **Paste Sign-In Code from Browser** survives editor reloads/restarts; added cross-window `SecretStorage.onDidChange` sync and `validateInput` on self-hosted `webBaseUrl`.
- Preserved `#inp-search` focus and cursor position while filtering changed files in the sidebar webview.
- Read `X-ScanDrix-IDE-Version` from `package.json` instead of hardcoding `0.1.0`, refreshed hourly quota usage after review completion, surfaced cancel request failures, and fixed `verifyLinesUnchanged` false positives when `beforeHash` is absent.
- Bounded `workspaceState` snapshot storage (latest 3 sessions/repo, 64 KB/field cap) and cleaned up `scandrix-fix-*.md` temp files on terminal close plus stale (>24h) files on startup.
- Honored `autoStartTask = false` for native Cursor Composer handoff, logged completion-sound playback errors to the **ScanDrix** output channel, and aligned upload limit copy (3.5 MB local budget / 4 MiB server limit).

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
