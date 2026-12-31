package tools

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/scandrix/backend/internal/pathguard"
)

// This replaces a blocklist of destructive commands (`rm`, `mv`, `dd`, ...).
// A blocklist is trivially defeated: `cat x; rm -rf /`, `echo hi && rm -rf /`
// and `$(rm -rf /)` all start with an allowed word, and the command was
// passed to `sh -c`, so every shell metacharacter was live. An allowlist of
// binaries plus no shell is what actually makes it read-only.
//
// AUDIT_REMEDIATION.md: gosec G702, command injection.
var commandAllowlist = map[string]bool{
	// inspection
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true,
	"pwd": true, "echo": true, "file": true, "stat": true, "du": true,
	// search
	"grep": true, "egrep": true, "fgrep": true, "rg": true, "find": true, "which": true,
	// diff
	"diff": true, "cmp": true,
	// git, read-only subcommands only (enforced separately)
	"git": true,
}

// gitReadOnlySubcommands are the only git operations permitted. `git` can write
// (commit, push, checkout, clean, config) so the binary alone is not safe.
//
// `branch` and `remote` are deliberately absent even though a bare
// `git branch` or `git remote -v` only reads: `git branch -D x` deletes a
// branch, `git branch new` creates one, `git remote remove origin` rewrites
// .git/config, and the subcommand is the only thing this check looks at, so
// those mutations would otherwise ride in on an allowed verb.
var gitReadOnlySubcommands = map[string]bool{
	"status": true, "log": true, "diff": true, "show": true, "blame": true,
	"rev-parse": true, "ls-files": true, "ls-tree": true, "shortlog": true,
	"describe": true, "cat-file": true, "grep": true,
}

// dangerousFlags lists flags that turn an otherwise read-only binary into a
// writer or an executor, keyed by binary.
//
//	find  -exec/-execdir/-ok/-okdir run another command; -delete removes
//	       matches; -fprint/-fprintf/-fls write to a file.
//	diff / git  --output=<file> (and -o) write the result to disk.
//	git  --ext-diff runs the user's configured external diff driver, which is
//	       arbitrary command execution.
var dangerousFlags = map[string][]string{
	"find":  {"-delete", "-exec", "-execdir", "-ok", "-okdir", "-fprint", "-fprintf", "-fls", "-files0-from", "--files0-from", "-L", "-H", "-follow"},
	"diff":  {"--output", "-o", "-f", "--file", "-O", "-m", "--files0-from"},
	"git":   {"--output", "-o", "-O", "-f", "--file", "-m", "--files0-from", "--ext-diff", "--exec", "--upload-pack", "--receive-pack", "-c", "--config-env", "--exec-path", "--namespace", "--html-path", "--man-path", "--info-path"},
	"rg":    {"--pre", "--pre-glob", "--search-zip", "-z", "-f", "--file", "-O", "-m", "--files0-from", "-L", "--follow"},
	"grep":  {"--pre", "-f", "--file", "-O", "-m", "--files0-from", "-R", "--dereference-recursive"},
	"egrep": {"--pre", "-f", "--file", "-O", "-m", "--files0-from", "-R", "--dereference-recursive"},
	"fgrep": {"--pre", "-f", "--file", "-O", "-m", "--files0-from", "-R", "--dereference-recursive"},
	"cat":   {"--files0-from"},
	"head":  {"--files0-from"},
	"tail":  {"--files0-from"},
	"wc":    {"--files0-from"},
	"cmp":   {"--files0-from"},
	"ls":    {"-L", "--dereference", "-H", "--dereference-command-line"},
	"stat":  {"-L", "--dereference"},
	"du":    {"-L", "--dereference", "-H", "-D", "--dereference-args", "--files0-from"},
}

func extractGitDirFlagTarget(args []string, idx *int) (string, bool, error) {
	a := args[*idx]
	switch {
	case a == "-C" || a == "--git-dir" || a == "--work-tree":
		if *idx+1 >= len(args) {
			return "", true, fmt.Errorf("git flag %q requires a path argument", a)
		}
		*idx++
		return args[*idx], true, nil
	case strings.HasPrefix(a, "-C") && len(a) > 2:
		return a[2:], true, nil
	case strings.HasPrefix(a, "--git-dir="):
		return strings.TrimPrefix(a, "--git-dir="), true, nil
	case strings.HasPrefix(a, "--work-tree="):
		return strings.TrimPrefix(a, "--work-tree="), true, nil
	default:
		return "", false, nil
	}
}

func hasDangerousAttachedFlag(bin, a string) bool {
	flags := dangerousFlags[bin]
	for _, f := range flags {
		if a == f || strings.HasPrefix(a, f+"=") {
			return true
		}
		// Short single-dash flags (e.g. -o/tmp/x, -cfoo=bar, -f/etc/passwd) can attach values without '='.
		if len(f) == 2 && strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "--") && strings.HasPrefix(a, f) {
			return true
		}
	}
	return false
}

// splitCommand tokenizes a command line into argv, honouring single and double
// quotes and backslash escapes. It performs no variable expansion, globbing or
// command substitution, so the result is a literal argument vector.
func splitCommand(s string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		inWord  bool
		quote   rune
		escaped bool
	)
	flush := func() {
		if inWord {
			args = append(args, cur.String())
			cur.Reset()
			inWord = false
		}
	}
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			inWord = true
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
			inWord = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			flush()
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote in command")
	}
	if escaped {
		return nil, fmt.Errorf("trailing backslash in command")
	}
	flush()
	return args, nil
}

// validateReadOnlyCommand returns the argument vector when the command is a
// single allowed read-only invocation, and an error otherwise.
//
// Rejecting anything with shell metacharacters up front is belt-and-braces:
// the executor never uses a shell, so they would be inert, but refusing them
// means a caller cannot smuggle one past a future refactor.
func validateReadOnlyCommand(s string) ([]string, error) {
	return validateReadOnlyCommandInRoot(s, "")
}

func validateReadOnlyCommandInRoot(s, rootDir string) ([]string, error) {
	if strings.ContainsAny(s, ";|&$`\n<>(){}*?\r\\") {
		return nil, fmt.Errorf("command contains shell metacharacters, which are never needed in a read-only sandbox")
	}
	args, err := splitCommand(s)
	if err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("command is empty")
	}
	bin := path.Base(args[0])
	if !commandAllowlist[bin] {
		return nil, fmt.Errorf("command %q is not permitted in a read-only sandbox", bin)
	}
	for _, flag := range dangerousFlags[bin] {
		for _, a := range args[1:] {
			// Covers both "-delete" and "-delete=..." / "--output=file".
			if a == flag || strings.HasPrefix(a, flag+"=") {
				return nil, fmt.Errorf("%s flag %q is not permitted in a read-only sandbox", bin, flag)
			}
			// Reject bundled short dangerous flags (e.g. ls -laL, grep -Rn, grep -nf).
			// Skip find because find predicates are single-dash words (-name, -maxdepth).
			if bin != "find" && strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 2 && len(flag) == 2 && strings.HasPrefix(flag, "-") {
				if strings.IndexByte(a[1:], flag[1]) >= 0 {
					return nil, fmt.Errorf("%s flag bundle %q containing %q is not permitted in a read-only sandbox", bin, a, flag)
				}
			}
		}
	}

	validatePath := func(raw string) error {
		if strings.TrimSpace(raw) == "" {
			return fmt.Errorf("empty path argument is outside sandbox working tree")
		}
		cleanArg := path.Clean(strings.ReplaceAll(raw, "\\", "/"))
		if strings.HasPrefix(raw, "/") || cleanArg == ".." || strings.HasPrefix(cleanArg, "../") ||
			strings.HasPrefix(cleanArg, "~") || isSensitiveAgentFilePath(cleanArg) {
			return fmt.Errorf("path argument %q is outside sandbox working tree", raw)
		}
		if rootDir != "" && (bin != "git" || cleanArg != ".") {
			if bin == "git" {
				if _, pErr := pathguard.ResolvePath(rootDir, cleanArg); pErr != nil {
					return fmt.Errorf("path argument %q is outside sandbox working tree", raw)
				}
			}
			if err := validateArgPathWithinRoot(rootDir, cleanArg, raw); err != nil {
				return err
			}
		}
		return nil
	}

	isGrep := bin == "grep" || bin == "egrep" || bin == "fgrep" || bin == "rg"
	seenPattern := false
	gitSubcommand := ""
	for i := 1; i < len(args); i++ {
		a := args[i]
		if hasDangerousAttachedFlag(bin, a) {
			return nil, fmt.Errorf("flag %q is not permitted in a read-only sandbox", a)
		}
		if bin == "echo" || bin == "which" {
			continue
		}
		if bin == "git" && gitSubcommand == "" {
			if target, handled, err := extractGitDirFlagTarget(args, &i); handled {
				if err != nil {
					return nil, err
				}
				// Ensure -C, --git-dir, and --work-tree remain strictly inside rootDir (including symlinks).
				cleanTarget := path.Clean(strings.ReplaceAll(target, "\\", "/"))
				if strings.TrimSpace(target) == "" || strings.HasPrefix(target, "/") || cleanTarget == ".." ||
					strings.HasPrefix(cleanTarget, "../") || strings.HasPrefix(cleanTarget, "~") || isSensitiveAgentFilePath(cleanTarget) {
					return nil, fmt.Errorf("path argument %q is outside sandbox working tree", target)
				}
				if rootDir != "" {
					if err := validateArgPathWithinRoot(rootDir, cleanTarget, target); err != nil {
						return nil, err
					}
				}
				continue
			}
		}
		if strings.HasPrefix(a, "-") {
			if isGrep && (a == "-e" || a == "--regexp") {
				seenPattern = true
			}
			continue
		}
		if bin == "git" && gitSubcommand == "" {
			gitSubcommand = a
			continue
		}
		if isGrep && !seenPattern {
			// First non-flag token for grep/rg without -e is the regex pattern;
			// subsequent non-flag tokens are filesystem paths.
			seenPattern = true
			continue
		}
		if _, numErr := strconv.Atoi(a); numErr == nil {
			continue
		}
		if bin == "git" && strings.Contains(a, ":") {
			parts := strings.SplitN(a, ":", 2)
			if parts[1] != "" {
				if err := validatePath(parts[1]); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := validatePath(a); err != nil {
			return nil, err
		}
	}
	if bin == "git" {
		if gitSubcommand == "" {
			return nil, fmt.Errorf("git requires a subcommand")
		}
		allowed, listed := gitReadOnlySubcommands[gitSubcommand]
		if !listed || !allowed {
			return nil, fmt.Errorf("git %s is not permitted in a read-only sandbox", gitSubcommand)
		}
	}
	return args, nil
}

// validateArgPathWithinRoot verifies that cleanArg (and any existing intermediate path
// component beneath rootDir) resolves strictly inside rootDir without following escaping
// symlinks or resolving to a sensitive file.
func validateArgPathWithinRoot(rootDir, cleanArg, rawArg string) error {
	if cleanArg == "" || cleanArg == "." {
		return nil
	}
	if _, err := pathguard.ResolvePath(rootDir, cleanArg); err != nil {
		return fmt.Errorf("path argument %q escapes sandbox working tree: %w", rawArg, err)
	}
	parts := strings.Split(filepath.ToSlash(cleanArg), "/")
	prefix := ""
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		joined := filepath.Join(rootDir, prefix)
		info, lErr := os.Lstat(joined)
		if lErr != nil {
			continue
		}
		resolved, rErr := pathguard.ResolveExisting(rootDir, prefix)
		if rErr != nil {
			return fmt.Errorf("symlink or path %q escapes sandbox working tree", rawArg)
		}
		rel, relErr := filepath.Rel(rootDir, resolved)
		if relErr != nil || isSensitiveAgentFilePath(rel) {
			return fmt.Errorf("access to sensitive target %q prohibited", rawArg)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if _, statErr := os.Stat(joined); statErr != nil {
				return fmt.Errorf("broken or escaping symlink %q rejected", rawArg)
			}
		}
	}
	return nil
}
