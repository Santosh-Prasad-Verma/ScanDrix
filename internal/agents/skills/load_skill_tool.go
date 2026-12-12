// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package skills

import (
	"fmt"
	"strings"
	"sync"

	"github.com/scandrix/backend/internal/agentharness/contracts"
)

const (
	// LoadSkillToolName is the canonical agent tool name for on-demand playbook loading.
	LoadSkillToolName = "loadSkill"
	// MaxLoadSkillBatch bounds how many skills may be requested in one tool invocation.
	MaxLoadSkillBatch = 5
	// DefaultMaxLoadSkillPerRun caps unique playbooks loaded in one agent run to prevent prompt bloat.
	DefaultMaxLoadSkillPerRun = 10
)

// LoadSkillToolOptions configures on-demand skill loading inside agent tool registries.
type LoadSkillToolOptions struct {
	SkillsDir string
	MaxPerRun int
}

type loadSkillTool struct {
	skillsDir string
	maxPerRun int

	mu     sync.Mutex
	loaded map[string]bool
}

// NewLoadSkillTool builds a read-only on-demand vulnerability/review skill loader tool.
func NewLoadSkillTool(opts LoadSkillToolOptions) contracts.AgentTool {
	maxRun := opts.MaxPerRun
	if maxRun <= 0 {
		maxRun = DefaultMaxLoadSkillPerRun
	}
	return &loadSkillTool{
		skillsDir: opts.SkillsDir,
		maxPerRun: maxRun,
		loaded:    make(map[string]bool),
	}
}

func (t *loadSkillTool) Name() string {
	return LoadSkillToolName
}

func (t *loadSkillTool) Description() string {
	return "Load one or more security or review playbooks inline by name (max 5 per call) when inspecting specialized attack surfaces such as IDOR, SSRF, SQLi, BFLA, race conditions, command injection, HTTP smuggling, or prompt injection."
}

func (t *loadSkillTool) InputSchema() contracts.JSONSchema {
	return contracts.JSONSchema{
		Type: "object",
		Properties: map[string]contracts.JSONSchema{
			"skills": {
				Type:        "array",
				Description: "Skill/playbook names to load (e.g. [\"scandrix-playbook-ssrf\", \"idor\"], max 5).",
				Items:       &contracts.JSONSchema{Type: "string"},
			},
		},
		Required: []string{"skills"},
	}
}

func (t *loadSkillTool) Strict() bool {
	return false
}

func (t *loadSkillTool) Execute(_ contracts.ToolContext, input any) (contracts.ToolResult, error) {
	requested := extractSkillList(input)
	if len(requested) == 0 {
		return contracts.ToolResult{
			Output:  fmt.Sprintf("loadSkill: skills array must be non-empty. Available skills: %s", strings.Join(ListAvailableSkills(t.skillsDir), ", ")),
			IsError: true,
		}, nil
	}
	if len(requested) > MaxLoadSkillBatch {
		return contracts.ToolResult{
			Output:  fmt.Sprintf("loadSkill: requested %d skills, maximum %d per call.", len(requested), MaxLoadSkillBatch),
			IsError: true,
		}, nil
	}

	var sections []string
	var errorsList []string

	t.mu.Lock()
	defer t.mu.Unlock()

	for _, raw := range requested {
		m, err := ResolveSafeSkill(t.skillsDir, raw)
		if err != nil {
			errorsList = append(errorsList, err.Error())
			continue
		}
		key := strings.ToLower(m.Name)
		if !t.loaded[key] {
			if len(t.loaded) >= t.maxPerRun {
				errorsList = append(errorsList, fmt.Sprintf("per-run skill load cap (%d) reached before loading %q", t.maxPerRun, m.Name))
				continue
			}
			t.loaded[key] = true
		}
		sections = append(sections, fmt.Sprintf("## Skill: %s\n\n%s", m.Name, m.Instructions))
	}

	if len(sections) == 0 {
		avail := ListAvailableSkills(t.skillsDir)
		hint := ""
		if len(avail) > 0 {
			hint = "\nAvailable skills: " + strings.Join(avail, ", ")
		}
		return contracts.ToolResult{
			Output:  "loadSkill failed: " + strings.Join(errorsList, "; ") + hint,
			IsError: true,
		}, nil
	}

	out := strings.Join(sections, "\n\n---\n\n")
	if len(errorsList) > 0 {
		out += "\n\n[Warnings: " + strings.Join(errorsList, "; ") + "]"
	}
	return contracts.ToolResult{Output: out}, nil
}

func extractSkillList(input any) []string {
	inputMap, ok := input.(map[string]any)
	if !ok {
		return nil
	}
	rawVal, exists := inputMap["skills"]
	if !exists || rawVal == nil {
		return nil
	}

	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || seen[strings.ToLower(trimmed)] {
			return
		}
		seen[strings.ToLower(trimmed)] = true
		out = append(out, trimmed)
	}

	switch v := rawVal.(type) {
	case []string:
		for _, item := range v {
			add(item)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	case string:
		for _, part := range strings.Split(v, ",") {
			add(part)
		}
	}
	return out
}
