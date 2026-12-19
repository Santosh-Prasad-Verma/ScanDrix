package issues

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// EnrichmentLivingCommentMarker identifies the single living enrichment comment on GitHub/GitLab issues.
const EnrichmentLivingCommentMarker = "<!-- scandrix-issue-enrichment -->"

// DefaultEnrichmentDebounce caps rapid issues.edited webhook bursts (60-90s window).
const DefaultEnrichmentDebounce = 75 * time.Second

// IndexedIssue mirrors `public.indexed_issues` partitioned by (workspace_id, repo_visibility, repository_id).
type IndexedIssue struct {
	ID               uuid.UUID         `json:"id"`
	WorkspaceID      uuid.UUID         `json:"workspaceId"`
	RepositoryID     *uuid.UUID        `json:"repositoryId,omitempty"`
	RepoVisibility   string            `json:"repoVisibility"` // public | private
	Provider         string            `json:"provider"`
	ExternalIssueKey string            `json:"externalIssueKey"`
	ExternalIssueID  string            `json:"externalIssueId"`
	Title            string            `json:"title"`
	BodyText         string            `json:"bodyText"`
	CustomFields     map[string]string `json:"customFields,omitempty"`
	State            string            `json:"state"`
	Priority         string            `json:"priority,omitempty"`
	Labels           []string          `json:"labels"`
	AuthorHandle     string            `json:"authorHandle,omitempty"`
	ContentSHA256    string            `json:"contentSha256"`
	UpdatedAt        time.Time         `json:"updatedAt"`
}

// HybridIssueMatch represents a candidate duplicate or similar issue ranked via RRF(Vector, BM25).
type HybridIssueMatch struct {
	IndexedIssueID   uuid.UUID `json:"indexedIssueId"`
	ExternalIssueKey string    `json:"externalIssueKey"`
	Title            string    `json:"title"`
	State            string    `json:"state"`
	VectorScore      float64   `json:"vectorScore"`
	BM25Score        float64   `json:"bm25Score"`
	RRFScore         float64   `json:"rrfScore"`
	IsDuplicate      bool      `json:"isDuplicate"`
	Reason           string    `json:"reason,omitempty"`
}

// RelatedPRMatch represents a past or active PR touching overlapping subsystems.
type RelatedPRMatch struct {
	RepositoryID  uuid.UUID `json:"repositoryId"`
	PullNumber    int       `json:"pullNumber"`
	Title         string    `json:"title"`
	Author        string    `json:"author,omitempty"`
	State         string    `json:"state,omitempty"`
	RelevanceNote string    `json:"relevanceNote,omitempty"`
}

// SuggestedAssignee ranks active contributors without emitting live @mentions.
type SuggestedAssignee struct {
	Handle       string `json:"handle"`       // raw handle (rendered as backticked `@handle` in comments)
	DisplayLabel string `json:"displayLabel"` // e.g. "`@alice`"
	Score        int    `json:"score"`
	Reason       string `json:"reason"`
}

// RepoLabelDef describes an existing repository label in the target repo taxonomy.
type RepoLabelDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// IssueEnrichment persists the 5-module living comment state for an indexed issue.
type IssueEnrichment struct {
	ID                  uuid.UUID           `json:"id"`
	WorkspaceID         uuid.UUID           `json:"workspaceId"`
	IndexedIssueID      uuid.UUID           `json:"indexedIssueId"`
	EnrichmentCommentID string              `json:"enrichmentCommentId,omitempty"`
	Duplicates          []HybridIssueMatch  `json:"duplicates"`
	SimilarIssues       []HybridIssueMatch  `json:"similarIssues"`
	RelatedPRs          []RelatedPRMatch    `json:"relatedPrs"`
	SuggestedAssignees  []SuggestedAssignee `json:"suggestedAssignees"`
	AppliedLabels       []string            `json:"appliedLabels"`
	CreatePlanChecked   bool                `json:"createPlanChecked"`
	LastContentSHA256   string              `json:"lastContentSha256"`
	DebounceUntil       *time.Time          `json:"debounceUntil,omitempty"`
	LivingCommentMD     string              `json:"livingCommentMd,omitempty"`
	UpdatedAt           time.Time           `json:"updatedAt"`
}

// ComputeIssueContentSHA256 normalizes title + body whitespace so cosmetic edits don't re-trigger enrichment.
func ComputeIssueContentSHA256(title, body string) string {
	normTitle := strings.Join(strings.Fields(strings.TrimSpace(title)), " ")
	normBody := strings.Join(strings.Fields(strings.TrimSpace(body)), " ")
	sum := sha256.Sum256([]byte(normTitle + "\n" + normBody))
	return hex.EncodeToString(sum[:])
}

// DeterministicEmbedding1536 generates an L2-normalized 1536-dimensional feature-hashed embedding
// over unigrams, bigrams, and 4-char trigrams when an external LLM embedding model isn't wired.
func DeterministicEmbedding1536(text string) []float32 {
	const dims = 1536
	vec := make([]float32, dims)
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return vec
	}

	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' || r == '.' || r == '/')
	})

	addFeature := func(feat string, weight float64) {
		h := fnv.New32a()
		_, _ = h.Write([]byte(feat))
		hv := h.Sum32()
		idx := int(hv % dims)
		sign := float32(1.0)
		if (hv>>31)&1 == 1 {
			sign = -1.0
		}
		vec[idx] += sign * float32(weight)
	}

	for i, w := range words {
		if len(w) < 2 {
			continue
		}
		addFeature("u:"+w, 1.0)
		if i+1 < len(words) {
			addFeature("b:"+w+"_"+words[i+1], 1.25)
		}
		if len(w) >= 4 {
			for k := 0; k <= len(w)-4; k++ {
				addFeature("c:"+w[k:k+4], 0.35)
			}
		}
	}

	var normSq float64
	for _, v := range vec {
		normSq += float64(v) * float64(v)
	}
	if normSq > 0 {
		inv := float32(1.0 / math.Sqrt(normSq))
		for i := range vec {
			vec[i] *= inv
		}
	}
	return vec
}

// ShouldDebounceEnrichment returns true if the normalized content hash is unchanged OR an active debounce
// window has not elapsed yet.
func ShouldDebounceEnrichment(existing *IssueEnrichment, newContentSHA string, now time.Time) bool {
	if existing == nil {
		return false
	}
	if existing.LastContentSHA256 == newContentSHA && newContentSHA != "" {
		return true
	}
	if existing.DebounceUntil != nil && now.Before(*existing.DebounceUntil) {
		return true
	}
	return false
}

// ClassifyExistingTaxonomyLabels selects matching labels strictly from the repository's existing label
// taxonomy — never inventing new label names.
func ClassifyExistingTaxonomyLabels(title, body string, existingLabels []RepoLabelDef) []string {
	if len(existingLabels) == 0 {
		return []string{}
	}
	text := strings.ToLower(title + "\n" + body)
	terms := make(map[string]bool)
	for _, t := range extractSignificantTerms(text) {
		terms[t] = true
	}

	type scored struct {
		name  string
		score int
	}
	var matches []scored
	for _, lbl := range existingLabels {
		name := strings.TrimSpace(lbl.Name)
		if name == "" {
			continue
		}
		score := 0
		lowName := strings.ToLower(name)
		if strings.Contains(text, lowName) {
			score += 3
		}
		for _, tok := range extractSignificantTerms(lowName + " " + lbl.Description) {
			if terms[tok] {
				score++
			}
		}
		// Canonical synonym bridge ONLY onto existing repository labels
		switch {
		case (lowName == "bug" || strings.Contains(lowName, "defect")) &&
			(strings.Contains(text, "panic") || strings.Contains(text, "crash") || strings.Contains(text, "error") || strings.Contains(text, "broken") || strings.Contains(text, "fail")):
			score += 2
		case (lowName == "security" || strings.Contains(lowName, "vuln")) &&
			(strings.Contains(text, "xss") || strings.Contains(text, "sql") || strings.Contains(text, "ssrf") || strings.Contains(text, "token") || strings.Contains(text, "cve") || strings.Contains(text, "auth")):
			score += 2
		case (lowName == "enhancement" || lowName == "feature") &&
			(strings.Contains(text, "support") || strings.Contains(text, "add ") || strings.Contains(text, "implement")):
			score += 2
		case (lowName == "documentation" || lowName == "docs") &&
			(strings.Contains(text, "readme") || strings.Contains(text, "docs") || strings.Contains(text, "typo")):
			score += 2
		}
		if score >= 2 {
			matches = append(matches, scored{name: name, score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].name < matches[j].name
	})

	var out []string
	for i := 0; i < len(matches) && i < 4; i++ {
		out = append(out, matches[i].name)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

// BuildNonPingingAssignees ranks active contributors from retrieved similar issues & related PRs,
// filtering out bots and rendering handles backticked (`@user`) so GitHub never spams notifications.
func BuildNonPingingAssignees(
	similar []HybridIssueMatch,
	issueAuthors map[uuid.UUID]string,
	relatedPRs []RelatedPRMatch,
	activeMembers map[string]bool,
) []SuggestedAssignee {
	scores := make(map[string]int)
	reasons := make(map[string]string)

	addCandidate := func(rawHandle string, weight int, reason string) {
		h := strings.TrimSpace(strings.TrimPrefix(rawHandle, "@"))
		if h == "" || isBotHandle(h) {
			return
		}
		if len(activeMembers) > 0 && !activeMembers[strings.ToLower(h)] {
			return
		}
		scores[h] += weight
		if _, ok := reasons[h]; !ok {
			reasons[h] = reason
		}
	}

	for _, s := range similar {
		if author, ok := issueAuthors[s.IndexedIssueID]; ok {
			addCandidate(author, 2, fmt.Sprintf("Worked on %s", s.ExternalIssueKey))
		}
	}
	for _, pr := range relatedPRs {
		addCandidate(pr.Author, 3, fmt.Sprintf("Authored related PR #%d", pr.PullNumber))
	}

	var out []SuggestedAssignee
	for handle, sc := range scores {
		out = append(out, SuggestedAssignee{
			Handle:       handle,
			DisplayLabel: fmt.Sprintf("`@%s`", handle),
			Score:        sc,
			Reason:       reasons[handle],
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Handle < out[j].Handle
	})
	if len(out) > 3 {
		out = out[:3]
	}
	if out == nil {
		out = []SuggestedAssignee{}
	}
	return out
}

// RenderEnrichmentLivingComment formats the 5-module living comment + Create Plan checkbox.
func RenderEnrichmentLivingComment(e *IssueEnrichment) string {
	var sb strings.Builder
	sb.WriteString(EnrichmentLivingCommentMarker + "\n")
	sb.WriteString("## ScanDrix Issue Intelligence\n\n")

	cb := "[ ]"
	if e.CreatePlanChecked {
		cb = "[x]"
	}
	sb.WriteString(fmt.Sprintf("- %s **Create Plan** — Generate an architectural implementation plan for this issue\n\n", cb))

	sb.WriteString("### 🔍 Possible Duplicates\n")
	if len(e.Duplicates) == 0 {
		sb.WriteString("- None detected.\n")
	} else {
		for _, d := range e.Duplicates {
			sb.WriteString(fmt.Sprintf("- **%s** — %s _(state: `%s`, score: %.2f)_\n", d.ExternalIssueKey, d.Title, d.State, d.RRFScore))
		}
	}

	sb.WriteString("\n### 🔗 Similar Issues\n")
	if len(e.SimilarIssues) == 0 {
		sb.WriteString("- None detected.\n")
	} else {
		for _, s := range e.SimilarIssues {
			sb.WriteString(fmt.Sprintf("- **%s** — %s _(state: `%s`)_\n", s.ExternalIssueKey, s.Title, s.State))
		}
	}

	sb.WriteString("\n### 🔗 Related Pull Requests\n")
	if len(e.RelatedPRs) == 0 {
		sb.WriteString("- None detected.\n")
	} else {
		for _, pr := range e.RelatedPRs {
			sb.WriteString(fmt.Sprintf("- **#%d** — %s\n", pr.PullNumber, pr.Title))
		}
	}

	sb.WriteString("\n### 👤 Suggested Assignees\n")
	if len(e.SuggestedAssignees) == 0 {
		sb.WriteString("- No candidate assignees ranked yet.\n")
	} else {
		for _, a := range e.SuggestedAssignees {
			// Render DisplayLabel (`@handle`) — never live @mentions!
			sb.WriteString(fmt.Sprintf("- %s — %s\n", a.DisplayLabel, a.Reason))
		}
	}

	sb.WriteString("\n### 🏷️ Smart Labeling\n")
	if len(e.AppliedLabels) == 0 {
		sb.WriteString("- No existing taxonomy labels matched.\n")
	} else {
		sb.WriteString("- Matched repository taxonomy labels: `" + strings.Join(e.AppliedLabels, "`, `") + "`\n")
	}
	return sb.String()
}

func isBotHandle(h string) bool {
	low := strings.ToLower(strings.TrimSpace(h))
	return strings.HasSuffix(low, "[bot]") || strings.HasSuffix(low, "-bot") ||
		low == "dependabot" || low == "renovate" || low == "scandrix" || low == "drixy"
}
