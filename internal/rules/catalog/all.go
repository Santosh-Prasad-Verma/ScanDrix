package catalog

import (
	"strings"
	"sync"

	"github.com/google/uuid"
)

var (
	catalogMetaOnce sync.Once
	catalogMetaByID map[uuid.UUID]RuleDefinition
)

func getCatalogMetaByID() map[uuid.UUID]RuleDefinition {
	catalogMetaOnce.Do(func() {
		all := GetAllCatalogRules()
		m := make(map[uuid.UUID]RuleDefinition, len(all))
		for _, r := range all {
			m[r.ID] = r
		}
		catalogMetaByID = m
	})
	return catalogMetaByID
}

// RuleMatchesStrings reports whether the catalog rule with the given ID
// requires quoted string literal contents to remain intact during matching.
func RuleMatchesStrings(id uuid.UUID) bool {
	if r, ok := getCatalogMetaByID()[id]; ok {
		return r.MatchStrings
	}
	return false
}

// RuleCodeByID returns the canonical rule code (e.g. "GOLANG-SHELL-COMMAND-INJECTION")
// for a built-in catalog rule UUID, or empty string if unknown.
func RuleCodeByID(id uuid.UUID) string {
	if r, ok := getCatalogMetaByID()[id]; ok {
		return r.Code
	}
	return ""
}

// GetAllCatalogRules returns all 110+ comprehensive out-of-the-box rule definitions.
func GetAllCatalogRules() []RuleDefinition {
	var all []RuleDefinition
	all = append(all, GetOWASPRules()...)
	all = append(all, GetDockerRules()...)
	all = append(all, GetCloudRules()...)
	all = append(all, GetGolangRules()...)
	all = append(all, GetPythonRules()...)
	all = append(all, GetTypeScriptRules()...)
	all = append(all, GetJavaRules()...)
	all = append(all, GetCPPRules()...)
	return all
}

// GetRulesByLanguage filters rules applicable to a specific programming language.
func GetRulesByLanguage(lang string) []RuleDefinition {
	upper := strings.ToUpper(strings.TrimSpace(lang))
	var matched []RuleDefinition
	for _, r := range GetAllCatalogRules() {
		if r.Language == "ALL" || r.Language == upper {
			matched = append(matched, r)
		}
	}
	return matched
}

// GetRulesByCategory filters rules by vulnerability category.
func GetRulesByCategory(category string) []RuleDefinition {
	upper := strings.ToUpper(strings.TrimSpace(category))
	var matched []RuleDefinition
	for _, r := range GetAllCatalogRules() {
		if strings.ToUpper(r.Category) == upper {
			matched = append(matched, r)
		}
	}
	return matched
}
