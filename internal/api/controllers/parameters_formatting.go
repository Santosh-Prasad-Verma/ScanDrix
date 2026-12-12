package controllers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"sort"
	"strings"

	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

func defaultCustomMessagesMap() map[string]any {
	return map[string]any{
		"startReviewMessage": map[string]any{
			"content": "",
			"status":  "inactive",
		},
		"endReviewMessage": map[string]any{
			"content": "",
			"status":  "inactive",
		},
		"errorReviewMessage": map[string]any{
			"content": "",
			"status":  "inactive",
		},
		"globalSettings": map[string]any{
			"hideComments":         false,
			"suggestionCopyPrompt": false,
		},
	}
}

func defaultCodeReviewBaseMap() map[string]any {
	return map[string]any{
		"ignorePaths":  []string{"vendor/**", "node_modules/**", "*.min.js", "*.lock"},
		"baseBranches": []string{"main", "master", "develop"},
		"reviewOptions": map[string]any{
			"bug":             true,
			"security":        true,
			"performance":     true,
			"maintainability": true,
			"style":           false,
			"business_logic":  false,
		},
		"ignoredTitleKeywords":  []string{"[WIP]", "WIP:", "[DRAFT]"},
		"automatedReviewActive": true,
		"reviewMode":            "balanced",
		"riskAssessmentActive":  false,
		"riskCriteria":          []any{},
		"riskReviewRouting": map[string]any{
			"noRisk":    "balanced",
			"riskFound": "heavy",
		},
		"showStatusFeedback": true,
		"reviewCadence": map[string]any{
			"type": "automatic",
		},
		"summary": map[string]any{
			"generatePRSummary":               true,
			"behaviourForExistingDescription": "replace",
			"customInstructions":              "",
			"behaviourForNewCommits":          "none",
		},
		"suggestionControl": map[string]any{
			"groupingMode":             "full",
			"limitationType":           "pr",
			"maxSuggestions":           15,
			"severityLevelFilter":      "low",
			"applyFiltersToDrixyRules": true,
		},
		"pullRequestApprovalActive":                 false,
		"approvalPolicies":                          []any{},
		"approvalLabels":                            []string{},
		"approvalAuthors":                           []string{},
		"approvalRiskActive":                        false,
		"approvalRiskInstructions":                  "",
		"approvalSensitivePaths":                    []string{},
		"scandrixConfigFileOverridesWebPreferences": true,
		"isRequestChangesActive":                    false,
		"drixyRulesGeneratorEnabled":                false,
		"drixyRulesAutoPauseEnabled":                false,
		"drixyLearningExcludedReviewers":            []string{},
		"drixyKnowledgeApproval": map[string]any{
			"enabled": false,
		},
		"runOnDraft": false,
		"deterministicEvidence": map[string]any{
			"ciChecks": false,
			"tools": map[string]any{
				"secrets":      false,
				"dependencies": false,
			},
		},
		"businessLogic": map[string]any{
			"taskSource":       "",
			"taskSourceTool":   "",
			"taskIdPattern":    "",
			"criteriaLocation": "auto",
			"criteriaHeading":  "",
			"criteriaField":    "",
			"teamGuidance":     "",
			"commentWhenMet":   false,
			"recheckOn":        "failing",
			"requireTask":      false,
		},
		"codeReviewVersion":            "v2",
		"ideRulesSyncEnabled":          true,
		"repoInstructionsEnabled":      true,
		"customAgents":                 []any{},
		"knowledge":                    []any{},
		"enableCommittableSuggestions": true,
		"byokModelId":                  "",
		"linkedRepositories":           []any{},
		"v2PromptOverrides": map[string]any{
			"categories": map[string]any{
				"descriptions": map[string]any{
					"bug":         "",
					"performance": "",
					"security":    "",
				},
			},
			"severity": map[string]any{
				"flags": map[string]any{
					"critical": "",
					"high":     "",
					"medium":   "",
					"low":      "",
				},
			},
			"level": map[string]any{
				"critical": "",
				"issue":    "",
				"warning":  "",
			},
			"generation": map[string]any{
				"main": "",
			},
		},
	}
}

func defaultCodeReviewConfigMap() map[string]any {
	out := defaultCodeReviewBaseMap()
	out["customMessages"] = defaultCustomMessagesMap()
	return out
}

func unwrapLanguageConfigValue(val any) string {
	switch v := val.(type) {
	case json.RawMessage:
		var parsed any
		if json.Unmarshal(v, &parsed) == nil && parsed != nil {
			return unwrapLanguageConfigValue(parsed)
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			return trimmed
		}
	case map[string]any:
		if lang, ok := v["language"].(string); ok && strings.TrimSpace(lang) != "" {
			return strings.TrimSpace(lang)
		}
	}
	return "en-US"
}

func resolveMergedConfigCascade(layers []configLayer) map[string]any {
	keySet := make(map[string]struct{})
	for _, layer := range layers {
		for k := range layer.data {
			if k == "customMessages" {
				continue
			}
			keySet[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, len(keys))
	for _, k := range keys {
		hasMap := false
		hasScalar := false
		for _, layer := range layers {
			v, exists := layer.data[k]
			if !exists || v == nil {
				continue
			}
			if _, isMap := v.(map[string]any); isMap {
				hasMap = true
			} else {
				hasScalar = true
			}
		}
		if hasMap && !hasScalar {
			subLayers := make([]configLayer, len(layers))
			for i, layer := range layers {
				subMap, _ := layer.data[k].(map[string]any)
				subLayers[i] = configLayer{level: layer.level, data: subMap}
			}
			out[k] = resolveMergedConfigCascade(subLayers)
			continue
		}
		var effective any
		for _, layer := range layers {
			if v, exists := layer.data[k]; exists && v != nil {
				effective = v
			}
		}
		out[k] = effective
	}
	return out
}

func buildUnformattedGlobalCodeReviewConfig(
	globalRaw []byte,
	trackedRepos []database.TrackedCodeReviewConfig,
	fallbackRepos []models.TrackedRepository,
) map[string]any {
	defaults := defaultCodeReviewBaseMap()
	globalMap := decodeJSONObject(globalRaw)

	globalConfigs := resolveMergedConfigCascade([]configLayer{
		{level: "default", data: defaults},
		{level: "global", data: globalMap},
	})

	reposInput := trackedRepos
	if len(reposInput) == 0 && len(fallbackRepos) > 0 {
		reposInput = make([]database.TrackedCodeReviewConfig, 0, len(fallbackRepos))
		for _, r := range fallbackRepos {
			reposInput = append(reposInput, database.TrackedCodeReviewConfig{
				RepositoryID:  r.ID,
				NamespacePath: r.NamespacePath,
				IsActive:      r.IsActive,
				IsTracked:     true,
			})
		}
	}

	unformattedRepos := make([]map[string]any, 0, len(reposInput))
	for _, repo := range reposInput {
		repoMap := decodeJSONObject(repo.CodeReviewConfigRaw)
		repoConfigs := resolveMergedConfigCascade([]configLayer{
			{level: "default", data: defaults},
			{level: "global", data: globalMap},
			{level: "repository", data: repoMap},
		})
		dirCfgMap := map[string]json.RawMessage{}
		if len(repo.DirectoryConfigsRaw) > 2 {
			_ = json.Unmarshal(repo.DirectoryConfigsRaw, &dirCfgMap)
		}
		dirs := make([]map[string]any, 0, len(repo.DirectoryScopes))
		for _, dirScope := range repo.DirectoryScopes {
			dirMap := decodeJSONObject(dirCfgMap[dirScope.ID])
			dirConfigs := resolveMergedConfigCascade([]configLayer{
				{level: "default", data: defaults},
				{level: "global", data: globalMap},
				{level: "repository", data: repoMap},
				{level: "directory", data: dirMap},
			})
			folders := make([]map[string]any, 0, len(dirScope.Paths))
			dirName := dirScope.ID
			for idx, p := range dirScope.Paths {
				cleaned := strings.TrimSpace(p)
				baseName := path.Base(strings.TrimSuffix(cleaned, "/"))
				if baseName == "." || baseName == "/" || baseName == "" {
					baseName = cleaned
				}
				if idx == 0 && baseName != "" {
					dirName = baseName
				}
				folders = append(folders, map[string]any{
					"id":   dirScope.ID,
					"name": baseName,
					"path": cleaned,
				})
			}
			dirs = append(dirs, map[string]any{
				"id":         dirScope.ID,
				"name":       dirName,
				"isSelected": true,
				"folders":    folders,
				"configs":    dirConfigs,
			})
		}
		repoName := repo.NamespacePath
		if repoName == "" {
			repoName = repo.RepositoryID.String()
		}
		unformattedRepos = append(unformattedRepos, map[string]any{
			"id":          repo.RepositoryID.String(),
			"name":        repoName,
			"isSelected":  (repo.IsActive && repo.IsTracked) || len(repoMap) > 0 || len(dirs) > 0,
			"configs":     repoConfigs,
			"directories": dirs,
		})
	}

	return map[string]any{
		"id":           "global",
		"name":         "Global",
		"isSelected":   true,
		"configs":      globalConfigs,
		"repositories": unformattedRepos,
	}
}

type configLayer struct {
	level string
	data  map[string]any
}

func decodeJSONObject(raw []byte) map[string]any {
	if len(raw) <= 2 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func formatConfigObjectCascade(layers []configLayer) map[string]any {
	// Union all keys present in any layer in deterministic sorted order.
	keySet := make(map[string]struct{})
	for _, layer := range layers {
		for k := range layer.data {
			// customMessages belongs to default-code-review-parameter / PR messages endpoint, not FormattedCodeReviewConfig.
			if k == "customMessages" {
				continue
			}
			keySet[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make(map[string]any, len(keys))
	for _, k := range keys {
		out[k] = formatKeyAcrossCascade(k, layers)
	}
	return out
}

func formatKeyAcrossCascade(key string, layers []configLayer) any {
	hasMap := false
	hasScalar := false
	for _, layer := range layers {
		v, exists := layer.data[key]
		if !exists || v == nil {
			continue
		}
		if _, isMap := v.(map[string]any); isMap {
			hasMap = true
		} else {
			hasScalar = true
		}
	}

	if hasMap && !hasScalar {
		subLayers := make([]configLayer, len(layers))
		for i, layer := range layers {
			subMap, _ := layer.data[key].(map[string]any)
			subLayers[i] = configLayer{level: layer.level, data: subMap}
		}
		return formatConfigObjectCascade(subLayers)
	}

	// Leaf resolution across ordered layers (default -> global -> repository -> directory).
	var (
		hasParent   bool
		parentVal   any
		parentLevel string
		hasCurrent  bool
		currVal     any
		currLevel   string
	)

	lastIdx := len(layers) - 1
	for i, layer := range layers {
		v, exists := layer.data[key]
		if !exists || v == nil {
			continue
		}
		if i == lastIdx {
			hasCurrent = true
			currVal = v
			currLevel = layer.level
		} else {
			hasParent = true
			parentVal = v
			parentLevel = layer.level
			hasCurrent = true
			currVal = v
			currLevel = layer.level
		}
	}

	if !hasCurrent {
		return map[string]any{
			"value": nil,
			"level": "default",
		}
	}

	prop := map[string]any{
		"value": currVal,
		"level": currLevel,
	}
	if currLevel == layers[lastIdx].level && hasParent && parentLevel != currLevel {
		prop["overriddenValue"] = parentVal
		prop["overriddenLevel"] = parentLevel
	}
	return prop
}

func effectiveBoolProp(formatted map[string]any, key string) bool {
	prop, ok := formatted[key].(map[string]any)
	if !ok {
		return false
	}
	val, _ := prop["value"].(bool)
	return val
}

func buildFormattedGlobalCodeReviewConfig(
	globalRaw []byte,
	trackedRepos []database.TrackedCodeReviewConfig,
	fallbackRepos []models.TrackedRepository,
) map[string]any {
	defaults := defaultCodeReviewBaseMap()
	globalMap := decodeJSONObject(globalRaw)

	globalLayers := []configLayer{
		{level: "default", data: defaults},
		{level: "global", data: globalMap},
	}
	globalConfigs := formatConfigObjectCascade(globalLayers)
	globalConfigs["showToggleCodeReviewVersion"] = true

	// Build unified repo list from TrackedCodeReviewConfigs or legacy fallback list.
	reposInput := trackedRepos
	if len(reposInput) == 0 && len(fallbackRepos) > 0 {
		reposInput = make([]database.TrackedCodeReviewConfig, 0, len(fallbackRepos))
		for _, r := range fallbackRepos {
			reposInput = append(reposInput, database.TrackedCodeReviewConfig{
				RepositoryID:  r.ID,
				NamespacePath: r.NamespacePath,
				IsActive:      r.IsActive,
				IsTracked:     true,
			})
		}
	}

	formattedRepos := make([]map[string]any, 0, len(reposInput))
	for _, repo := range reposInput {
		repoMap := decodeJSONObject(repo.CodeReviewConfigRaw)
		repoLayers := []configLayer{
			{level: "default", data: defaults},
			{level: "global", data: globalMap},
			{level: "repository", data: repoMap},
		}
		repoConfigs := formatConfigObjectCascade(repoLayers)

		dirCfgMap := map[string]json.RawMessage{}
		if len(repo.DirectoryConfigsRaw) > 2 {
			_ = json.Unmarshal(repo.DirectoryConfigsRaw, &dirCfgMap)
		}

		formattedDirs := make([]map[string]any, 0, len(repo.DirectoryScopes))
		for _, dirScope := range repo.DirectoryScopes {
			dirMap := decodeJSONObject(dirCfgMap[dirScope.ID])
			dirLayers := []configLayer{
				{level: "default", data: defaults},
				{level: "global", data: globalMap},
				{level: "repository", data: repoMap},
				{level: "directory", data: dirMap},
			}
			dirConfigs := formatConfigObjectCascade(dirLayers)

			folders := make([]map[string]any, 0, len(dirScope.Paths))
			dirName := dirScope.ID
			for idx, p := range dirScope.Paths {
				cleaned := strings.TrimSpace(p)
				baseName := path.Base(strings.TrimSuffix(cleaned, "/"))
				if baseName == "." || baseName == "/" || baseName == "" {
					baseName = cleaned
				}
				if idx == 0 && baseName != "" {
					dirName = baseName
				}
				folders = append(folders, map[string]any{
					"id":   dirScope.ID,
					"name": baseName,
					"path": cleaned,
				})
			}

			dirEntry := map[string]any{
				"id":                   dirScope.ID,
				"name":                 dirName,
				"isSelected":           true,
				"folders":              folders,
				"configs":              dirConfigs,
				"customAgentsRevision": formattedConfigRevision(dirConfigs, "customAgents"),
				"knowledgeRevision":    formattedConfigRevision(dirConfigs, "knowledge"),
			}
			if !effectiveBoolProp(dirConfigs, "scandrixConfigFileOverridesWebPreferences") {
				dirEntry["scandrixConfigFile"] = map[string]any{"status": "disabled"}
			}
			formattedDirs = append(formattedDirs, dirEntry)
		}

		repoName := repo.NamespacePath
		if repoName == "" {
			repoName = repo.RepositoryID.String()
		}
		repoEntry := map[string]any{
			"id":                   repo.RepositoryID.String(),
			"name":                 repoName,
			"isSelected":           (repo.IsActive && repo.IsTracked) || len(repoMap) > 0 || len(formattedDirs) > 0,
			"configs":              repoConfigs,
			"directories":          formattedDirs,
			"customAgentsRevision": formattedConfigRevision(repoConfigs, "customAgents"),
			"knowledgeRevision":    formattedConfigRevision(repoConfigs, "knowledge"),
		}
		if !effectiveBoolProp(repoConfigs, "scandrixConfigFileOverridesWebPreferences") {
			repoEntry["scandrixConfigFile"] = map[string]any{"status": "disabled"}
		}
		formattedRepos = append(formattedRepos, repoEntry)
	}

	return map[string]any{
		"id":                   "global",
		"name":                 "Global",
		"isSelected":           true,
		"configs":              globalConfigs,
		"repositories":         formattedRepos,
		"customAgentsRevision": formattedConfigRevision(globalConfigs, "customAgents"),
		"knowledgeRevision":    formattedConfigRevision(globalConfigs, "knowledge"),
	}
}

func formattedConfigRevision(formatted map[string]any, key string) string {
	var val any = []any{}
	if prop, ok := formatted[key].(map[string]any); ok && prop["value"] != nil {
		val = prop["value"]
	}
	encoded, err := json.Marshal(val)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func findLevelRevisions(formatted map[string]any, repoRef, dirRef string) (string, string) {
	str := func(m map[string]any, k string) string {
		v, _ := m[k].(string)
		return v
	}
	r := strings.TrimSpace(repoRef)
	d := strings.TrimSpace(dirRef)
	if r == "" || strings.EqualFold(r, "global") {
		return str(formatted, "customAgentsRevision"), str(formatted, "knowledgeRevision")
	}
	repos, _ := formatted["repositories"].([]map[string]any)
	for _, repo := range repos {
		if strings.EqualFold(str(repo, "id"), r) || strings.EqualFold(str(repo, "name"), r) {
			if d == "" {
				return str(repo, "customAgentsRevision"), str(repo, "knowledgeRevision")
			}
			dirs, _ := repo["directories"].([]map[string]any)
			for _, dir := range dirs {
				if strings.EqualFold(str(dir, "id"), d) || strings.EqualFold(str(dir, "name"), d) {
					return str(dir, "customAgentsRevision"), str(dir, "knowledgeRevision")
				}
			}
		}
	}
	return "", ""
}
