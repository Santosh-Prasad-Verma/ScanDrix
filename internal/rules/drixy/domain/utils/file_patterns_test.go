package utils

import "testing"

func TestIsIdeRuleSource_And_DoublestarMatching(t *testing.T) {
	shouldMatch := []string{
		".cursorrules",
		".cursor/rules/security.mdc",
		".cursor/rules/backend/auth.md",
		"apps/web/.cursor/rules/react.mdc",
		".github/copilot-instructions.md",
		".github/instructions/api.instructions.md",
		"services/billing/.github/instructions/pci/audit.instructions.md",
		"AGENTS.md",
		"packages/api/AGENTS.md",
		"CLAUDE.md",
		"packages/worker/CLAUDE.md",
		".agents.md",
		".agent.md",
		".agents/rules/go-errors.md",
		".claude/settings.json",
		".windsurfrules",
		".sourcegraph/security.rule.md",
		".opencode.json",
		".aider.conf.yml",
		".aiderignore",
		".scandrix/rules/no-raw-sql.md",
		".drixy/rules/tenant-rls.md",
		".drixy/rules.yaml",
		"rules/perf/cache.md",
		"docs/coding-standards/go.md",
	}

	for _, p := range shouldMatch {
		if !IsIdeRuleSource(p) {
			t.Errorf("expected IsIdeRuleSource(%q) == true", p)
		}
	}

	shouldNotMatch := []string{
		"",
		"src/main.go",
		"docs/fake-CLAUDE.md",
		"notes/myAGENTS.md",
		".cursor/rules/ignored.txt",
		"package.json",
	}

	for _, p := range shouldNotMatch {
		if IsIdeRuleSource(p) {
			t.Errorf("expected IsIdeRuleSource(%q) == false", p)
		}
	}
}

func TestExtractRepoSubdirAndScope_Monorepo(t *testing.T) {
	if got := ExtractRepoSubdirFromIdeSource("packages/billing/.cursor/rules/pci.mdc"); got != "packages/billing" {
		t.Fatalf("expected subdir packages/billing, got %q", got)
	}
	if got := ExtractRepoSubdirFromIdeSource("services/auth/.github/instructions/jwt.instructions.md"); got != "services/auth" {
		t.Fatalf("expected subdir services/auth, got %q", got)
	}
	if got := ValidateAndScopeIdeRulePath("**/*", "services/auth/CLAUDE.md"); got != "services/auth/**/*" {
		t.Fatalf("expected scoped subtree services/auth/**/*, got %q", got)
	}
	if !FileMatchesRulePath("services/auth/handlers/login.go", "services/auth/**/*.go") {
		t.Fatal("expected FileMatchesRulePath to support multi-level doublestar globs")
	}
	if FileMatchesRulePath("services/billing/invoice.go", "services/auth/**/*.go") {
		t.Fatal("expected FileMatchesRulePath to isolate disjoint subtree")
	}
}
