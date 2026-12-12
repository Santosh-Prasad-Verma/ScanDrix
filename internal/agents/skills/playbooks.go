// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/pathguard"
)

var playbookAliases = map[string]string{
	"idor":                                "scandrix-playbook-idor",
	"bola":                                "scandrix-playbook-idor",
	"ssrf":                                "scandrix-playbook-ssrf",
	"sqli":                                "scandrix-playbook-sqli",
	"sql_injection":                       "scandrix-playbook-sqli",
	"sql-injection":                       "scandrix-playbook-sqli",
	"bfla":                                "scandrix-playbook-bfla",
	"broken_function_level_authorization": "scandrix-playbook-bfla",
	"broken-function-level-authorization": "scandrix-playbook-bfla",
	"race":                                "scandrix-playbook-race",
	"race_conditions":                     "scandrix-playbook-race",
	"race-conditions":                     "scandrix-playbook-race",
	"cmdi":                                "scandrix-playbook-cmdi",
	"argument_injection":                  "scandrix-playbook-cmdi",
	"argument-injection":                  "scandrix-playbook-cmdi",
	"smuggling":                           "scandrix-playbook-smuggling",
	"http_request_smuggling":              "scandrix-playbook-smuggling",
	"http-request-smuggling":              "scandrix-playbook-smuggling",
	"prompt_injection":                    "scandrix-playbook-prompt-injection",
	"llm_prompt_injection":                "scandrix-playbook-prompt-injection",
	"prompt-injection":                    "scandrix-playbook-prompt-injection",
	"sast":                                "scandrix-playbook-sast",
	"source_aware_sast":                   "scandrix-playbook-sast",
	"source-aware-sast":                   "scandrix-playbook-sast",
}

type playbookPathRule struct {
	skill    string
	keywords []string
}

var pathPlaybookRules = []playbookPathRule{
	{
		skill:    "scandrix-playbook-idor",
		keywords: []string{"controller", "handler", "tenant", "workspace", "repository", "user", "account", "member", "team", "org", "issue", "review"},
	},
	{
		skill:    "scandrix-playbook-bfla",
		keywords: []string{"auth", "rbac", "admin", "role", "permission", "sso", "saml", "oidc", "oauth", "webhook", "billing", "license"},
	},
	{
		skill:    "scandrix-playbook-ssrf",
		keywords: []string{"proxy", "fetch", "webhook", "client", "netguard", "avatar", "upload", "integration", "http", "url", "slack", "discord", "zoho"},
	},
	{
		skill:    "scandrix-playbook-sqli",
		keywords: []string{"database", "sql", "migration", "query", "store", "repo", "repository", "warehouse", "postgres", "pgx", "analytics"},
	},
	{
		skill:    "scandrix-playbook-race",
		keywords: []string{"worker", "queue", "billing", "credit", "quota", "limiter", "lock", "webhook", "idempoten", "trial", "lease", "cache"},
	},
	{
		skill:    "scandrix-playbook-cmdi",
		keywords: []string{"exec", "sandbox", "runner", "cmd/", "git", "cli", "process", "shell", "command", "e2b", "docker"},
	},
	{
		skill:    "scandrix-playbook-smuggling",
		keywords: []string{"middleware", "router", "gateway", "ingress", "proxy", "nginx", "envoy", "header", "webhook"},
	},
	{
		skill:    "scandrix-playbook-prompt-injection",
		keywords: []string{"llm", "agent", "prompt", "mcp", "skill", "chat", "rag", "orchestrator", "guard", "specialist"},
	},
}

var (
	resolvedSkillsDirOnce sync.Once
	cachedSkillsDir       string
)

// ResolveSkillsDir locates the skills root directory from explicit config, env,
// working directory, or ancestor directories (supporting test runs inside subpackages).
func ResolveSkillsDir(explicitDir string) string {
	if s := strings.TrimSpace(explicitDir); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("SCANDRIX_SKILLS_DIR")); s != "" {
		return s
	}
	resolvedSkillsDirOnce.Do(func() {
		if info, err := os.Stat("skills"); err == nil && info.IsDir() {
			cachedSkillsDir = "skills"
			return
		}
		dir, err := os.Getwd()
		if err == nil {
			for i := 0; i < 6; i++ {
				cand := filepath.Join(dir, "skills")
				if _, sErr := os.Stat(filepath.Join(cand, "scandrix-security-core", "SKILL.md")); sErr == nil {
					cachedSkillsDir = cand
					return
				}
				parent := filepath.Dir(dir)
				if parent == dir {
					break
				}
				dir = parent
			}
		}
		for _, containerDir := range []string{"/app/skills", "/workspace/skills"} {
			if _, sErr := os.Stat(filepath.Join(containerDir, "scandrix-security-core", "SKILL.md")); sErr == nil {
				cachedSkillsDir = containerDir
				return
			}
		}
		cachedSkillsDir = "skills"
	})
	return cachedSkillsDir
}

// CanonicalSkillName normalizes a requested skill or alias, rejecting traversal attempts.
func CanonicalSkillName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") || trimmed == "." {
		return "", fmt.Errorf("invalid skill name %q", raw)
	}
	lower := strings.ToLower(trimmed)
	if mapped, ok := playbookAliases[lower]; ok {
		return mapped, nil
	}
	return trimmed, nil
}

// ResolveSafeSkill loads a named skill from skillsDir or BundledSkillsCatalog and
// validates its manifest against security safety rules.
func ResolveSafeSkill(skillsDir, name string) (*SkillManifest, error) {
	canonical, err := CanonicalSkillName(name)
	if err != nil {
		return nil, err
	}

	baseDir := ResolveSkillsDir(skillsDir)
	if dir, rErr := pathguard.Resolve(baseDir, canonical); rErr == nil {
		skillFile := filepath.Join(dir, "SKILL.md")
		if _, statErr := os.Stat(skillFile); statErr == nil {
			m, loadErr := LoadSkillFromFile(skillFile)
			if loadErr != nil {
				return nil, loadErr
			}
			if m.Name == "" {
				m.Name = canonical
			}
			if sErr := ValidateSkillManifestSafety(m); sErr != nil {
				return nil, sErr
			}
			return m, nil
		}
	}

	for _, b := range BundledSkillsCatalog() {
		if strings.EqualFold(b.Name, canonical) || strings.EqualFold(b.Name, strings.TrimSpace(name)) {
			m, parseErr := ParseSkillManifest(b.Content)
			if parseErr != nil {
				m = &SkillManifest{
					Name:         b.Name,
					Description:  b.Description,
					Instructions: b.Content,
				}
			}
			if m.Name == "" {
				m.Name = b.Name
			}
			if m.Description == "" {
				m.Description = b.Description
			}
			if sErr := ValidateSkillManifestSafety(m); sErr != nil {
				return nil, sErr
			}
			return m, nil
		}
	}

	return nil, fmt.Errorf("skill %q not found", canonical)
}

// ListAvailableSkills returns a sorted list of safe skills available on disk and in the bundled catalog.
func ListAvailableSkills(skillsDir string) []string {
	seen := make(map[string]struct{})
	baseDir := ResolveSkillsDir(skillsDir)
	if entries, err := os.ReadDir(baseDir); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			skillPath := filepath.Join(baseDir, e.Name(), "SKILL.md")
			if m, loadErr := LoadSkillFromFile(skillPath); loadErr == nil && m != nil {
				if ValidateSkillManifestSafety(m) == nil {
					seen[m.Name] = struct{}{}
				}
			}
		}
	}
	for _, b := range BundledSkillsCatalog() {
		if m, err := ResolveSafeSkill(baseDir, b.Name); err == nil && m != nil {
			seen[m.Name] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// SelectPlaybookNamesForPaths returns prioritized security playbook skill names
// matched to attack-surface signals present in the supplied file paths.
func SelectPlaybookNamesForPaths(paths []string, includeSAST bool) []string {
	counts := make(map[string]int)
	for _, p := range paths {
		lower := strings.ToLower(p)
		for _, rule := range pathPlaybookRules {
			for _, kw := range rule.keywords {
				if strings.Contains(lower, kw) {
					counts[rule.skill]++
					break
				}
			}
		}
	}

	type scored struct {
		name  string
		score int
	}
	var ranked []scored
	for name, cnt := range counts {
		ranked = append(ranked, scored{name: name, score: cnt})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		return ranked[i].name < ranked[j].name
	})

	out := make([]string, 0, len(ranked)+1)
	if includeSAST {
		out = append(out, "scandrix-playbook-sast")
	}
	for _, item := range ranked {
		if item.name == "scandrix-playbook-sast" && includeSAST {
			continue
		}
		out = append(out, item.name)
	}
	return out
}

// FormatPlaybookGuidance renders a bounded prompt section containing safe playbooks
// selected for a Deep Scan or specialist review pass.
func FormatPlaybookGuidance(skillsDir string, names []string, maxSkills, maxTotalChars int) string {
	if maxSkills <= 0 {
		maxSkills = 4
	}
	if maxTotalChars <= 0 {
		maxTotalChars = 6000
	}

	var sb strings.Builder
	seen := make(map[string]bool)
	loaded := 0
	for _, name := range names {
		if loaded >= maxSkills {
			break
		}
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true

		m, err := ResolveSafeSkill(skillsDir, name)
		if err != nil || m == nil {
			continue
		}
		inst := strings.TrimSpace(m.Instructions)
		if len(inst) > 1500 {
			inst = inst[:1500] + "\n... [truncated]"
		}
		section := fmt.Sprintf("### Playbook: %s\n%s\n\n", m.Name, inst)
		if sb.Len()+len(section) > maxTotalChars {
			break
		}
		sb.WriteString(section)
		loaded++
	}
	return strings.TrimSpace(sb.String())
}
