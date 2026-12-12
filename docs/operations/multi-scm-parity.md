# Multi-SCM Parity Matrix

ScanDrix supports uniform PR lifecycle triggers, conversational command parsing, gate check publishing, and thread resolution across five SCM platforms.

| Capability | GitHub | GitLab | Bitbucket | Azure DevOps | Forgejo |
|---|---|---|---|---|---|
| PR Open / Synchronize Webhook | Yes | Yes | Yes | Yes | Yes |
| Replay Idempotency Guard (`webhook_idempotency_keys`) | Yes | Yes | Yes | Yes | Yes |
| PR Comment Commands (`review`, `remember`, `pause`, `resume`, `resolve`, `help`) | Yes | Yes | Yes | Yes | Yes |
| Fast Command Queue Lane (`scandrix.fast.commands.v1`) | Yes | Yes | Yes | Yes | Yes |
| Pre-Merge Policy Gate Check / Status Publishing | Check Run | Commit Status | Build Status | PR Status | Commit Status |
| Automated Fix Commits (`dry_run`, `new_branch`, `commit_to_pr`, `revert`) | Yes | Git Adapter | Git Adapter | Git Adapter | Git Adapter |
| In-Repo Instruction Discovery (`.scandrix/rules/`, `AGENTS.md`, `.cursor/rules/`) | Yes | Yes | Yes | Yes | Yes |

Verification test: `internal/platform/infrastructure/webhooks/multi_scm_parity_test.go` (`go test -race ./internal/platform/infrastructure/webhooks/...`).
