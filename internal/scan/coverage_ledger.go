// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/scandrix/backend/internal/security/threatmodel"
)

// CoverageOutcome captures how a security surface/file assessment concluded.
type CoverageOutcome string

const (
	OutcomeReported      CoverageOutcome = "reported"
	OutcomeNoIssueFound  CoverageOutcome = "no_issue_found"
	OutcomeRuledOut      CoverageOutcome = "ruled_out"
	OutcomeNotApplicable CoverageOutcome = "not_applicable"
	OutcomeNeedsFollowUp CoverageOutcome = "needs_follow_up"
)

var validCoverageOutcomes = map[CoverageOutcome]bool{
	OutcomeReported:      true,
	OutcomeNoIssueFound:  true,
	OutcomeRuledOut:      true,
	OutcomeNotApplicable: true,
	OutcomeNeedsFollowUp: true,
}

// RequiresEvidence reports whether closing a surface with this outcome mandates
// concrete supporting evidence (control name, exemption rationale, or follow-up blocker).
func (o CoverageOutcome) RequiresEvidence() bool {
	return o == OutcomeRuledOut || o == OutcomeNotApplicable || o == OutcomeNeedsFollowUp
}

// CoverageTransition records an earlier outcome before a subsequent scan updated an entry.
type CoverageTransition struct {
	Outcome    CoverageOutcome `json:"outcome"`
	Evidence   string          `json:"evidence,omitempty"`
	ScanID     string          `json:"scan_id,omitempty"`
	RecordedAt time.Time       `json:"recorded_at"`
}

// CoverageEntry tracks security coverage state for a single surface/file across Deep Scans.
type CoverageEntry struct {
	EntryID       string               `json:"entry_id"`
	Surface       string               `json:"surface"`
	RiskArea      string               `json:"risk_area"`
	FilePath      string               `json:"file_path,omitempty"`
	FileSHA       string               `json:"file_sha,omitempty"`
	PriorityTier  string               `json:"priority_tier,omitempty"`
	Outcome       CoverageOutcome      `json:"outcome"`
	Evidence      string               `json:"evidence,omitempty"`
	ScanID        string               `json:"scan_id,omitempty"`
	FindingsCount int                  `json:"findings_count,omitempty"`
	CreatedAt     time.Time            `json:"created_at"`
	UpdatedAt     time.Time            `json:"updated_at"`
	History       []CoverageTransition `json:"history,omitempty"`
}

// RepoFileCandidate represents an eligible repository code file scored for Deep Scan selection.
type RepoFileCandidate struct {
	Path       string `json:"path"`
	BlobSHA    string `json:"blob_sha,omitempty"`
	Score      int    `json:"score"`
	Tier       string `json:"tier"`
	SurfaceTag string `json:"surface_tag"`
}

// CandidateSelectionPlan describes which files a Deep Scan run will inspect next and why.
type CandidateSelectionPlan struct {
	Selected             []RepoFileCandidate `json:"selected"`
	TotalCodeFiles       int                 `json:"total_code_files"`
	CoveredBefore        int                 `json:"covered_before"`
	UncoveredBefore      int                 `json:"uncovered_before"`
	FollowUpSelected     int                 `json:"follow_up_selected"`
	StaleChangedSelected int                 `json:"stale_changed_selected"`
	UncoveredSelected    int                 `json:"uncovered_selected"`
	PendingAfterLimit    int                 `json:"pending_after_limit"`
}

// RepoCoverageLedger maintains persistent, evidence-backed security scan coverage per repository.
type RepoCoverageLedger struct {
	TargetKey string                    `json:"target_key"`
	UpdatedAt time.Time                 `json:"updated_at"`
	Entries   map[string]*CoverageEntry `json:"entries"`

	mu sync.RWMutex `json:"-"`
}

// NewRepoCoverageLedger constructs an empty repository security coverage ledger.
func NewRepoCoverageLedger(targetKey string) *RepoCoverageLedger {
	return &RepoCoverageLedger{
		TargetKey: threatmodel.NormalizeTargetIdentity(targetKey),
		UpdatedAt: time.Now().UTC(),
		Entries:   make(map[string]*CoverageEntry),
	}
}

func normalizeCoverageKey(surface, riskArea string) string {
	return strings.ToLower(strings.TrimSpace(surface)) + "::" + strings.ToLower(strings.TrimSpace(riskArea))
}

func deterministicEntryID(surface, riskArea string) string {
	sum := sha256.Sum256([]byte(normalizeCoverageKey(surface, riskArea)))
	return hex.EncodeToString(sum[:6])
}

func validateCoverageFields(surface, riskArea string, outcome CoverageOutcome, evidence string) error {
	if strings.TrimSpace(surface) == "" {
		return fmt.Errorf("surface cannot be empty")
	}
	if strings.TrimSpace(riskArea) == "" {
		return fmt.Errorf("risk_area cannot be empty")
	}
	if !validCoverageOutcomes[outcome] {
		return fmt.Errorf("invalid coverage outcome %q", outcome)
	}
	if outcome.RequiresEvidence() && strings.TrimSpace(evidence) == "" {
		return fmt.Errorf("evidence is required when recording outcome %q", outcome)
	}
	return nil
}

// Record inserts a new coverage entry, rejecting duplicates for the same (surface, risk_area).
func (l *RepoCoverageLedger) Record(entry CoverageEntry) (string, error) {
	if err := validateCoverageFields(entry.Surface, entry.RiskArea, entry.Outcome, entry.Evidence); err != nil {
		return "", err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Entries == nil {
		l.Entries = make(map[string]*CoverageEntry)
	}

	key := normalizeCoverageKey(entry.Surface, entry.RiskArea)
	for existingID, existing := range l.Entries {
		if existing != nil && normalizeCoverageKey(existing.Surface, existing.RiskArea) == key {
			return existingID, fmt.Errorf("coverage entry %s already exists for (%s, %s); use Update instead", existingID, existing.Surface, existing.RiskArea)
		}
	}

	now := time.Now().UTC()
	id := entry.EntryID
	if id == "" {
		id = deterministicEntryID(entry.Surface, entry.RiskArea)
	}
	copyEntry := entry
	copyEntry.EntryID = id
	copyEntry.Surface = strings.TrimSpace(entry.Surface)
	copyEntry.RiskArea = strings.TrimSpace(entry.RiskArea)
	copyEntry.Evidence = strings.TrimSpace(entry.Evidence)
	if copyEntry.CreatedAt.IsZero() {
		copyEntry.CreatedAt = now
	}
	copyEntry.UpdatedAt = now

	l.Entries[id] = &copyEntry
	l.UpdatedAt = now
	return id, nil
}

// Update transitions an existing coverage entry to a new outcome while preserving transition history.
func (l *RepoCoverageLedger) Update(entryID string, outcome CoverageOutcome, evidence, scanID, fileSHA string, findingsCount int) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	existing, ok := l.Entries[entryID]
	if !ok || existing == nil {
		return fmt.Errorf("coverage entry %q not found", entryID)
	}
	if err := validateCoverageFields(existing.Surface, existing.RiskArea, outcome, evidence); err != nil {
		return err
	}

	now := time.Now().UTC()
	existing.History = append(existing.History, CoverageTransition{
		Outcome:    existing.Outcome,
		Evidence:   existing.Evidence,
		ScanID:     existing.ScanID,
		RecordedAt: existing.UpdatedAt,
	})
	if len(existing.History) > 20 {
		existing.History = existing.History[len(existing.History)-20:]
	}

	existing.Outcome = outcome
	existing.Evidence = strings.TrimSpace(evidence)
	if scanID != "" {
		existing.ScanID = scanID
	}
	if fileSHA != "" {
		existing.FileSHA = fileSHA
	}
	existing.FindingsCount = findingsCount
	existing.UpdatedAt = now
	l.UpdatedAt = now
	return nil
}

// RecordOrUpdate records a new surface entry or updates the existing entry in place cleanly.
func (l *RepoCoverageLedger) RecordOrUpdate(entry CoverageEntry) (string, error) {
	id, err := l.Record(entry)
	if err == nil {
		return id, nil
	}
	if id == "" {
		return "", err
	}
	if updErr := l.Update(id, entry.Outcome, entry.Evidence, entry.ScanID, entry.FileSHA, entry.FindingsCount); updErr != nil {
		return "", updErr
	}
	return id, nil
}

// OutcomeCounts returns real counts grouped by canonical outcome.
func (l *RepoCoverageLedger) OutcomeCounts() map[CoverageOutcome]int {
	l.mu.RLock()
	defer l.mu.RUnlock()

	counts := make(map[CoverageOutcome]int)
	for _, entry := range l.Entries {
		if entry != nil {
			counts[entry.Outcome]++
		}
	}
	return counts
}

// SelectNextScanCandidates ranks eligible repository files using risk priority and prior
// coverage state so incremental Deep Scans advance through modified, needs_follow_up, and
// uncovered attack surfaces instead of rescanning identical alphabetical files every run.
func (l *RepoCoverageLedger) SelectNextScanCandidates(tree []RepoFileCandidate, maxFiles int, full bool) CandidateSelectionPlan {
	if maxFiles <= 0 {
		maxFiles = len(tree)
	}

	l.mu.RLock()
	byPath := make(map[string]*CoverageEntry, len(l.Entries))
	for _, entry := range l.Entries {
		if entry == nil {
			continue
		}
		p := entry.FilePath
		if p == "" {
			p = entry.Surface
		}
		if prev, exists := byPath[p]; !exists || entry.UpdatedAt.After(prev.UpdatedAt) {
			byPath[p] = entry
		}
	}
	l.mu.RUnlock()

	scored := make([]RepoFileCandidate, 0, len(tree))
	for _, item := range tree {
		profile := threatmodel.ScoreRepoPath(item.Path)
		item.Score = profile.Score
		item.Tier = profile.Tier
		item.SurfaceTag = profile.SurfaceTag
		scored = append(scored, item)
	}

	var followUp []RepoFileCandidate
	var staleChanged []RepoFileCandidate
	var uncovered []RepoFileCandidate
	var alreadyCovered []RepoFileCandidate

	for _, item := range scored {
		prev, hasPrev := byPath[item.Path]
		if !hasPrev {
			uncovered = append(uncovered, item)
			continue
		}
		if prev.Outcome == OutcomeNeedsFollowUp {
			followUp = append(followUp, item)
			continue
		}
		if item.BlobSHA != "" && prev.FileSHA != "" && item.BlobSHA != prev.FileSHA {
			staleChanged = append(staleChanged, item)
			continue
		}
		alreadyCovered = append(alreadyCovered, item)
	}

	sortCandidates := func(s []RepoFileCandidate) {
		sort.Slice(s, func(i, j int) bool {
			if s[i].Score != s[j].Score {
				return s[i].Score > s[j].Score
			}
			return s[i].Path < s[j].Path
		})
	}
	sortCandidates(followUp)
	sortCandidates(staleChanged)
	sortCandidates(uncovered)
	sortCandidates(alreadyCovered)

	selected := make([]RepoFileCandidate, 0, minInt(maxFiles, len(scored)))
	appendBucket := func(bucket []RepoFileCandidate) int {
		added := 0
		for _, item := range bucket {
			if len(selected) >= maxFiles {
				break
			}
			selected = append(selected, item)
			added++
		}
		return added
	}

	followSelected := appendBucket(followUp)
	staleSelected := appendBucket(staleChanged)
	uncoveredSelected := appendBucket(uncovered)
	if len(selected) < maxFiles && (full || len(uncovered) == 0) {
		appendBucket(alreadyCovered)
	}

	pendingPriority := (len(followUp) - followSelected) + (len(staleChanged) - staleSelected) + (len(uncovered) - uncoveredSelected)
	if pendingPriority < 0 {
		pendingPriority = 0
	}

	return CandidateSelectionPlan{
		Selected:             selected,
		TotalCodeFiles:       len(scored),
		CoveredBefore:        len(alreadyCovered),
		UncoveredBefore:      len(uncovered) + len(followUp) + len(staleChanged),
		FollowUpSelected:     followSelected,
		StaleChangedSelected: staleSelected,
		UncoveredSelected:    uncoveredSelected,
		PendingAfterLimit:    pendingPriority,
	}
}

// BuildTelemetrySummary produces deterministic Deep Scan coverage JSON fields from actual ledger counts.
func (l *RepoCoverageLedger) BuildTelemetrySummary(plan CandidateSelectionPlan, examinedThisRun []string, languages []string, threatReport *threatmodel.ThreatModelReport) map[string]any {
	l.mu.RLock()
	entriesList := make([]*CoverageEntry, 0, len(l.Entries))
	for _, e := range l.Entries {
		if e != nil {
			entriesList = append(entriesList, e)
		}
	}
	l.mu.RUnlock()

	sort.Slice(entriesList, func(i, j int) bool {
		if entriesList[i].UpdatedAt.Equal(entriesList[j].UpdatedAt) {
			return entriesList[i].Surface < entriesList[j].Surface
		}
		return entriesList[i].UpdatedAt.After(entriesList[j].UpdatedAt)
	})

	counts := l.OutcomeCounts()
	closedUnits := 0
	for outcome, n := range counts {
		if outcome != OutcomeNeedsFollowUp {
			closedUnits += n
		}
	}

	unitsTotal := plan.TotalCodeFiles
	if unitsTotal < len(examinedThisRun) {
		unitsTotal = len(examinedThisRun)
	}
	if closedUnits > unitsTotal && unitsTotal > 0 {
		closedUnits = unitsTotal
	}

	previewLimit := 50
	if len(entriesList) < previewLimit {
		previewLimit = len(entriesList)
	}

	summary := map[string]any{
		"examinedFiles":     examinedThisRun,
		"unitsTotal":        unitsTotal,
		"unitsDone":         closedUnits,
		"unitsFailed":       counts[OutcomeNeedsFollowUp],
		"selectedThisRun":   len(plan.Selected),
		"pendingAfterLimit": plan.PendingAfterLimit,
		"outcomeCounts":     counts,
		"languages":         languages,
		"entries":           entriesList[:previewLimit],
	}
	if threatReport != nil {
		summary["threatModelSummary"] = threatReport.Overview
		summary["attackSurfaceCount"] = len(threatReport.AttackSurface)
		if threatReport.DAG != nil {
			summary["highRiskPaths"] = threatReport.DAG.HighRiskPaths
		}
	}
	return summary
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
