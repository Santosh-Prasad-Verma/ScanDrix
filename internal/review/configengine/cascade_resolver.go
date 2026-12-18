// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package configengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/domain"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
)

// AutoApproveKillSwitchActive hard-disables clean-PR automatic approval across all
// cascade tiers under P0-07 containment.
const AutoApproveKillSwitchActive = true

// CascadeResolver computes the final effective configuration by hierarchically merging
// Default -> Organization -> Team -> Repository -> In-Repo layers.
type CascadeResolver struct {
	provider IConfigPersistenceProvider
	parser   *InRepoConfigParser
}

// NewCascadeResolver constructs a cascade resolver.
func NewCascadeResolver(provider IConfigPersistenceProvider, parser *InRepoConfigParser) *CascadeResolver {
	if parser == nil {
		parser = NewInRepoConfigParser()
	}
	return &CascadeResolver{
		provider: provider,
		parser:   parser,
	}
}

// ResolveInput provides context keys for hierarchical resolution.
type ResolveInput struct {
	WorkspaceID  uuid.UUID
	RepositoryID uuid.UUID
	TeamID       *uuid.UUID
	InRepoConfig *InRepoConfiguration
}

// Resolve executes the full 5-tier configuration cascade and builds the inheritance audit trail.
func (r *CascadeResolver) Resolve(ctx context.Context, input ResolveInput) (CascadeResolutionResult, error) {
	result := CascadeResolutionResult{
		Config: domain.DefaultCodeReviewConfig(),
		AuditTrail: InheritanceAuditTrail{
			ReviewMode: CascadeConfigEntry[ReviewMode]{
				Value: ModeNormal,
				Scope: ScopeDefault,
			},
			Sensitivity: CascadeConfigEntry[ReviewSensitivity]{
				Value: SensitivityStandard,
				Scope: ScopeDefault,
			},
			MaxCommentsPerReview: CascadeConfigEntry[int]{
				Value: 15,
				Scope: ScopeDefault,
			},
			CommittableSuggestions: CascadeConfigEntry[bool]{
				Value: true,
				Scope: ScopeDefault,
			},
			RequireTicketContext: CascadeConfigEntry[bool]{
				Value: false,
				Scope: ScopeDefault,
			},
			AutoApproveCleanPRs: CascadeConfigEntry[bool]{
				Value: false,
				Scope: ScopeDefault,
			},
			EnableTraceDecisions: CascadeConfigEntry[bool]{
				Value: true,
				Scope: ScopeDefault,
			},
			IgnoredFilePatternsSources: make(map[string]ConfigScope),
			BranchFiltersSources:       make(map[string]ConfigScope),
			ResolvedAt:                 time.Now().UTC(),
		},
	}

	// 1. Organization Level
	if r.provider != nil && input.WorkspaceID != uuid.Nil {
		orgCfg, err := r.provider.GetOrganizationConfig(ctx, input.WorkspaceID)
		if err == nil && orgCfg != nil {
			r.applyConfigLayer(&result, *orgCfg, ScopeOrganization, input.WorkspaceID.String())
		} else if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("failed to fetch organization config: %v", err))
		}
	}

	// 2. Team Level (Explicit or look up repo team)
	var teamID *uuid.UUID = input.TeamID
	if teamID == nil && r.provider != nil && input.WorkspaceID != uuid.Nil && input.RepositoryID != uuid.Nil {
		foundTeam, err := r.provider.GetRepositoryTeamID(ctx, input.WorkspaceID, input.RepositoryID)
		if err == nil && foundTeam != nil {
			teamID = foundTeam
		}
	}

	if r.provider != nil && input.WorkspaceID != uuid.Nil && teamID != nil && *teamID != uuid.Nil {
		teamCfg, err := r.provider.GetTeamConfig(ctx, input.WorkspaceID, *teamID)
		if err == nil && teamCfg != nil {
			r.applyConfigLayer(&result, *teamCfg, ScopeTeam, teamID.String())
		} else if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("failed to fetch team config: %v", err))
		}
	}

	// 3. Repository Level
	if r.provider != nil && input.WorkspaceID != uuid.Nil && input.RepositoryID != uuid.Nil {
		repoCfg, err := r.provider.GetRepositoryConfig(ctx, input.WorkspaceID, input.RepositoryID)
		if err == nil && repoCfg != nil {
			r.applyConfigLayer(&result, *repoCfg, ScopeRepository, input.RepositoryID.String())
		} else if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("failed to fetch repository config: %v", err))
		}
	}

	// 4. In-Repo Level (.scandrix.yml / .scandrix/config.json)
	if input.InRepoConfig != nil {
		r.applyInRepoLayer(&result, input.InRepoConfig)
	}

	enforceCascadeKillSwitch(&result)
	return result, nil
}

func (r *CascadeResolver) applyConfigLayer(
	res *CascadeResolutionResult,
	layer domain.CodeReviewConfig,
	scope ConfigScope,
	sourceID string,
) {
	// Review Mode
	if layer.ReviewMode != "" {
		m := ReviewMode(strings.ToLower(string(layer.ReviewMode)))
		if m == ModeFast || m == ModeNormal || m == ModeDeep {
			res.Config.ReviewMode = layer.ReviewMode
			res.AuditTrail.ReviewMode = CascadeConfigEntry[ReviewMode]{
				Value:    m,
				Scope:    scope,
				SourceID: sourceID,
			}
		}
	}

	// Sensitivity
	if layer.Sensitivity != "" {
		s := ReviewSensitivity(strings.ToUpper(string(layer.Sensitivity)))
		res.Config.Sensitivity = layer.Sensitivity
		res.AuditTrail.Sensitivity = CascadeConfigEntry[ReviewSensitivity]{
			Value:    s,
			Scope:    scope,
			SourceID: sourceID,
		}
	}

	// Max Comments Per Review
	if layer.MaxSuggestions > 0 {
		res.Config.MaxSuggestions = layer.MaxSuggestions
		res.AuditTrail.MaxCommentsPerReview = CascadeConfigEntry[int]{
			Value:    layer.MaxSuggestions,
			Scope:    scope,
			SourceID: sourceID,
		}
	}

	// Review Options
	rOpts := layer.ReviewOptions
	if rOpts.Bug || rOpts.Security || rOpts.Performance || rOpts.Architecture || rOpts.BusinessLogic {
		res.Config.ReviewOptions = rOpts
	}

	// Flags (only override if explicitly customized)
	if layer.RequireTicketContext {
		res.Config.RequireTicketContext = true
		res.AuditTrail.RequireTicketContext = CascadeConfigEntry[bool]{
			Value:    true,
			Scope:    scope,
			SourceID: sourceID,
		}
	}

	// Committable suggestions toggle
	res.Config.EnableCommittableSuggestions = layer.EnableCommittableSuggestions
	res.AuditTrail.CommittableSuggestions = CascadeConfigEntry[bool]{
		Value:    layer.EnableCommittableSuggestions,
		Scope:    scope,
		SourceID: sourceID,
	}

	// BYOK Model Slot
	if layer.ByokModel != "" {
		res.Config.ByokModel = layer.ByokModel
	}
	if layer.ByokModelID != "" {
		res.Config.ByokModelID = layer.ByokModelID
	}
	if layer.ResolvedModelSlot != nil {
		res.Config.ResolvedModelSlot = layer.ResolvedModelSlot
	}

	// Ignored file patterns (Union set across layers)
	for _, p := range layer.IgnorePaths {
		clean := strings.TrimSpace(p)
		if clean != "" {
			if _, exists := res.AuditTrail.IgnoredFilePatternsSources[clean]; !exists {
				res.Config.IgnorePaths = append(res.Config.IgnorePaths, clean)
			}
			res.AuditTrail.IgnoredFilePatternsSources[clean] = scope
		}
	}

	// Base branches / included branches
	for _, b := range layer.BaseBranches {
		clean := strings.TrimSpace(b)
		if clean != "" {
			if _, exists := res.AuditTrail.BranchFiltersSources[clean]; !exists {
				res.Config.BaseBranches = append(res.Config.BaseBranches, clean)
			}
			res.AuditTrail.BranchFiltersSources[clean] = scope
		}
	}
}

func (r *CascadeResolver) applyInRepoLayer(
	res *CascadeResolutionResult,
	inRepo *InRepoConfiguration,
) {
	sourceID := ".scandrix"

	// Review Mode Override
	if inRepo.ReviewMode != nil {
		res.Config.ReviewMode = string(*inRepo.ReviewMode)
		res.AuditTrail.ReviewMode = CascadeConfigEntry[ReviewMode]{
			Value:    *inRepo.ReviewMode,
			Scope:    ScopeInRepo,
			SourceID: sourceID,
		}
	}

	// Sensitivity Override
	if inRepo.Sensitivity != nil {
		res.Config.Sensitivity = string(*inRepo.Sensitivity)
		res.AuditTrail.Sensitivity = CascadeConfigEntry[ReviewSensitivity]{
			Value:    *inRepo.Sensitivity,
			Scope:    ScopeInRepo,
			SourceID: sourceID,
		}
	}

	// Max Comments Per Review Override
	if inRepo.MaxCommentsPerReview != nil {
		res.Config.MaxSuggestions = *inRepo.MaxCommentsPerReview
		res.AuditTrail.MaxCommentsPerReview = CascadeConfigEntry[int]{
			Value:    *inRepo.MaxCommentsPerReview,
			Scope:    ScopeInRepo,
			SourceID: sourceID,
		}
	}

	// Review Options Override
	if inRepo.ReviewOptions != nil {
		res.Config.ReviewOptions = *inRepo.ReviewOptions
	}

	// Committable Suggestions
	if inRepo.CommittableSuggestions != nil {
		res.Config.EnableCommittableSuggestions = *inRepo.CommittableSuggestions
		res.AuditTrail.CommittableSuggestions = CascadeConfigEntry[bool]{
			Value:    *inRepo.CommittableSuggestions,
			Scope:    ScopeInRepo,
			SourceID: sourceID,
		}
	}

	// Require Ticket Context
	if inRepo.RequireTicketContext != nil {
		res.Config.RequireTicketContext = *inRepo.RequireTicketContext
		res.AuditTrail.RequireTicketContext = CascadeConfigEntry[bool]{
			Value:    *inRepo.RequireTicketContext,
			Scope:    ScopeInRepo,
			SourceID: sourceID,
		}
	}

	// Ignored File Patterns (Union with In-Repo)
	for _, p := range inRepo.IgnoredFilePatterns {
		clean := strings.TrimSpace(p)
		if clean != "" {
			if _, exists := res.AuditTrail.IgnoredFilePatternsSources[clean]; !exists {
				res.Config.IgnorePaths = append(res.Config.IgnorePaths, clean)
			}
			res.AuditTrail.IgnoredFilePatternsSources[clean] = ScopeInRepo
		}
	}

	// Included Branch Patterns
	for _, b := range inRepo.IncludedBranchPatterns {
		clean := strings.TrimSpace(b)
		if clean != "" {
			if _, exists := res.AuditTrail.BranchFiltersSources[clean]; !exists {
				res.Config.BaseBranches = append(res.Config.BaseBranches, clean)
			}
			res.AuditTrail.BranchFiltersSources[clean] = ScopeInRepo
		}
	}

	if len(inRepo.Profiles) > 0 {
		res.Profiles = append(res.Profiles, inRepo.Profiles...)
	}
}

// ApplySparseUIPatch merges dirty UI keys onto an existing UI patch while preserving untouched keys verbatim.
func ApplySparseUIPatch(existing *SparseUIConfigPatch, dirty SparseUIConfigPatch) SparseUIConfigPatch {
	merged := SparseUIConfigPatch{DirtyKeys: make(map[string]bool)}
	if existing != nil {
		merged = *existing
		merged.DirtyKeys = make(map[string]bool, len(existing.DirtyKeys))
		for k, v := range existing.DirtyKeys {
			merged.DirtyKeys[k] = v
		}
	}

	isDirty := func(key string, set bool) bool {
		if len(dirty.DirtyKeys) > 0 {
			return dirty.DirtyKeys[key]
		}
		return set
	}

	if isDirty("review_mode", dirty.ReviewMode != nil) && dirty.ReviewMode != nil {
		v := *dirty.ReviewMode
		merged.ReviewMode = &v
		merged.DirtyKeys["review_mode"] = true
	}
	if isDirty("sensitivity", dirty.Sensitivity != nil) && dirty.Sensitivity != nil {
		v := *dirty.Sensitivity
		merged.Sensitivity = &v
		merged.DirtyKeys["sensitivity"] = true
	}
	if isDirty("max_comments_per_review", dirty.MaxCommentsPerReview != nil) && dirty.MaxCommentsPerReview != nil {
		v := *dirty.MaxCommentsPerReview
		merged.MaxCommentsPerReview = &v
		merged.DirtyKeys["max_comments_per_review"] = true
	}
	if isDirty("committable_suggestions", dirty.CommittableSuggestions != nil) && dirty.CommittableSuggestions != nil {
		v := *dirty.CommittableSuggestions
		merged.CommittableSuggestions = &v
		merged.DirtyKeys["committable_suggestions"] = true
	}
	if isDirty("require_ticket_context", dirty.RequireTicketContext != nil) && dirty.RequireTicketContext != nil {
		v := *dirty.RequireTicketContext
		merged.RequireTicketContext = &v
		merged.DirtyKeys["require_ticket_context"] = true
	}
	if isDirty("auto_approve_clean_prs", dirty.AutoApproveCleanPRs != nil) && dirty.AutoApproveCleanPRs != nil {
		v := *dirty.AutoApproveCleanPRs
		merged.AutoApproveCleanPRs = &v
		merged.DirtyKeys["auto_approve_clean_prs"] = true
	}
	if isDirty("enable_trace_decisions", dirty.EnableTraceDecisions != nil) && dirty.EnableTraceDecisions != nil {
		v := *dirty.EnableTraceDecisions
		merged.EnableTraceDecisions = &v
		merged.DirtyKeys["enable_trace_decisions"] = true
	}
	if isDirty("byok_model", dirty.ByokModel != nil) && dirty.ByokModel != nil {
		v := *dirty.ByokModel
		merged.ByokModel = &v
		merged.DirtyKeys["byok_model"] = true
	}
	if isDirty("byok_model_id", dirty.ByokModelID != nil) && dirty.ByokModelID != nil {
		v := *dirty.ByokModelID
		merged.ByokModelID = &v
		merged.DirtyKeys["byok_model_id"] = true
	}
	if isDirty("ignore_paths", dirty.IgnorePaths != nil) && dirty.IgnorePaths != nil {
		copied := append([]string(nil), (*dirty.IgnorePaths)...)
		merged.IgnorePaths = &copied
		merged.DirtyKeys["ignore_paths"] = true
	}
	if isDirty("base_branches", dirty.BaseBranches != nil) && dirty.BaseBranches != nil {
		copied := append([]string(nil), (*dirty.BaseBranches)...)
		merged.BaseBranches = &copied
		merged.DirtyKeys["base_branches"] = true
	}
	if isDirty("review_options", dirty.ReviewOptions != nil) && dirty.ReviewOptions != nil {
		v := *dirty.ReviewOptions
		merged.ReviewOptions = &v
		merged.DirtyKeys["review_options"] = true
	}
	return merged
}

// ResolveSevenStep resolves the 7-tier hierarchy:
// Workspace Lock -> Org Override -> Repo UI -> Repo YAML/TS -> Central Config -> Team -> Defaults.
func (r *CascadeResolver) ResolveSevenStep(ctx context.Context, input SevenStepResolveInput) (CascadeResolutionResult, error) {
	result := CascadeResolutionResult{
		Config: domain.DefaultCodeReviewConfig(),
		AuditTrail: InheritanceAuditTrail{
			ReviewMode:                 CascadeConfigEntry[ReviewMode]{Value: ModeNormal, Scope: ScopeDefault},
			Sensitivity:                CascadeConfigEntry[ReviewSensitivity]{Value: SensitivityStandard, Scope: ScopeDefault},
			MaxCommentsPerReview:       CascadeConfigEntry[int]{Value: 15, Scope: ScopeDefault},
			CommittableSuggestions:     CascadeConfigEntry[bool]{Value: true, Scope: ScopeDefault},
			RequireTicketContext:       CascadeConfigEntry[bool]{Value: false, Scope: ScopeDefault},
			AutoApproveCleanPRs:        CascadeConfigEntry[bool]{Value: false, Scope: ScopeDefault},
			EnableTraceDecisions:       CascadeConfigEntry[bool]{Value: true, Scope: ScopeDefault},
			IgnoredFilePatternsSources: make(map[string]ConfigScope),
			BranchFiltersSources:       make(map[string]ConfigScope),
			ResolvedAt:                 time.Now().UTC(),
		},
		ScopedRules: append([]ScopedRuleFile(nil), input.ScopedRules...),
	}

	var extProvider SevenStepConfigProvider
	if sp, ok := r.provider.(SevenStepConfigProvider); ok {
		extProvider = sp
	}

	// Step 1 (lowest above Defaults): Central Config
	centralCfg := input.CentralConfig
	if centralCfg == nil && extProvider != nil && input.WorkspaceID != uuid.Nil {
		loaded, err := extProvider.GetCentralRepoConfig(ctx, input.WorkspaceID)
		if err == nil {
			centralCfg = loaded
		}
	}
	if centralCfg != nil {
		r.applyInRepoWithScope(&result, centralCfg, ScopeCentralConfig, "central-config")
	}

	// Step 2: Optional Team config
	teamID := input.TeamID
	if teamID == nil && r.provider != nil && input.WorkspaceID != uuid.Nil && input.RepositoryID != uuid.Nil {
		if found, err := r.provider.GetRepositoryTeamID(ctx, input.WorkspaceID, input.RepositoryID); err == nil {
			teamID = found
		}
	}
	if r.provider != nil && input.WorkspaceID != uuid.Nil && teamID != nil && *teamID != uuid.Nil {
		if teamCfg, err := r.provider.GetTeamConfig(ctx, input.WorkspaceID, *teamID); err == nil && teamCfg != nil {
			r.applyConfigLayer(&result, *teamCfg, ScopeTeam, teamID.String())
		}
	}

	// Step 3: Resolve Repo YAML / TS / remote_config (+ protected branch enforcement)
	lockCfg := input.WorkspaceLock
	if lockCfg == nil && extProvider != nil && input.WorkspaceID != uuid.Nil {
		if loaded, err := extProvider.GetWorkspaceLockConfig(ctx, input.WorkspaceID); err == nil {
			lockCfg = loaded
		}
	}

	repoInRepo := input.InRepoConfig
	inRepoScope := ScopeInRepo
	inRepoSource := ".scandrix.yml"

	if len(input.InRepoTSRaw) > 0 {
		tsPath := input.InRepoTSPath
		if tsPath == "" {
			tsPath = ".scandrix/config.ts"
		}
		parsedTS, warnings, err := r.parser.EvaluateTSConfig(ctx, tsPath, input.InRepoTSRaw, input.TSSandboxRunner)
		result.Warnings = append(result.Warnings, warnings...)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("ignored invalid TS config %s: %v", tsPath, err))
		} else {
			repoInRepo = parsedTS
			inRepoScope = ScopeRepoTS
			inRepoSource = tsPath
		}
	}

	if repoInRepo != nil && strings.TrimSpace(repoInRepo.RemoteConfigURL) != "" {
		remoteCfg, warnings, err := r.parser.FetchRemoteConfig(ctx, repoInRepo.RemoteConfigURL, &http.Client{Timeout: 5 * time.Second})
		result.Warnings = append(result.Warnings, warnings...)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("failed remote_config fetch (%s): %v", repoInRepo.RemoteConfigURL, err))
		} else if remoteCfg != nil {
			// Remote config provides baseline underneath direct local overrides inside repoInRepo.
			r.applyInRepoWithScope(&result, remoteCfg, ScopeCentralConfig, repoInRepo.RemoteConfigURL)
		}
	}

	// If workspace enforces protected-branch reads for locked policy keys and PR comes from another branch,
	// read protected branch in-repo config first for safety, then block feature branch relaxation on locked keys.
	protectedBranch := input.ProtectedBranch
	if protectedBranch == "" && lockCfg != nil {
		protectedBranch = lockCfg.ProtectedBranch
	}
	onUnprotectedBranch := protectedBranch != "" && input.SourceBranch != "" && !strings.EqualFold(input.SourceBranch, protectedBranch)
	if lockCfg != nil && lockCfg.EnforceProtectedBranch && onUnprotectedBranch && input.ProtectedInRepoConfig != nil {
		r.applyInRepoWithScope(&result, input.ProtectedInRepoConfig, ScopeInRepo, "protected:"+protectedBranch)
		if repoInRepo != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("protected branch policy active on %s; branch %s cannot alter locked keys", protectedBranch, input.SourceBranch))
		}
	}
	if repoInRepo != nil {
		r.applyInRepoWithScope(&result, repoInRepo, inRepoScope, inRepoSource)
	}

	// Subdirectory configs inside repo (sorted shallowest-to-deepest)
	if len(input.SubdirConfigs) > 0 {
		sorted := append([]SubdirScopedConfig(nil), input.SubdirConfigs...)
		sort.Slice(sorted, func(i, j int) bool {
			return strings.Count(sorted[i].ScopeDir, "/") < strings.Count(sorted[j].ScopeDir, "/")
		})
		for _, sc := range sorted {
			if sc.Config != nil && len(sc.Config.Profiles) > 0 {
				result.Profiles = append(result.Profiles, sc.Config.Profiles...)
			}
		}
	}

	// Step 4: Repo UI sparse dirty patch (+ legacy GetRepositoryConfig if provided)
	if r.provider != nil && input.WorkspaceID != uuid.Nil && input.RepositoryID != uuid.Nil {
		if repoCfg, err := r.provider.GetRepositoryConfig(ctx, input.WorkspaceID, input.RepositoryID); err == nil && repoCfg != nil {
			r.applyConfigLayer(&result, *repoCfg, ScopeRepository, input.RepositoryID.String())
		}
	}
	uiPatch := input.RepoUIPatch
	if uiPatch == nil && extProvider != nil && input.WorkspaceID != uuid.Nil && input.RepositoryID != uuid.Nil {
		if loaded, err := extProvider.GetRepoSparseUIConfig(ctx, input.WorkspaceID, input.RepositoryID); err == nil {
			uiPatch = loaded
		}
	}
	if uiPatch != nil {
		r.applySparseUIPatchLayer(&result, *uiPatch, ScopeRepoUI, input.RepositoryID.String())
	}

	// Step 5: Org Override
	orgOverride := input.OrgOverride
	if orgOverride == nil && r.provider != nil && input.WorkspaceID != uuid.Nil {
		if loaded, err := r.provider.GetOrganizationConfig(ctx, input.WorkspaceID); err == nil {
			orgOverride = loaded
		}
	}
	if orgOverride != nil {
		r.applyConfigLayer(&result, *orgOverride, ScopeOrgOverride, input.WorkspaceID.String())
	}

	// Step 6 (highest priority): Workspace Lock
	if lockCfg != nil {
		r.applyWorkspaceLock(&result, *lockCfg, input.WorkspaceID.String())
		result.LockedKeys = append([]string(nil), lockCfg.LockedKeys...)
	}

	snapshot := BuildConfigSnapshot(input.WorkspaceID, optionalUUID(input.RepositoryID), input.ReviewID, input.IDEReviewID, result, input.SourceBranch, protectedBranch)
	result.SnapshotHash = snapshot.ConfigHash
	if input.PersistSnapshot && extProvider != nil && input.WorkspaceID != uuid.Nil {
		if err := extProvider.SaveConfigSnapshot(ctx, snapshot); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("failed persisting config snapshot: %v", err))
		}
	}

	enforceCascadeKillSwitch(&result)
	return result, nil
}

func enforceCascadeKillSwitch(res *CascadeResolutionResult) {
	if !AutoApproveKillSwitchActive || res == nil {
		return
	}
	if res.AuditTrail.AutoApproveCleanPRs.Value {
		res.Warnings = append(res.Warnings, "auto_approve_clean_prs forced to false by P0-07 security kill switch")
	}
	res.AuditTrail.AutoApproveCleanPRs = CascadeConfigEntry[bool]{
		Value:    false,
		Scope:    ScopeWorkspaceLock,
		SourceID: "p0-07-kill-switch",
	}
}

func (r *CascadeResolver) applyInRepoWithScope(res *CascadeResolutionResult, inRepo *InRepoConfiguration, scope ConfigScope, sourceID string) {
	if inRepo == nil {
		return
	}
	if inRepo.ReviewMode != nil {
		res.Config.ReviewMode = string(*inRepo.ReviewMode)
		res.AuditTrail.ReviewMode = CascadeConfigEntry[ReviewMode]{Value: *inRepo.ReviewMode, Scope: scope, SourceID: sourceID}
	}
	if inRepo.Sensitivity != nil {
		res.Config.Sensitivity = string(*inRepo.Sensitivity)
		res.AuditTrail.Sensitivity = CascadeConfigEntry[ReviewSensitivity]{Value: *inRepo.Sensitivity, Scope: scope, SourceID: sourceID}
	}
	if inRepo.MaxCommentsPerReview != nil {
		res.Config.MaxSuggestions = *inRepo.MaxCommentsPerReview
		res.AuditTrail.MaxCommentsPerReview = CascadeConfigEntry[int]{Value: *inRepo.MaxCommentsPerReview, Scope: scope, SourceID: sourceID}
	}
	if inRepo.ReviewOptions != nil {
		res.Config.ReviewOptions = *inRepo.ReviewOptions
	}
	if inRepo.CommittableSuggestions != nil {
		res.Config.EnableCommittableSuggestions = *inRepo.CommittableSuggestions
		res.AuditTrail.CommittableSuggestions = CascadeConfigEntry[bool]{Value: *inRepo.CommittableSuggestions, Scope: scope, SourceID: sourceID}
	}
	if inRepo.RequireTicketContext != nil {
		res.Config.RequireTicketContext = *inRepo.RequireTicketContext
		res.AuditTrail.RequireTicketContext = CascadeConfigEntry[bool]{Value: *inRepo.RequireTicketContext, Scope: scope, SourceID: sourceID}
	}
	if inRepo.AutoApproveCleanPRs != nil {
		if !AutoApproveKillSwitchActive {
			res.AuditTrail.AutoApproveCleanPRs = CascadeConfigEntry[bool]{Value: *inRepo.AutoApproveCleanPRs, Scope: scope, SourceID: sourceID}
		} else if *inRepo.AutoApproveCleanPRs {
			res.Warnings = append(res.Warnings, "ignored auto_approve_clean_prs=true in repo config under P0-07 kill switch")
		}
	}
	if strings.TrimSpace(inRepo.SecurityRiskInstructions) != "" {
		res.Config.SecurityRiskInstructions = strings.TrimSpace(inRepo.SecurityRiskInstructions)
	} else if inRepo.Reviews != nil && strings.TrimSpace(inRepo.Reviews.SecurityRiskInstructions) != "" {
		res.Config.SecurityRiskInstructions = strings.TrimSpace(inRepo.Reviews.SecurityRiskInstructions)
	}
	for _, p := range inRepo.IgnoredFilePatterns {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		if _, exists := res.AuditTrail.IgnoredFilePatternsSources[clean]; !exists {
			res.Config.IgnorePaths = append(res.Config.IgnorePaths, clean)
		}
		res.AuditTrail.IgnoredFilePatternsSources[clean] = scope
	}
	for _, b := range inRepo.IncludedBranchPatterns {
		clean := strings.TrimSpace(b)
		if clean == "" {
			continue
		}
		if _, exists := res.AuditTrail.BranchFiltersSources[clean]; !exists {
			res.Config.BaseBranches = append(res.Config.BaseBranches, clean)
		}
		res.AuditTrail.BranchFiltersSources[clean] = scope
	}
	if len(inRepo.Profiles) > 0 {
		res.Profiles = append(res.Profiles, inRepo.Profiles...)
	}
}

func (r *CascadeResolver) applySparseUIPatchLayer(res *CascadeResolutionResult, patch SparseUIConfigPatch, scope ConfigScope, sourceID string) {
	isSet := func(key string, ptrNotNil bool) bool {
		if len(patch.DirtyKeys) > 0 {
			return patch.DirtyKeys[key] && ptrNotNil
		}
		return ptrNotNil
	}
	if isSet("review_mode", patch.ReviewMode != nil) {
		res.Config.ReviewMode = string(*patch.ReviewMode)
		res.AuditTrail.ReviewMode = CascadeConfigEntry[ReviewMode]{Value: *patch.ReviewMode, Scope: scope, SourceID: sourceID}
	}
	if isSet("sensitivity", patch.Sensitivity != nil) {
		res.Config.Sensitivity = string(*patch.Sensitivity)
		res.AuditTrail.Sensitivity = CascadeConfigEntry[ReviewSensitivity]{Value: *patch.Sensitivity, Scope: scope, SourceID: sourceID}
	}
	if isSet("max_comments_per_review", patch.MaxCommentsPerReview != nil) {
		res.Config.MaxSuggestions = *patch.MaxCommentsPerReview
		res.AuditTrail.MaxCommentsPerReview = CascadeConfigEntry[int]{Value: *patch.MaxCommentsPerReview, Scope: scope, SourceID: sourceID}
	}
	if isSet("committable_suggestions", patch.CommittableSuggestions != nil) {
		res.Config.EnableCommittableSuggestions = *patch.CommittableSuggestions
		res.AuditTrail.CommittableSuggestions = CascadeConfigEntry[bool]{Value: *patch.CommittableSuggestions, Scope: scope, SourceID: sourceID}
	}
	if isSet("require_ticket_context", patch.RequireTicketContext != nil) {
		res.Config.RequireTicketContext = *patch.RequireTicketContext
		res.AuditTrail.RequireTicketContext = CascadeConfigEntry[bool]{Value: *patch.RequireTicketContext, Scope: scope, SourceID: sourceID}
	}
	if isSet("auto_approve_clean_prs", patch.AutoApproveCleanPRs != nil) {
		if !AutoApproveKillSwitchActive {
			res.AuditTrail.AutoApproveCleanPRs = CascadeConfigEntry[bool]{Value: *patch.AutoApproveCleanPRs, Scope: scope, SourceID: sourceID}
		} else if *patch.AutoApproveCleanPRs {
			res.Warnings = append(res.Warnings, "ignored auto_approve_clean_prs=true in repo UI patch under P0-07 kill switch")
		}
	}
	if isSet("byok_model", patch.ByokModel != nil) {
		res.Config.ByokModel = *patch.ByokModel
	}
	if isSet("byok_model_id", patch.ByokModelID != nil) {
		res.Config.ByokModelID = *patch.ByokModelID
	}
	if isSet("review_options", patch.ReviewOptions != nil) {
		res.Config.ReviewOptions = *patch.ReviewOptions
	}
	if isSet("ignore_paths", patch.IgnorePaths != nil) {
		for _, p := range *patch.IgnorePaths {
			clean := strings.TrimSpace(p)
			if clean == "" {
				continue
			}
			if _, exists := res.AuditTrail.IgnoredFilePatternsSources[clean]; !exists {
				res.Config.IgnorePaths = append(res.Config.IgnorePaths, clean)
			}
			res.AuditTrail.IgnoredFilePatternsSources[clean] = scope
		}
	}
	if isSet("base_branches", patch.BaseBranches != nil) {
		for _, b := range *patch.BaseBranches {
			clean := strings.TrimSpace(b)
			if clean == "" {
				continue
			}
			if _, exists := res.AuditTrail.BranchFiltersSources[clean]; !exists {
				res.Config.BaseBranches = append(res.Config.BaseBranches, clean)
			}
			res.AuditTrail.BranchFiltersSources[clean] = scope
		}
	}
}

func (r *CascadeResolver) applyWorkspaceLock(res *CascadeResolutionResult, lock LockedPolicySettings, sourceID string) {
	lockedSet := make(map[string]bool, len(lock.LockedKeys))
	for _, k := range lock.LockedKeys {
		lockedSet[strings.ToLower(strings.TrimSpace(k))] = true
	}
	allLocked := len(lockedSet) == 0
	isLocked := func(key string) bool {
		return allLocked || lockedSet[key]
	}
	if isLocked("review_mode") && lock.Config.ReviewMode != "" {
		res.Config.ReviewMode = lock.Config.ReviewMode
		res.AuditTrail.ReviewMode = CascadeConfigEntry[ReviewMode]{
			Value:    ReviewMode(strings.ToLower(lock.Config.ReviewMode)),
			Scope:    ScopeWorkspaceLock,
			SourceID: sourceID,
		}
	}
	if isLocked("sensitivity") && lock.Config.Sensitivity != "" {
		res.Config.Sensitivity = lock.Config.Sensitivity
		res.AuditTrail.Sensitivity = CascadeConfigEntry[ReviewSensitivity]{
			Value:    ReviewSensitivity(strings.ToUpper(lock.Config.Sensitivity)),
			Scope:    ScopeWorkspaceLock,
			SourceID: sourceID,
		}
	}
	if isLocked("max_comments_per_review") && lock.Config.MaxSuggestions > 0 {
		res.Config.MaxSuggestions = lock.Config.MaxSuggestions
		res.AuditTrail.MaxCommentsPerReview = CascadeConfigEntry[int]{
			Value:    lock.Config.MaxSuggestions,
			Scope:    ScopeWorkspaceLock,
			SourceID: sourceID,
		}
	}
	if isLocked("committable_suggestions") {
		res.Config.EnableCommittableSuggestions = lock.Config.EnableCommittableSuggestions
		res.AuditTrail.CommittableSuggestions = CascadeConfigEntry[bool]{
			Value:    lock.Config.EnableCommittableSuggestions,
			Scope:    ScopeWorkspaceLock,
			SourceID: sourceID,
		}
	}
	if isLocked("require_ticket_context") && lock.Config.RequireTicketContext {
		res.Config.RequireTicketContext = true
		res.AuditTrail.RequireTicketContext = CascadeConfigEntry[bool]{
			Value:    true,
			Scope:    ScopeWorkspaceLock,
			SourceID: sourceID,
		}
	}
	for _, p := range lock.Config.IgnorePaths {
		clean := strings.TrimSpace(p)
		if clean == "" {
			continue
		}
		if _, exists := res.AuditTrail.IgnoredFilePatternsSources[clean]; !exists {
			res.Config.IgnorePaths = append(res.Config.IgnorePaths, clean)
		}
		res.AuditTrail.IgnoredFilePatternsSources[clean] = ScopeWorkspaceLock
	}
}

// ResolveScopedRulesForPath returns `.scandrix/rules/` entries applicable to targetPath ordered shallow-to-deep.
func ResolveScopedRulesForPath(rules []ScopedRuleFile, targetPath string) []ScopedRuleFile {
	cleanTarget := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(targetPath)), "./")
	cleanTarget = strings.TrimPrefix(cleanTarget, "/")
	if cleanTarget == "" || len(rules) == 0 {
		return nil
	}
	var matched []ScopedRuleFile
	for _, rule := range rules {
		scopeDir := strings.Trim(filepath.ToSlash(rule.ScopeDir), "/")
		if scopeDir != "" && scopeDir != "." {
			if cleanTarget != scopeDir && !strings.HasPrefix(cleanTarget, scopeDir+"/") {
				continue
			}
		}
		if len(rule.ApplyToGlobs) > 0 {
			globOK := false
			for _, g := range rule.ApplyToGlobs {
				if utils.MatchDoublestarGlob(strings.TrimPrefix(g, "./"), cleanTarget) {
					globOK = true
					break
				}
			}
			if !globOK {
				continue
			}
		}
		matched = append(matched, rule)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		di := scopeDepth(matched[i].ScopeDir)
		dj := scopeDepth(matched[j].ScopeDir)
		if di != dj {
			return di < dj
		}
		return matched[i].FilePath < matched[j].FilePath
	})
	return matched
}

func scopeDepth(scopeDir string) int {
	clean := strings.Trim(filepath.ToSlash(scopeDir), "/")
	if clean == "" || clean == "." {
		return 0
	}
	return strings.Count(clean, "/") + 1
}

// BuildConfigSnapshot materializes a deterministic SHA-256 hashed snapshot record for auditability.
func BuildConfigSnapshot(
	wsID uuid.UUID,
	repoID, reviewID, ideReviewID *uuid.UUID,
	res CascadeResolutionResult,
	sourceBranch, protectedBranch string,
) ConfigSnapshotRecord {
	canonical, _ := json.Marshal(struct {
		Config     domain.CodeReviewConfig `json:"config"`
		AuditTrail InheritanceAuditTrail   `json:"audit_trail"`
		LockedKeys []string                `json:"locked_keys,omitempty"`
	}{
		Config:     res.Config,
		AuditTrail: res.AuditTrail,
		LockedKeys: res.LockedKeys,
	})
	sum := sha256.Sum256(canonical)
	return ConfigSnapshotRecord{
		ID:               uuid.New(),
		WorkspaceID:      wsID,
		RepositoryID:     repoID,
		ReviewID:         reviewID,
		IDEReviewID:      ideReviewID,
		ConfigHash:       hex.EncodeToString(sum[:]),
		EffectiveConfig:  res.Config,
		AuditTrail:       res.AuditTrail,
		LockedKeys:       append([]string(nil), res.LockedKeys...),
		SubdirRulesCount: len(res.ScopedRules),
		SourceBranch:     sourceBranch,
		ProtectedBranch:  protectedBranch,
		CreatedAt:        time.Now().UTC(),
	}
}

func optionalUUID(id uuid.UUID) *uuid.UUID {
	if id == uuid.Nil {
		return nil
	}
	c := id
	return &c
}
