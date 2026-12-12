---
name: scandrix-playbook-cmdi
description: Command & argument injection playbook covering shell invocation, argv option smuggling, flag injection, and sandbox escapes
---

# Command & Argument Injection

Passing untrusted strings into shells or external binaries lets attackers execute arbitrary commands or hijack CLI flags even when no shell is invoked.

## High-Risk Code Patterns

- Shell wrappers (`sh -c`, `bash -c`, `cmd /c`, `os.system`, `child_process.exec`, `subprocess.run(..., shell=True)`) invoked with interpolated file paths, branch names, commit messages, or repo slugs.
- Array-based `exec.Command(bin, args...)` where an attacker-controlled operand can start with `-` or `--` (e.g. `git diff <branch>`, `git clone <url>`, `tar`, `rsync`) and inject flags like `--upload-pack=...`, `--output=...`, or `-c ...` unless separated by `--`.
- Dynamic environment injection (`LD_PRELOAD`, `GIT_SSH_COMMAND`, `GIT_EXEC_PATH`, `NODE_OPTIONS`) passed to child processes.
- Symlink traversal when copying, extracting, or reading checked-out repository files inside workers or sandboxes.

## Verification Checklist

1. Replace shell invocation with direct binary arguments (`exec.CommandContext(ctx, bin, ...)`).
2. Reject control bytes / null bytes and pass `--` before user-controlled operands (`git` refs, paths, filenames), or reject values starting with `-` (or containing `ext::` in git URLs).
3. Restrict child `Env` to an explicit safe allowlist rather than forwarding secret-bearing host env vars.
4. Resolve file paths with `filepath.Clean` + symlink resolution (`filepath.EvalSymlinks`) scoped inside the intended checkout directory.
