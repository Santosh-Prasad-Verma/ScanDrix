package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// WithdrawSignalsIfStale enforces synchronous push signal freshness: whenever the PR head
// advances beyond signals_commit_sha, stale commit-bound review signals are cleared so
// downstream scoring never acts on superseded AI review findings.
func WithdrawSignalsIfStale(pr *TriagePR) {
	if pr == nil {
		return
	}
	if pr.SignalsCommitSHA == nil || strings.TrimSpace(*pr.SignalsCommitSHA) == "" ||
		strings.TrimSpace(*pr.SignalsCommitSHA) != strings.TrimSpace(pr.HeadSHA) {
		pr.SignalsCommitSHA = nil
		pr.ChangeType = nil
		pr.MaxIssueSeverity = nil
		pr.BlastRadius = nil
		pr.SecurityArchRisk = nil
		pr.MergeRisk = nil
		pr.SignalsFresh = false
		return
	}
	pr.SignalsFresh = true
}

// DeriveWorkflowBucket implements the Next-Action workflow state machine.
func DeriveWorkflowBucket(pr TriagePR) WorkflowBucket {
	if pr.State == "closed" || pr.State == "merged" {
		return BucketDone
	}
	if pr.IsDraft {
		return BucketDraft
	}
	if pr.SignalsCommitSHA == nil || strings.TrimSpace(*pr.SignalsCommitSHA) == "" ||
		strings.TrimSpace(*pr.SignalsCommitSHA) != strings.TrimSpace(pr.HeadSHA) {
		return BucketNotReviewed
	}
	if pr.MergeableState != nil {
		switch strings.ToLower(*pr.MergeableState) {
		case "conflicting", "behind":
			return BucketNeedsRebase
		}
	}
	if pr.CheckRollupState != nil && strings.EqualFold(*pr.CheckRollupState, "fail") {
		return BucketChecksFailing
	}
	if pr.ProviderReviewDecision != nil && strings.EqualFold(*pr.ProviderReviewDecision, "changes_requested") {
		return BucketAuthorActionNeeded
	}
	if pr.MaxIssueSeverity != nil {
		sev := strings.ToLower(strings.TrimSpace(*pr.MaxIssueSeverity))
		if sev == "critical" || sev == "high" {
			return BucketAuthorActionNeeded
		}
	}
	if pr.CheckRollupState != nil && strings.EqualFold(*pr.CheckRollupState, "pending") {
		return BucketChecksPending
	}
	if pr.ProviderReviewDecision != nil && strings.EqualFold(*pr.ProviderReviewDecision, "approved") {
		if pr.MergeableState == nil || strings.EqualFold(*pr.MergeableState, "clean") {
			return BucketReadyToMerge
		}
	}
	return BucketNeedsHumanReview
}

// ComputeComplexityUnits estimates reviewer effort units for Focus-Lane capacity allocation.
func ComputeComplexityUnits(pr TriagePR) float64 {
	if pr.ReviewDepth != nil && *pr.ReviewDepth > 0 {
		return math.Round(*pr.ReviewDepth*10) / 10
	}
	churn := float64(pr.Additions + pr.Deletions)
	if churn < 0 {
		churn = 0
	}
	filesBoost := float64(len(pr.ModifiedPaths)) * 0.35
	units := math.Max(1.0, math.Log10(churn+10.0)*2.0+filesBoost)
	if units > 25.0 {
		units = 25.0
	}
	return math.Round(units*10) / 10
}

// ScoreSinglePR runs Layers 1–3 of the 4-layer priority engine (Layer 1 manual/close guard,
// Layer 2 structural + review signals, Layer 3 workspace Priority Guidance).
func ScoreSinglePR(pr *TriagePR, guidance *PriorityGuidance, ignoredClose bool) {
	if pr == nil {
		return
	}
	WithdrawSignalsIfStale(pr)
	pr.WorkflowBucket = DeriveWorkflowBucket(*pr)
	pr.ComplexityUnits = ComputeComplexityUnits(*pr)
	pr.UserIgnoredClose = ignoredClose

	if pr.ManualPriority != nil && *pr.ManualPriority != "" {
		p := *pr.ManualPriority
		reason := "Manual priority override"
		if pr.ManualPriorityReason != nil && strings.TrimSpace(*pr.ManualPriorityReason) != "" {
			reason = *pr.ManualPriorityReason
		}
		src := "manual"
		pr.ComputedPriority = &p
		pr.PriorityReason = &reason
		pr.PriorityReasonSource = &src
		pr.EffectivePriority = p
		return
	}

	if pr.State != "open" {
		p := string(PriorityNone)
		reason := "Pull request is " + pr.State
		src := "next_action"
		pr.ComputedPriority = &p
		pr.PriorityReason = &reason
		pr.PriorityReasonSource = &src
		pr.EffectivePriority = p
		return
	}

	if pr.CloseNominationSource != nil && *pr.CloseNominationSource != "" && !ignoredClose {
		p := string(PriorityCloseCandidate)
		reason := fmt.Sprintf("Nominated as close candidate (%s)", *pr.CloseNominationSource)
		src := "signal"
		pr.ComputedPriority = &p
		pr.PriorityReason = &reason
		pr.PriorityReasonSource = &src
		pr.EffectivePriority = p
		return
	}

	// Layer 2: Weighted signal scoring.
	score := 0
	var topReason string
	var topSource = "next_action"

	if pr.SecurityArchRisk != nil {
		switch strings.ToLower(*pr.SecurityArchRisk) {
		case "critical":
			score += 55
			topReason = "Critical security architecture risk"
			topSource = "signal"
		case "high":
			score += 38
			topReason = "High security architecture risk"
			topSource = "signal"
		case "medium":
			score += 18
		}
	}
	if pr.MaxIssueSeverity != nil {
		switch strings.ToLower(*pr.MaxIssueSeverity) {
		case "critical":
			score += 45
			if topReason == "" {
				topReason = "Critical review issue flagged"
				topSource = "review_summary"
			}
		case "high":
			score += 28
			if topReason == "" {
				topReason = "High-severity review issue"
				topSource = "review_summary"
			}
		case "medium":
			score += 12
		}
	}
	if pr.DownstreamBlockedCount > 0 {
		score += min(35, pr.DownstreamBlockedCount*12)
		if topReason == "" {
			topReason = fmt.Sprintf("Unblocks %d downstream work item(s)", pr.DownstreamBlockedCount)
			topSource = "signal"
		}
	}
	if pr.LinkedIssuePriority != nil {
		switch strings.ToLower(*pr.LinkedIssuePriority) {
		case "urgent", "critical", "p0", "blocker", "highest":
			score += 32
			if topReason == "" {
				topReason = "Linked urgent/blocker issue"
				topSource = "signal"
			}
		case "high", "p1":
			score += 18
		}
	}
	if pr.BlastRadius != nil {
		switch strings.ToLower(*pr.BlastRadius) {
		case "high", "wide":
			score += 15
		case "medium":
			score += 8
		}
	}
	switch pr.WorkflowBucket {
	case BucketReadyToMerge:
		score += 24
		if topReason == "" {
			topReason = "Approved and green checks; ready to merge"
		}
	case BucketNeedsHumanReview:
		score += 16
		if topReason == "" {
			topReason = "Awaiting human review"
		}
	case BucketChecksFailing:
		score += 12
		if topReason == "" {
			topReason = "CI checks failing"
		}
	case BucketDraft:
		score -= 25
		if topReason == "" {
			topReason = "Draft pull request"
		}
	}

	// Layer 3: Workspace compiled Priority Guidance overrides/boosts.
	var guidanceOverride string
	var guidanceReason string
	if guidance != nil {
		for _, clause := range guidance.CompiledRules {
			if matchClause(*pr, clause) {
				guidanceOverride = clause.Priority
				guidanceReason = clause.Reason
				break
			}
		}
	}

	priority := scoreToPriority(score)
	if guidanceOverride != "" {
		priority = guidanceOverride
		topReason = guidanceReason
		topSource = "signal"
	}
	if topReason == "" {
		topReason = "Prioritized by workflow state (" + string(pr.WorkflowBucket) + ")"
	}

	pr.ComputedPriority = &priority
	pr.PriorityReason = &topReason
	pr.PriorityReasonSource = &topSource
	pr.EffectivePriority = priority
}

func scoreToPriority(score int) string {
	switch {
	case score >= 65:
		return string(PriorityP0)
	case score >= 35:
		return string(PriorityP1)
	case score >= 15:
		return string(PriorityP2)
	default:
		return string(PriorityP3)
	}
}

// ApplyComparativeLayer4 runs Layer 4 relative calibration across open workspace PRs,
// ensuring unblocking/ready PRs surface cleanly when no P0 exists, and assigns Focus Lanes
// against the user's 30-day rolling complexity budget.
func ApplyComparativeLayer4(prs []TriagePR, capacity30d *float64) FocusViewResponse {
	resp := FocusViewResponse{
		Now:           []TriagePR{},
		Next:          []TriagePR{},
		Later:         []TriagePR{},
		CapacityUnits: capacity30d,
	}
	if len(prs) == 0 {
		if capacity30d == nil {
			resp.Unavailable = append(resp.Unavailable, UnavailableItem{
				Metric: "capacity_units",
				Reason: "insufficient_data",
			})
		}
		return resp
	}

	// Layer 4 comparative bump: if at least one ready_to_merge PR blocks downstream PRs or has
	// zero P0 peers, elevate top-aged ready PR from P2 to P1 with comparative explanation.
	hasP0 := false
	for i := range prs {
		if prs[i].EffectivePriority == string(PriorityP0) {
			hasP0 = true
			break
		}
	}
	if !hasP0 {
		bestIdx := -1
		for i := range prs {
			if prs[i].State == "open" && prs[i].WorkflowBucket == BucketReadyToMerge && prs[i].ManualPriority == nil && prs[i].EffectivePriority == string(PriorityP2) {
				if bestIdx == -1 || prs[i].UpdatedAt.Before(prs[bestIdx].UpdatedAt) {
					bestIdx = i
				}
			}
		}
		if bestIdx >= 0 {
			p := string(PriorityP1)
			r := "Top ready-to-merge bottleneck among open workspace PRs"
			s := "comparative"
			prs[bestIdx].ComputedPriority = &p
			prs[bestIdx].PriorityReason = &r
			prs[bestIdx].PriorityReasonSource = &s
			prs[bestIdx].EffectivePriority = p
		}
	}

	sort.SliceStable(prs, func(i, j int) bool {
		ri, rj := priorityRank(prs[i].EffectivePriority), priorityRank(prs[j].EffectivePriority)
		if ri != rj {
			return ri < rj
		}
		if prs[i].DownstreamBlockedCount != prs[j].DownstreamBlockedCount {
			return prs[i].DownstreamBlockedCount > prs[j].DownstreamBlockedCount
		}
		return prs[i].LastHumanActivityAt.Before(prs[j].LastHumanActivityAt)
	})

	// Per-focus-cycle budget derived from 30d rolling capacity (~1/6th for active ~5d focus window),
	// falling back cleanly to 12.0 active complexity units only when recording unavailable telemetry.
	budget := 12.0
	if capacity30d != nil && *capacity30d > 0 {
		budget = math.Max(4.0, math.Round((*capacity30d/6.0)*10)/10)
	} else {
		resp.Unavailable = append(resp.Unavailable, UnavailableItem{
			Metric: "capacity_units",
			Reason: "insufficient_data",
		})
	}

	for _, pr := range prs {
		if pr.State != "open" {
			continue
		}
		resp.TotalEvaluated++
		if pr.EffectivePriority == string(PriorityP3) || pr.EffectivePriority == string(PriorityNone) || pr.WorkflowBucket == BucketDraft {
			pr.FocusLane = "later"
			resp.Later = append(resp.Later, pr)
			continue
		}
		if len(resp.Now) == 0 || resp.UsedNowUnits+pr.ComplexityUnits <= budget {
			pr.FocusLane = "now"
			resp.UsedNowUnits = math.Round((resp.UsedNowUnits+pr.ComplexityUnits)*10) / 10
			resp.Now = append(resp.Now, pr)
		} else {
			pr.FocusLane = "next"
			resp.Next = append(resp.Next, pr)
		}
	}
	return resp
}

func priorityRank(p string) int {
	switch p {
	case string(PriorityP0):
		return 0
	case string(PriorityP1):
		return 1
	case string(PriorityP2):
		return 2
	case string(PriorityCloseCandidate):
		return 3
	case string(PriorityP3):
		return 4
	default:
		return 5
	}
}

// EvaluateCloseCandidate checks the three non-duplicate close candidate heuristics (`auto_abandoned`,
// `auto_drifted`; `auto_duplicate` uses SQL pgvector cosine + pg_trgm lookup in PostgresStore).
func EvaluateCloseCandidate(pr TriagePR, now time.Time) (source string, detail json.RawMessage, ok bool) {
	if pr.State != "open" {
		return "", nil, false
	}
	if pr.ManualPriority != nil {
		return "", nil, false
	}
	age := now.Sub(pr.LastHumanActivityAt)
	if age >= 30*24*time.Hour && !pr.IsDraft {
		b, _ := json.Marshal(map[string]any{
			"detector":        "auto_abandoned",
			"inactive_days":   int(age.Hours() / 24),
			"commits_behind":  pr.CommitsBehindBase,
			"workflow_bucket": pr.WorkflowBucket,
		})
		return "auto_abandoned", b, true
	}
	if pr.CommitsBehindBase >= 25 || (pr.MergeableState != nil && strings.EqualFold(*pr.MergeableState, "conflicting") && age >= 14*24*time.Hour) {
		b, _ := json.Marshal(map[string]any{
			"detector":        "auto_drifted",
			"commits_behind":  pr.CommitsBehindBase,
			"mergeable_state": pr.MergeableState,
			"inactive_days":   int(age.Hours() / 24),
		})
		return "auto_drifted", b, true
	}
	return "", nil, false
}

// ValidateRuleDualAuthority enforces dual-authority approval before activating git-mutating rules.
// Rules targeting git_action_type cannot be active unless approved_by_admin is set to a distinct admin.
func ValidateRuleDualAuthority(rule *TriageRule) error {
	if rule == nil {
		return fmt.Errorf("rule required")
	}
	if rule.GitActionType != nil && strings.TrimSpace(*rule.GitActionType) != "" {
		if rule.Status == "active" {
			if rule.ApprovedByAdmin == nil || *rule.ApprovedByAdmin == uuid.Nil {
				return fmt.Errorf("dual authority required: an organization admin must approve git-mutating rule before activation")
			}
			if *rule.ApprovedByAdmin == rule.CreatedBy {
				return fmt.Errorf("dual authority violation: approver must be distinct from rule creator")
			}
		}
	}
	return nil
}

// ComputeRuleVersionHash fingerprints immutable rule trigger + action fields so notice-period
// executions automatically invalidate if an admin edits a rule before execution fires.
func ComputeRuleVersionHash(rule TriageRule) string {
	raw, _ := json.Marshal(struct {
		TriggerGroups   []TriggerGroup  `json:"t"`
		GitActionType   *string         `json:"g"`
		GitActionConfig GitActionConfig `json:"c"`
		RepoScopeMode   string          `json:"s"`
		RepoFilters     []uuid.UUID     `json:"f"`
	}{
		TriggerGroups:   rule.TriggerGroups,
		GitActionType:   rule.GitActionType,
		GitActionConfig: rule.GitActionConfig,
		RepoScopeMode:   rule.RepoScopeMode,
		RepoFilters:     rule.RepoFilters,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:24]
}

// EvaluateRuleDNF evaluates OR-over-AND trigger groups against a TriagePR snapshot, checking repo scope
// and boundary_activated_at cutoffs to avoid retroactively mutating stale history.
func EvaluateRuleDNF(rule TriageRule, pr TriagePR, now time.Time) bool {
	if pr.State != "open" {
		return false
	}
	if rule.BoundaryActivatedAt != nil && pr.UpdatedAt.Before(*rule.BoundaryActivatedAt) {
		return false
	}
	if rule.RepoScopeMode == "selected" {
		matchedRepo := false
		for _, rid := range rule.RepoFilters {
			if rid == pr.RepositoryID {
				matchedRepo = true
				break
			}
		}
		if !matchedRepo {
			return false
		}
	}
	if len(rule.TriggerGroups) == 0 {
		return false
	}
	for _, group := range rule.TriggerGroups {
		if len(group.All) == 0 {
			continue
		}
		allMatch := true
		for _, cond := range group.All {
			if !evalCondition(cond, pr, now) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

func evalCondition(c RuleCondition, pr TriagePR, now time.Time) bool {
	valStr := strings.ToLower(fmt.Sprint(c.Value))
	field := strings.ToLower(strings.TrimSpace(c.Field))
	op := strings.ToLower(strings.TrimSpace(c.Op))

	switch field {
	case "modified_path", "path":
		return matchStringSlice(pr.ModifiedPaths, op, fmt.Sprint(c.Value))
	case "label", "labels":
		return matchStringSlice(pr.Labels, op, fmt.Sprint(c.Value))
	case "additions", "deletions", "commits_behind_base", "age_days", "downstream_blocked_count", "review_depth":
		num := numericFieldValue(field, pr, now)
		target, err := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(c.Value)), 64)
		if err != nil {
			return false
		}
		switch op {
		case "eq":
			return num == target
		case "neq":
			return num != target
		case "gt":
			return num > target
		case "gte":
			return num >= target
		case "lt":
			return num < target
		case "lte":
			return num <= target
		default:
			return false
		}
	default:
		actual := strings.ToLower(stringFieldValue(field, pr))
		switch op {
		case "eq":
			return actual == valStr
		case "neq":
			return actual != valStr
		case "contains":
			return strings.Contains(actual, valStr)
		case "matches_glob":
			ok, _ := filepath.Match(valStr, actual)
			return ok
		case "in":
			for _, item := range toLowerList(c.Value) {
				if actual == item {
					return true
				}
			}
			return false
		case "not_in":
			for _, item := range toLowerList(c.Value) {
				if actual == item {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
}

func matchStringSlice(items []string, op, target string) bool {
	tLower := strings.ToLower(target)
	for _, it := range items {
		itLower := strings.ToLower(it)
		switch op {
		case "eq", "in":
			if itLower == tLower {
				return true
			}
		case "contains":
			if strings.Contains(itLower, tLower) {
				return true
			}
		case "matches_glob":
			if ok, _ := filepath.Match(target, it); ok {
				return true
			}
		}
	}
	return op == "not_in"
}

func toLowerList(v any) []string {
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			out = append(out, strings.ToLower(strings.TrimSpace(s)))
		}
		return out
	case []any:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			out = append(out, strings.ToLower(strings.TrimSpace(fmt.Sprint(s))))
		}
		return out
	default:
		parts := strings.Split(fmt.Sprint(v), ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.ToLower(strings.TrimSpace(p)); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
}

func numericFieldValue(field string, pr TriagePR, now time.Time) float64 {
	switch field {
	case "additions":
		return float64(pr.Additions)
	case "deletions":
		return float64(pr.Deletions)
	case "commits_behind_base":
		return float64(pr.CommitsBehindBase)
	case "downstream_blocked_count":
		return float64(pr.DownstreamBlockedCount)
	case "age_days":
		return now.Sub(pr.LastHumanActivityAt).Hours() / 24.0
	case "review_depth":
		if pr.ReviewDepth != nil {
			return *pr.ReviewDepth
		}
		return ComputeComplexityUnits(pr)
	default:
		return 0
	}
}

func stringFieldValue(field string, pr TriagePR) string {
	switch field {
	case "state":
		return pr.State
	case "is_draft":
		return strconv.FormatBool(pr.IsDraft)
	case "base_branch":
		return pr.BaseBranch
	case "author", "author_git_id":
		return pr.AuthorGitID
	case "title":
		return pr.Title
	case "workflow_bucket":
		return string(pr.WorkflowBucket)
	case "computed_priority", "effective_priority":
		return pr.EffectivePriority
	case "max_issue_severity":
		return derefStr(pr.MaxIssueSeverity)
	case "security_arch_risk":
		return derefStr(pr.SecurityArchRisk)
	case "blast_radius":
		return derefStr(pr.BlastRadius)
	case "merge_risk":
		return derefStr(pr.MergeRisk)
	case "mergeable_state":
		return derefStr(pr.MergeableState)
	case "check_rollup_state":
		return derefStr(pr.CheckRollupState)
	case "change_type":
		return derefStr(pr.ChangeType)
	default:
		return ""
	}
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func matchClause(pr TriagePR, c PriorityRuleClause) bool {
	return evalCondition(RuleCondition{Field: c.Field, Op: c.Op, Value: c.Value}, pr, time.Now().UTC())
}

// CompilePriorityGuidance parses workspace natural-language priority instructions into deterministic
// structured PriorityRuleClauses cleanly without fabricating opaque LLM rules when syntax is explicit.
func CompilePriorityGuidance(raw string) []PriorityRuleClause {
	lines := strings.Split(raw, "\n")
	out := make([]PriorityRuleClause, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimLeft(line, "-*0123456789. "))
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		prio := string(PriorityP1)
		for _, candidate := range []string{"p0", "p1", "p2", "p3"} {
			if strings.Contains(lower, candidate) {
				prio = strings.ToUpper(candidate)
				break
			}
		}
		switch {
		case strings.Contains(lower, "security") || strings.Contains(lower, "auth") || strings.Contains(lower, "vuln"):
			out = append(out, PriorityRuleClause{
				Field: "security_arch_risk", Op: "in", Value: "high,critical",
				Priority: prio, Reason: line,
			})
		case strings.Contains(lower, "hotfix") || strings.Contains(lower, "release"):
			out = append(out, PriorityRuleClause{
				Field: "title", Op: "contains", Value: "hotfix",
				Priority: prio, Reason: line,
			})
		case strings.Contains(lower, "label:"):
			idx := strings.Index(lower, "label:")
			lbl := strings.Fields(lower[idx+len("label:"):])
			if len(lbl) > 0 {
				out = append(out, PriorityRuleClause{
					Field: "label", Op: "eq", Value: strings.Trim(lbl[0], `"'.,`),
					Priority: prio, Reason: line,
				})
			}
		case strings.Contains(lower, "path:"):
			idx := strings.Index(lower, "path:")
			tok := strings.Fields(line[idx+len("path:"):])
			if len(tok) > 0 {
				out = append(out, PriorityRuleClause{
					Field: "modified_path", Op: "matches_glob", Value: strings.Trim(tok[0], `"'.,`),
					Priority: prio, Reason: line,
				})
			}
		}
	}
	return out
}
