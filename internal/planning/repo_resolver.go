package planning

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

const (
	// PredictionConfidenceThreshold is the strict minimum score required to auto-select a repo.
	PredictionConfidenceThreshold = 0.70
	// PredictionMarginThreshold prevents auto-selecting when two repos score nearly identically.
	PredictionMarginThreshold = 0.15
)

var (
	explicitRepoDirectiveRe = regexp.MustCompile(`(?im)^\s*repository\s*:\s*([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*)\s*$`)
	repoURLRe               = regexp.MustCompile(`(?i)https?://[^\s/]+/(?:[^/\s]+/[^/\s]+/_git/([A-Za-z0-9_.-]+)|([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)(?:\.git)?)`)
)

// ResolveRepository executes the 3-step deterministic Repository Resolver:
// Step 1: Explicit `repository: <name>` directive or repository URL in prompt/description.
// Step 2: Weighted lexical/vector prediction over org repository slugs, descriptions, and issue terms.
// Step 3: Pause with `needs_disambiguation` and candidate list when confidence or margin is insufficient.
func ResolveRepository(prompt string, repos []RepoCandidate) RepoResolutionResult {
	if len(repos) == 0 {
		return RepoResolutionResult{
			Resolved:             false,
			Tier:                 "failed",
			Candidates:           []RepoCandidate{},
			DisambiguationPrompt: "No tracked repositories exist in this workspace. Connect a repository first.",
		}
	}

	// Step 1a: Explicit `repository: <name>`
	if m := explicitRepoDirectiveRe.FindStringSubmatch(prompt); len(m) >= 2 {
		target := strings.ToLower(strings.TrimSpace(m[1]))
		for i := range repos {
			ns := strings.ToLower(repos[i].NamespacePath)
			short := ns
			if slash := strings.LastIndexByte(ns, '/'); slash >= 0 {
				short = ns[slash+1:]
			}
			if ns == target || short == target {
				id := repos[i].RepositoryID
				repos[i].Score = 1.0
				repos[i].MatchReason = "Matched explicit repository: directive"
				return RepoResolutionResult{
					Resolved:      true,
					Tier:          "explicit_directive",
					RepositoryID:  &id,
					NamespacePath: repos[i].NamespacePath,
					Confidence:    1.0,
					Candidates:    []RepoCandidate{repos[i]},
				}
			}
		}
	}

	// Step 1b: Direct repository URL (GitHub, GitLab, Bitbucket, Azure DevOps `_git/repo`)
	if m := repoURLRe.FindStringSubmatch(prompt); len(m) >= 3 {
		adoName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(m[1]), ".git"))
		nsName := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(m[2]), ".git"))
		for i := range repos {
			ns := strings.ToLower(repos[i].NamespacePath)
			short := ns
			if slash := strings.LastIndexByte(ns, '/'); slash >= 0 {
				short = ns[slash+1:]
			}
			if (nsName != "" && (ns == nsName || short == nsName)) || (adoName != "" && (short == adoName || ns == adoName)) {
				id := repos[i].RepositoryID
				repos[i].Score = 1.0
				repos[i].MatchReason = "Matched repository URL in description"
				return RepoResolutionResult{
					Resolved:      true,
					Tier:          "explicit_url",
					RepositoryID:  &id,
					NamespacePath: repos[i].NamespacePath,
					Confidence:    1.0,
					Candidates:    []RepoCandidate{repos[i]},
				}
			}
		}
	}

	// Step 2: Automatic project prediction via cosine similarity + slug token overlap
	if len(repos) == 1 {
		id := repos[0].RepositoryID
		repos[0].Score = 0.90
		repos[0].MatchReason = "Only repository connected in workspace"
		return RepoResolutionResult{
			Resolved:      true,
			Tier:          "vector_prediction",
			RepositoryID:  &id,
			NamespacePath: repos[0].NamespacePath,
			Confidence:    0.90,
			Candidates:    []RepoCandidate{repos[0]},
		}
	}

	promptTokens := tokenizeLower(prompt)
	scored := make([]RepoCandidate, 0, len(repos))
	for _, r := range repos {
		repoText := r.NamespacePath + " " + r.Description
		repoTokens := tokenizeLower(repoText)
		sim := cosineTokenSimilarity(promptTokens, repoTokens)
		// Boost exact short-name mention inside prompt
		short := r.NamespacePath
		if slash := strings.LastIndexByte(short, '/'); slash >= 0 {
			short = short[slash+1:]
		}
		reason := "Semantic overlap with repository metadata"
		if short != "" && strings.Contains(strings.ToLower(prompt), strings.ToLower(short)) {
			sim = math.Min(0.95, sim+0.45)
			reason = fmt.Sprintf("Mentioned %q in prompt", short)
		}
		r.Score = math.Round(sim*1000) / 1000
		r.MatchReason = reason
		scored = append(scored, r)
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		return scored[i].NamespacePath < scored[j].NamespacePath
	})

	top := scored[0]
	secondScore := 0.0
	if len(scored) > 1 {
		secondScore = scored[1].Score
	}

	if top.Score >= PredictionConfidenceThreshold && (top.Score-secondScore) >= PredictionMarginThreshold {
		id := top.RepositoryID
		return RepoResolutionResult{
			Resolved:      true,
			Tier:          "vector_prediction",
			RepositoryID:  &id,
			NamespacePath: top.NamespacePath,
			Confidence:    top.Score,
			Candidates:    scored[:minInt(len(scored), 5)],
		}
	}

	// Step 3: Pause and prompt user for disambiguation
	limit := minInt(len(scored), 5)
	names := make([]string, 0, limit)
	for _, c := range scored[:limit] {
		names = append(names, "`"+c.NamespacePath+"`")
	}
	return RepoResolutionResult{
		Resolved:      false,
		Tier:          "needs_disambiguation",
		Confidence:    top.Score,
		Candidates:    scored[:limit],
		DisambiguationPrompt: fmt.Sprintf("Multiple repositories could match this task (%s). Select the target repository or reply with `repository: <owner/repo>` to resume planning.", strings.Join(names, ", ")),
	}
}

func tokenizeLower(s string) map[string]float64 {
	out := make(map[string]float64)
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if len(tok) >= 2 {
			out[tok]++
		}
	}
	return out
}

func cosineTokenSimilarity(a, b map[string]float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, na, nb float64
	for k, va := range a {
		na += va * va
		if vb, ok := b[k]; ok {
			dot += va * vb
		}
	}
	for _, vb := range b {
		nb += vb * vb
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
