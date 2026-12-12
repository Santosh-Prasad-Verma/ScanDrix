package configengine

import (
	"strings"

	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
)

// ReviewPathProfile defines path-scoped review overrides configured via `profiles:` in `.scandrix.yml`.
type ReviewPathProfile struct {
	Name        string   `json:"name" yaml:"name"`
	Paths       []string `json:"paths" yaml:"paths"`
	Strictness  string   `json:"strictness,omitempty" yaml:"strictness,omitempty"`
	Personas    []string `json:"personas,omitempty" yaml:"personas,omitempty"`
	Focus       []string `json:"focus,omitempty" yaml:"focus,omitempty"`
	Ignore      []string `json:"ignore,omitempty" yaml:"ignore,omitempty"`
	MaxComments *int     `json:"max_comments,omitempty" yaml:"max_comments,omitempty"`
}

// EffectivePathProfile holds the merged profile overrides for a single repository file path.
type EffectivePathProfile struct {
	MatchedNames []string
	Skipped      bool
	Strictness   string
	Personas     []string
	Focus        []string
	MaxComments  *int
}

// ResolvePathProfile evaluates matching path profiles in order, allowing later matching
// directory profiles to refine strictness, active personas, focus notes, or ignore exclusions.
func ResolvePathProfile(profiles []ReviewPathProfile, filePath string) EffectivePathProfile {
	cleanPath := strings.TrimPrefix(strings.TrimSpace(filePath), "./")
	cleanPath = strings.TrimPrefix(cleanPath, "/")
	if cleanPath == "" || len(profiles) == 0 {
		return EffectivePathProfile{}
	}

	var eff EffectivePathProfile
	personaSet := make(map[string]struct{})
	for _, prof := range profiles {
		if !profileMatchesPath(prof.Paths, cleanPath) {
			continue
		}
		if prof.Name != "" {
			eff.MatchedNames = append(eff.MatchedNames, prof.Name)
		}
		if profileMatchesPath(prof.Ignore, cleanPath) {
			eff.Skipped = true
		} else {
			// If a later more-specific profile matched without ignoring the file, unskip.
			eff.Skipped = false
		}
		if s := strings.ToUpper(strings.TrimSpace(prof.Strictness)); s != "" {
			eff.Strictness = s
		}
		if len(prof.Personas) > 0 {
			for _, p := range prof.Personas {
				norm := strings.ToUpper(strings.TrimSpace(p))
				if norm == "" {
					continue
				}
				if _, ok := personaSet[norm]; !ok {
					personaSet[norm] = struct{}{}
					eff.Personas = append(eff.Personas, norm)
				}
			}
		}
		for _, f := range prof.Focus {
			if tf := strings.TrimSpace(f); tf != "" {
				eff.Focus = append(eff.Focus, tf)
			}
		}
		if prof.MaxComments != nil && *prof.MaxComments >= 0 {
			val := *prof.MaxComments
			eff.MaxComments = &val
		}
	}
	return eff
}

func profileMatchesPath(globs []string, cleanPath string) bool {
	for _, g := range globs {
		pat := strings.TrimPrefix(strings.TrimSpace(g), "./")
		pat = strings.TrimPrefix(pat, "/")
		if pat == "" {
			continue
		}
		if pat == "*" || pat == "**" {
			return true
		}
		if utils.MatchDoublestarGlob(pat, cleanPath) {
			return true
		}
	}
	return false
}
