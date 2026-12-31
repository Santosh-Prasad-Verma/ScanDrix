// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	agentSkills "github.com/scandrix/backend/internal/agents/skills"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/sandbox/previewdast"
	"github.com/scandrix/backend/internal/scan"
	"github.com/scandrix/backend/internal/security/sbom"
	"github.com/scandrix/backend/internal/security/surface"
	"github.com/scandrix/backend/internal/security/threatmodel"
	"github.com/scandrix/backend/pkg/models"
)

type deepScanStore interface {
	GetSecurityScan(ctx context.Context, wsID, scanID uuid.UUID) (*database.SecurityScanRecord, error)
	UpdateSecurityScanResultWithThreatModel(
		ctx context.Context,
		wsID, scanID uuid.UUID,
		status string,
		commitSha *string,
		coverageJSON, threatModelJSON, outcomeJSON []byte,
		spendUsd float64,
		inputTokens, outputTokens int64,
		requests int,
		errMessage *string,
	) error
	UpsertSecurityScanIssue(
		ctx context.Context,
		wsID, repoID, scanID uuid.UUID,
		title, description, filePath string,
		startLine, endLine int,
		severity, category, remediation, fingerprint string,
		metadataJSON []byte,
	) error
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	GetRepositorySecurityLedger(ctx context.Context, wsID, repoID uuid.UUID) (*database.RepositorySecurityLedgerRecord, error)
	UpsertRepositorySecurityLedger(
		ctx context.Context,
		wsID, repoID, scanID uuid.UUID,
		targetKey string,
		threatModelJSON, coverageLedgerJSON []byte,
	) error
}

// ExecuteDeepSecurityScan runs a threat-model and coverage-ledger driven whole-repository Deep Scan
// via the configured SCM adapter, static RepositoryScanner rules, and playbook-guided LLM audit.
func ExecuteDeepSecurityScan(
	ctx context.Context,
	repo *database.Repository,
	scmResolver *SCMContextResolver,
	llmGw *llm.Gateway,
	wsID, repoID, scanID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
) {
	if repo == nil {
		return
	}
	runCtx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	if scmResolver == nil {
		msg := "SCM provider integration is not wired on this deployment"
		_ = repo.UpdateSecurityScanResult(runCtx, wsID, scanID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
		return
	}

	scmCtx, err := scmResolver.Resolve(runCtx, wsID, repoID)
	if err != nil {
		msg := err.Error()
		_ = repo.UpdateSecurityScanResult(runCtx, wsID, scanID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
		return
	}

	executeDeepSecurityScanWithContext(runCtx, repo, scmCtx, llmGw, wsID, repoID, scanID, mode, modelID, maxUsd, maxTokens)
}

func executeDeepSecurityScanWithContext(
	runCtx context.Context,
	store deepScanStore,
	scmCtx *ResolvedSCMContext,
	llmGw *llm.Gateway,
	wsID, repoID, scanID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
) {
	if store == nil || scmCtx == nil || scmCtx.Adapter == nil {
		return
	}

	treeItems, err := scmCtx.Adapter.GetRepositoryTree(runCtx, scmCtx.OrgData, scmCtx.Descriptor.FullName)
	if err != nil {
		msg := fmt.Sprintf("failed reading repository tree: %v", err)
		_ = store.UpdateSecurityScanResultWithThreatModel(runCtx, wsID, scanID, "failed", nil, nil, nil, nil, 0, 0, 0, 0, &msg)
		return
	}

	ledger, priorThreatModel := loadRepositorySecurityBaseline(runCtx, store, wsID, repoID, scmCtx.Descriptor.FullName)
	maxFiles := 120
	isFullMode := strings.EqualFold(mode, "full")
	if isFullMode {
		maxFiles = 200
	}

	plan, langSet, allCandidates := planDeepScanCandidates(treeItems, ledger, maxFiles, isFullMode)
	selectedPaths := make([]string, 0, len(plan.Selected))
	candByPath := make(map[string]scan.RepoFileCandidate, len(plan.Selected))
	for _, c := range plan.Selected {
		selectedPaths = append(selectedPaths, c.Path)
	}
	for _, c := range allCandidates {
		candByPath[c.Path] = c
	}
	// Prioritize remainingPaths and preserve prior checkpoint stats when resuming a parent scan
	var prevCP scan.ScanCheckpointState
	var parentScanRef string
	if curScan, sErr := store.GetSecurityScan(runCtx, wsID, scanID); sErr == nil && curScan != nil {
		if curScan.ParentScanID != nil {
			parentScanRef = *curScan.ParentScanID
		}
		if len(curScan.CheckpointState) > 0 {
			if uErr := json.Unmarshal(curScan.CheckpointState, &prevCP); uErr == nil && len(prevCP.RemainingPaths) > 0 {
				seenSel := make(map[string]bool)
				for _, ep := range prevCP.ExaminedFiles {
					seenSel[ep] = true
				}
				var resumed []string
				for _, p := range prevCP.RemainingPaths {
					if len(resumed) >= maxFiles {
						break
					}
					if !seenSel[p] {
						seenSel[p] = true
						resumed = append(resumed, p)
					}
				}
				for _, p := range selectedPaths {
					if len(resumed) >= maxFiles {
						break
					}
					if !seenSel[p] {
						seenSel[p] = true
						resumed = append(resumed, p)
					}
				}
				if len(resumed) > 0 {
					selectedPaths = resumed
				}
			}
		}
	}

	ref := "main"
	if scmCtx.Tracked != nil && strings.TrimSpace(scmCtx.Tracked.DefaultBranch) != "" {
		ref = scmCtx.Tracked.DefaultBranch
	}

	examinedFiles, scannedFiles, fileContents := fetchDeepScanFiles(runCtx, scmCtx, ref, selectedPaths, repoID)
	recordUnfetchedCandidates(ledger, selectedPaths, fileContents, candByPath, scanID.String())

	var activeLearningsByFP map[string]scan.SecurityLearning
	var activeLearningsByRule map[string]scan.SecurityLearning
	if dbRepo, ok := store.(*database.Repository); ok && dbRepo != nil && dbRepo.Client() != nil {
		if surfStore := surface.NewStore(dbRepo.Client()); surfStore != nil {
			if ls, lErr := surfStore.ListLearnings(runCtx, wsID, repoID); lErr == nil && len(ls) > 0 {
				activeLearningsByFP = make(map[string]scan.SecurityLearning, len(ls))
				activeLearningsByRule = make(map[string]scan.SecurityLearning, len(ls))
				for _, l := range ls {
					if l.Status != "active" {
						continue
					}
					if l.FindingFingerprint != "" {
						activeLearningsByFP[l.FindingFingerprint] = l
					}
					if l.FilePath != "" && l.RuleID != "" {
						activeLearningsByRule[l.FilePath+"::"+l.RuleID] = l
					}
				}
			}
		}
	}

	findingsCountBySev := map[string]int{"critical": 0, "high": 0, "medium": 0, "low": 0}
	suppressedByLearnings := 0
	fileFindings := make(map[string][]string)
	upsertFinding := func(filePath, title, description, remediation, sev, cwe, vulnClass string, startLine, endLine int) {
		sevLower := strings.ToLower(strings.TrimSpace(sev))
		switch sevLower {
		case "critical", "high", "medium", "low":
		default:
			sevLower = "medium"
		}
		stableTag := strings.TrimSpace(vulnClass)
		if stableTag == "" {
			stableTag = strings.TrimSpace(cwe)
		}
		if stableTag == "" {
			stableTag = strings.TrimSpace(sevLower)
		}
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%s", repoID.String(), filePath, stableTag, strings.TrimSpace(title))))
		fp := hex.EncodeToString(sum[:16])

		// Check isolated security_learnings suppression before re-opening (suppressed only when ast_hash unchanged)
		if len(activeLearningsByFP) > 0 || len(activeLearningsByRule) > 0 {
			fileBody := fileContents[filePath]
			curASTHash := ""
			if fileBody != "" {
				curASTHash = scan.NormalizedASTHash(filePath, fileBody)
			}
			if lr, ok := activeLearningsByFP[fp]; ok && (lr.ASTHash == "" || curASTHash == "" || lr.ASTHash == curASTHash) {
				suppressedByLearnings++
				return
			}
			if lr, ok := activeLearningsByRule[filePath+"::"+cwe]; ok && (lr.ASTHash == "" || curASTHash == "" || lr.ASTHash == curASTHash) {
				suppressedByLearnings++
				return
			}
		}

		findingsCountBySev[sevLower]++
		if filePath != "" {
			tag := strings.TrimSpace(cwe)
			if tag == "" {
				tag = strings.TrimSpace(vulnClass)
			}
			if tag == "" {
				tag = strings.ToUpper(sevLower)
			}
			fileFindings[filePath] = append(fileFindings[filePath], fmt.Sprintf("%s (%s:%d)", title, tag, startLine))
		}
		metaBytes, _ := json.Marshal(map[string]any{
			"cwe":                cwe,
			"vulnerabilityClass": vulnClass,
		})
		_ = store.UpsertSecurityScanIssue(
			runCtx, wsID, repoID, scanID,
			title, description, filePath, startLine, endLine,
			strings.ToUpper(sevLower), "security", remediation, fp, metaBytes,
		)
	}

	// 1. Sandboxed Deterministic Scanners (Semgrep, Gitleaks, Trivy when installed) + Native Rules + Source-to-Sink Taint Agents
	staticMode := scan.ModeSecurity
	if isFullMode {
		staticMode = scan.ModeDeep
	}
	detFindings, engineTelemetry := scan.RunDeterministicEngines(runCtx, scannedFiles, staticMode, nil)
	for _, f := range detFindings {
		upsertFinding(
			f.FilePath, f.Title, f.Description, f.Remediation,
			string(f.Severity), f.RuleID, f.Category,
			f.StartLine, f.EndLine,
		)
	}

	// 2. Build/refresh repository threat model across prioritized files
	threatReport := buildMergedThreatModel(scmCtx.Descriptor.FullName, fileContents, priorThreatModel, scanID.String())

	// 3. Playbook- & ThreatModel-guided LLM Deep Security Audit batches
	llmStats, llmAuditedFiles, batchFailureReasons, llmUnavailableReason, abortErr := runDeepScanLLMAudit(
		runCtx, store, scmCtx, llmGw, wsID, scanID, mode, modelID, maxUsd, maxTokens,
		scannedFiles, threatReport, ledger, upsertFinding,
	)
	if abortErr != nil {
		msg := abortErr.Error()
		_ = store.UpdateSecurityScanResultWithThreatModel(runCtx, wsID, scanID, "failed", nil, nil, nil, nil, 0, 0, 0, 0, &msg)
		return
	}

	// 3b. Optional allowlisted preview/staging DAST verification
	dastRes := runConfiguredPreviewDAST(
		runCtx, store, wsID, repoID, scanID, scmCtx.Descriptor.FullName, upsertFinding,
	)

	// 4. Reconcile per-file scan outcomes into RepoCoverageLedger
	reconcileScannedFilesIntoLedger(
		ledger, examinedFiles, candByPath, fileFindings,
		llmAuditedFiles, batchFailureReasons, llmUnavailableReason, scanID.String(),
	)

	languages := make([]string, 0, len(langSet))
	for l := range langSet {
		languages = append(languages, l)
	}
	sort.Strings(languages)

	threatModelBytes, _ := json.Marshal(threatReport)
	coverageLedgerBytes, _ := json.Marshal(ledger)
	coverageBytes, _ := json.Marshal(ledger.BuildTelemetrySummary(plan, examinedFiles, languages, threatReport))

	outcomePayload := map[string]any{
		"critical":              findingsCountBySev["critical"],
		"high":                  findingsCountBySev["high"],
		"medium":                findingsCountBySev["medium"],
		"low":                   findingsCountBySev["low"],
		"suppressedByLearnings": suppressedByLearnings,
	}
	if llmUnavailableReason != "" {
		outcomePayload["llmAuditUnavailableReason"] = llmUnavailableReason
	}
	if len(engineTelemetry) > 0 {
		outcomePayload["engineTelemetry"] = engineTelemetry
	}
	if dastRes != nil {
		outcomePayload["dastStatus"] = dastRes.Status
		if dastRes.UnavailableReason != "" {
			outcomePayload["dastUnavailableReason"] = dastRes.UnavailableReason
		}
		if len(dastRes.Findings) > 0 {
			outcomePayload["dastFindings"] = len(dastRes.Findings)
		}
	}
	outcomeBytes, _ := json.Marshal(outcomePayload)

	_ = store.UpdateSecurityScanResultWithThreatModel(
		runCtx, wsID, scanID, llmStats.finalStatus, nil,
		coverageBytes, threatModelBytes, outcomeBytes,
		llmStats.totalSpendUSD, llmStats.totalInTok, llmStats.totalOutTok, llmStats.totalReqs, nil,
	)
	if cpStore, ok := store.(interface {
		SaveScanCheckpoint(ctx context.Context, wsID, scanID uuid.UUID, checkpointJSON, telemetryJSON []byte) error
	}); ok {
		mergedSeen := make(map[string]bool, len(prevCP.ExaminedFiles)+len(examinedFiles))
		mergedExamined := make([]string, 0, len(prevCP.ExaminedFiles)+len(examinedFiles))
		for _, p := range prevCP.ExaminedFiles {
			if p != "" && !mergedSeen[p] {
				mergedSeen[p] = true
				mergedExamined = append(mergedExamined, p)
			}
		}
		for _, p := range examinedFiles {
			if p != "" && !mergedSeen[p] {
				mergedSeen[p] = true
				mergedExamined = append(mergedExamined, p)
			}
		}
		remaining := scan.ComputeRemainingPaths(allCandidates, mergedExamined)
		totalFound := findingsCountBySev["critical"] + findingsCountBySev["high"] + findingsCountBySev["medium"] + findingsCountBySev["low"]
		cpState := scan.ScanCheckpointState{
			ResumedFromScanID: parentScanRef,
			ExaminedFiles:     mergedExamined,
			RemainingPaths:    remaining,
			FindingsRecorded:  prevCP.FindingsRecorded + totalFound,
			CanContinue:       len(remaining) > 0 && llmStats.finalStatus != "cancelled",
			Reason:            llmStats.finalStatus,
			UpdatedAt:         time.Now().UTC(),
		}
		cpRaw, _ := json.Marshal(cpState)
		engRaw, _ := json.Marshal(engineTelemetry)
		_ = cpStore.SaveScanCheckpoint(runCtx, wsID, scanID, cpRaw, engRaw)
	}
	if dbRepo, ok := store.(*database.Repository); ok && dbRepo != nil && dbRepo.Client() != nil {
		nodes, edges := scan.BuildAttackSurfaceGraph(scannedFiles, detFindings)
		surfStore := surface.NewStore(dbRepo.Client())
		if surfStore != nil && len(nodes) > 0 {
			sid := scanID
			if uErr := surfStore.UpsertGraph(runCtx, wsID, repoID, &sid, nodes, edges); uErr != nil {
				slog.Warn("Failed persisting 5-lane attack surface map", "repo_id", repoID, "scan_id", scanID, "error", uErr)
			}
		}
		sbomFiles := CollectManifestFilesForSBOM(runCtx, scmCtx, ref, treeItems, fileContents)
		if len(sbomFiles) > 0 {
			sid := scanID
			sbomStore := sbom.NewStore(dbRepo.Client())
			if snap, sErr := sbom.GenerateSnapshot(runCtx, sbom.GenerateInput{
				WorkspaceID:   wsID,
				RepositoryID:  repoID,
				ScanID:        &sid,
				RepoNamespace: scmCtx.Descriptor.FullName,
				CommitSHA:     ref,
				Format:        sbom.FormatCycloneDX16,
				HeadFiles:     sbomFiles,
			}); sErr == nil && snap != nil && sbomStore != nil {
				if savedSnap, pErr := sbomStore.SaveSnapshot(runCtx, *snap); pErr == nil && savedSnap != nil {
					if advs, _, aErr := sbom.AnalyzeDependencies(runCtx, wsID, repoID, savedSnap, fileContents, nil); aErr == nil && len(advs) > 0 {
						_ = sbomStore.UpsertAdvisories(runCtx, advs)
					}
				}
			}
		}
	}
	if err := store.UpsertRepositorySecurityLedger(
		runCtx, wsID, repoID, scanID, ledger.TargetKey, threatModelBytes, coverageLedgerBytes,
	); err != nil {
		slog.Warn("Failed persisting repository security ledger", "repo_id", repoID, "scan_id", scanID, "error", err)
	}
}

func loadRepositorySecurityBaseline(
	ctx context.Context,
	store deepScanStore,
	wsID, repoID uuid.UUID,
	repoFullName string,
) (*scan.RepoCoverageLedger, *threatmodel.ThreatModelReport) {
	ledger := scan.NewRepoCoverageLedger(repoFullName)
	var priorThreat *threatmodel.ThreatModelReport

	rec, err := store.GetRepositorySecurityLedger(ctx, wsID, repoID)
	if err != nil {
		slog.Warn("Failed loading prior repository security ledger; starting fresh baseline", "repo_id", repoID, "error", err)
		return ledger, nil
	}
	if rec == nil {
		return ledger, nil
	}

	if len(rec.CoverageLedger) > 0 && string(rec.CoverageLedger) != "{}" {
		var parsed scan.RepoCoverageLedger
		if uErr := json.Unmarshal(rec.CoverageLedger, &parsed); uErr == nil && parsed.Entries != nil {
			ledger = &parsed
			if ledger.TargetKey == "" {
				ledger.TargetKey = threatmodel.NormalizeTargetIdentity(repoFullName)
			}
		}
	}
	if len(rec.ThreatModel) > 0 && string(rec.ThreatModel) != "{}" {
		var parsed threatmodel.ThreatModelReport
		if uErr := json.Unmarshal(rec.ThreatModel, &parsed); uErr == nil {
			priorThreat = &parsed
		}
	}
	return ledger, priorThreat
}

func planDeepScanCandidates(
	treeItems []*types.TreeItem,
	ledger *scan.RepoCoverageLedger,
	maxFiles int,
	full bool,
) (scan.CandidateSelectionPlan, map[string]struct{}, []scan.RepoFileCandidate) {
	langSet := make(map[string]struct{})
	allEligible := make([]scan.RepoFileCandidate, 0, len(treeItems))
	seen := make(map[string]bool, len(treeItems))

	for _, item := range treeItems {
		if item == nil || item.Type == "tree" || item.Type == "dir" {
			continue
		}
		if !IsDeepScanCodeFile(item.Path) || seen[item.Path] {
			continue
		}
		seen[item.Path] = true
		if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(item.Path)), "."); ext != "" {
			langSet[ext] = struct{}{}
		}
		allEligible = append(allEligible, scan.RepoFileCandidate{
			Path:    item.Path,
			BlobSHA: item.SHA,
		})
	}

	plan := ledger.SelectNextScanCandidates(allEligible, maxFiles, full)
	return plan, langSet, allEligible
}

func fetchDeepScanFiles(
	ctx context.Context,
	scmCtx *ResolvedSCMContext,
	ref string,
	selectedPaths []string,
	repoID uuid.UUID,
) ([]string, []scan.ScannedFile, map[string]string) {
	examinedFiles := make([]string, 0, len(selectedPaths))
	scannedFiles := make([]scan.ScannedFile, 0, len(selectedPaths))
	fileContents := make(map[string]string, len(selectedPaths))

	if len(selectedPaths) == 0 {
		return examinedFiles, scannedFiles, fileContents
	}

	batch, err := scmCtx.Adapter.GetRepositoryContentBatch(ctx, scmCtx.OrgData, scmCtx.Descriptor, selectedPaths, ref)
	if err != nil {
		slog.Warn("Batch file read failed during deep scan", "error", err, "repo_id", repoID)
		return examinedFiles, scannedFiles, fileContents
	}

	for _, p := range selectedPaths {
		rf := batch[p]
		if rf == nil || rf.Content == "" {
			continue
		}
		examinedFiles = append(examinedFiles, p)
		fileContents[p] = rf.Content
		lines := strings.Count(rf.Content, "\n") + 1
		scannedFiles = append(scannedFiles, scan.ScannedFile{
			RelativePath:    p,
			AbsolutePath:    p,
			Content:         rf.Content,
			Language:        strings.TrimPrefix(strings.ToLower(filepath.Ext(p)), "."),
			LineCount:       lines,
			ByteSize:        int64(len(rf.Content)),
			EstimatedTokens: len(rf.Content) / 4,
		})
	}
	return examinedFiles, scannedFiles, fileContents
}

func recordUnfetchedCandidates(
	ledger *scan.RepoCoverageLedger,
	selectedPaths []string,
	fetched map[string]string,
	candByPath map[string]scan.RepoFileCandidate,
	scanID string,
) {
	for _, p := range selectedPaths {
		if _, ok := fetched[p]; ok {
			continue
		}
		cand := candByPath[p]
		riskArea := cand.SurfaceTag
		if riskArea == "" {
			riskArea = "application_code"
		}
		_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
			Surface:      p,
			RiskArea:     riskArea,
			FilePath:     p,
			FileSHA:      cand.BlobSHA,
			PriorityTier: cand.Tier,
			Outcome:      scan.OutcomeNeedsFollowUp,
			Evidence:     "Selected for Deep Scan but file content could not be retrieved from SCM batch fetch",
			ScanID:       scanID,
		})
	}
}

func buildMergedThreatModel(
	repoFullName string,
	fileContents map[string]string,
	prior *threatmodel.ThreatModelReport,
	scanID string,
) *threatmodel.ThreatModelReport {
	report := threatmodel.BuildDeepScanThreatModel(repoFullName, fileContents)
	if prior != nil && len(prior.Amendments) > 0 {
		report.Amendments = append(report.Amendments, prior.Amendments...)
	}
	if prior != nil && len(report.AttackSurface) > len(prior.AttackSurface) {
		delta := len(report.AttackSurface) - len(prior.AttackSurface)
		_ = report.Amend("deep-scan-recon", fmt.Sprintf(
			"Scan %s expanded repository threat model by %d attack surface entry/entries across %d analyzed files.",
			scanID, delta, len(fileContents),
		))
	}
	return report
}

type deepScanLLMStats struct {
	totalSpendUSD float64
	totalInTok    int64
	totalOutTok   int64
	totalReqs     int
	finalStatus   string
}

func runDeepScanLLMAudit(
	runCtx context.Context,
	store deepScanStore,
	scmCtx *ResolvedSCMContext,
	llmGw *llm.Gateway,
	wsID, scanID uuid.UUID,
	mode string,
	modelID *string,
	maxUsd *float64,
	maxTokens *int64,
	scannedFiles []scan.ScannedFile,
	threatReport *threatmodel.ThreatModelReport,
	ledger *scan.RepoCoverageLedger,
	upsertFinding func(filePath, title, description, remediation, sev, cwe, vulnClass string, startLine, endLine int),
) (deepScanLLMStats, map[string]bool, map[string]string, string, error) {
	stats := deepScanLLMStats{finalStatus: "completed"}
	auditedFiles := make(map[string]bool)
	unauditedReasons := make(map[string]string)

	if len(scannedFiles) == 0 {
		return stats, auditedFiles, unauditedReasons, "", nil
	}
	if llmGw == nil || llmGw.Engine() == nil {
		return stats, auditedFiles, unauditedReasons, "no_llm_gateway_configured", nil
	}

	reqModel := ""
	if modelID != nil {
		reqModel = strings.TrimSpace(*modelID)
	}
	revReq := llm.ReviewRequest{
		WorkspaceID:   wsID,
		RepoNamespace: scmCtx.Descriptor.FullName,
		Model:         reqModel,
	}
	if sovParam, sErr := store.GetOrganizationParameter(runCtx, wsID, "data_sovereignty_config"); sErr == nil && sovParam != nil && len(sovParam.ConfigValue) > 0 {
		sovPol, polErr := llm.ParseSovereigntyPolicy(sovParam.ConfigValue)
		if polErr != nil {
			return stats, auditedFiles, unauditedReasons, "", fmt.Errorf("invalid workspace data_sovereignty_config: %w", polErr)
		}
		revReq.Sovereignty = sovPol
	}
	if param, pErr := store.GetOrganizationParameter(runCtx, wsID, models.OrgParamKeyBYOKConfig); pErr == nil && param != nil && len(param.ConfigValue) > 0 {
		if cfg, mErr := byok.MigrateLegacyToV2(param.ConfigValue); mErr == nil && cfg != nil {
			cfg.WorkspaceID = wsID
			cfg.KMSRouter = byok.GetTenantKMSRouter()
			revReq.BYOKConfig = cfg
		}
	}

	slot, sErr := llmGw.ResolveReviewSlot(revReq)
	if sErr != nil || slot == nil || strings.TrimSpace(slot.Model) == "" {
		return stats, auditedFiles, unauditedReasons, "no_review_model_slot_resolved", nil
	}

	costCalc := pricing.NewModelCostCalculator(pricing.NewPricingResolver(pricing.NewTokenPricingCatalog()))
	batches := scan.PartitionIntoBatches(scannedFiles, 8000)
	maxBatches := 3
	if strings.EqualFold(mode, "full") {
		maxBatches = 8
	}

	auditSchema := buildDeepScanAuditSchema()
	threatDigest := threatReport.FormatPromptDigest(2800)

	for bi, batch := range batches {
		batchReason := ""
		switch {
		case bi >= maxBatches:
			batchReason = fmt.Sprintf("Skipped LLM batch %d: batch limit (%d) reached; queued for follow-up scan", bi+1, maxBatches)
		case runCtx.Err() != nil:
			batchReason = "Deep scan context timed out or cancelled before LLM batch executed"
		case isScanCancelled(runCtx, store, wsID, scanID):
			stats.finalStatus = "cancelled"
			batchReason = "Scan cancelled by operator before LLM batch executed"
		case maxTokens != nil && *maxTokens > 0 && (stats.totalInTok+stats.totalOutTok) >= *maxTokens:
			stats.finalStatus = "stopped_by_budget"
			batchReason = "Token budget reached before LLM batch executed"
		case maxUsd != nil && *maxUsd > 0 && stats.totalSpendUSD >= *maxUsd:
			stats.finalStatus = "stopped_by_budget"
			batchReason = "USD budget limit reached before LLM batch executed"
		}
		if batchReason != "" {
			for _, sf := range batch.Files {
				unauditedReasons[sf.RelativePath] = batchReason
			}
			continue
		}

		batchPaths := make([]string, 0, len(batch.Files))
		var codePrompt strings.Builder
		for _, sf := range batch.Files {
			batchPaths = append(batchPaths, sf.RelativePath)
			content := llm.RedactSecrets(sf.Content)
			if len(content) > 6000 {
				content = content[:6000] + "\n... [truncated]"
			}
			fmt.Fprintf(&codePrompt, "=== %s ===\n%s\n\n", sf.RelativePath, content)
		}

		playbookNames := agentSkills.SelectPlaybookNamesForPaths(batchPaths, true)
		playbookGuidance := agentSkills.FormatPlaybookGuidance("", playbookNames, 3, 3600)

		var llmOut struct {
			Findings []struct {
				Title              string `json:"title"`
				Description        string `json:"description"`
				Remediation        string `json:"remediation"`
				FilePath           string `json:"filePath"`
				StartLine          int    `json:"startLine"`
				EndLine            int    `json:"endLine"`
				Severity           string `json:"severity"`
				CWE                string `json:"cwe"`
				VulnerabilityClass string `json:"vulnerabilityClass"`
			} `json:"findings"`
			CoverageUpdates []struct {
				Surface  string `json:"surface"`
				RiskArea string `json:"riskArea"`
				Outcome  string `json:"outcome"`
				Evidence string `json:"evidence"`
			} `json:"coverageUpdates"`
			ThreatModelAmendment string `json:"threatModelAmendment"`
		}

		var sysPrompt strings.Builder
		sysPrompt.WriteString("You are a principal application security auditor. Identify real, concrete security vulnerabilities (auth bypass, BFLA/IDOR, injection, SSRF, race conditions, crypto flaws, prompt injection, hardcoded secrets) with exact filePath and line numbers. Never report stylistic nits.\n")
		sysPrompt.WriteString("Also record grounded coverageUpdates (using outcomes reported, no_issue_found, ruled_out, not_applicable, needs_follow_up with concrete code/control evidence) and a concise threatModelAmendment if you observe an unreported trust boundary or control.")
		if playbookGuidance != "" {
			sysPrompt.WriteString("\n\nActive Security Playbooks for this batch:\n")
			sysPrompt.WriteString(playbookGuidance)
		}

		var userPrompt strings.Builder
		fmt.Fprintf(&userPrompt, "Repository: %s\n", scmCtx.Descriptor.FullName)
		if threatDigest != "" {
			userPrompt.WriteString(threatDigest + "\n\n")
		}
		fmt.Fprintf(&userPrompt, "Batch %d:\n\n%s", bi+1, codePrompt.String())

		msgs := []kernel.ChatMessage{
			{Role: "system", Content: sysPrompt.String()},
			{Role: "user", Content: userPrompt.String()},
		}
		callOpts := []llm.CallOption{
			llm.WithTemperature(0.1),
			llm.WithMaxTokens(2400),
		}
		if revReq.Sovereignty != nil && revReq.Sovereignty.ZeroDiffRetention {
			callOpts = append(callOpts, llm.WithZeroRetention(true))
		}
		execRes, lErr := llmGw.Engine().RunStructured(runCtx, *slot, msgs, auditSchema, &llmOut, callOpts...)
		if lErr != nil {
			slog.Warn("Deep scan LLM batch failed", "scan_id", scanID, "batch", bi, "error", lErr)
			for _, sf := range batch.Files {
				unauditedReasons[sf.RelativePath] = fmt.Sprintf("LLM batch audit error: %v", lErr)
			}
			continue
		}

		stats.totalReqs++
		if execRes != nil {
			inTok := int64(execRes.Usage.InputTokens)
			outTok := int64(execRes.Usage.OutputTokens)
			stats.totalInTok += inTok
			stats.totalOutTok += outTok
			cUsd, cErr := costCalc.TotalCost(runCtx, []pricing.CostUsageRow{{
				Input:  inTok,
				Output: outTok,
				Model:  slot.Model,
			}}, nil)
			if cErr != nil || (cUsd <= 0 && (inTok > 0 || outTok > 0)) {
				// Conservative fallback rates ($3/1M input, $15/1M output) so unpriced models or
				// pricing errors can never silently accrue $0 and bypass workspace spend caps.
				const (
					fallbackInputUSDPer1M  = 3.0
					fallbackOutputUSDPer1M = 15.0
				)
				fallbackUsd := (float64(inTok)*fallbackInputUSDPer1M + float64(outTok)*fallbackOutputUSDPer1M) / 1_000_000.0
				stats.totalSpendUSD += fallbackUsd
				slog.Error("Deep scan cost calculation failed or returned zero for billable tokens; applying conservative fallback rate",
					"scan_id", scanID,
					"workspace_id", wsID,
					"model", slot.Model,
					"input_tokens", inTok,
					"output_tokens", outTok,
					"fallback_usd", fallbackUsd,
					"error", cErr,
				)
			} else {
				stats.totalSpendUSD += cUsd
			}
		}

		for _, lf := range llmOut.Findings {
			endLine := lf.EndLine
			if endLine < lf.StartLine {
				endLine = lf.StartLine
			}
			upsertFinding(lf.FilePath, lf.Title, lf.Description, lf.Remediation, lf.Severity, lf.CWE, lf.VulnerabilityClass, lf.StartLine, endLine)
		}
		for _, sf := range batch.Files {
			auditedFiles[sf.RelativePath] = true
		}
		for _, cu := range llmOut.CoverageUpdates {
			norm := scan.CoverageOutcome(strings.ToLower(strings.TrimSpace(cu.Outcome)))
			_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
				Surface:  cu.Surface,
				RiskArea: cu.RiskArea,
				FilePath: cu.Surface,
				Outcome:  norm,
				Evidence: cu.Evidence,
				ScanID:   scanID.String(),
			})
		}
		if strings.TrimSpace(llmOut.ThreatModelAmendment) != "" && threatReport != nil {
			_ = threatReport.Amend("deep-scan-llm", llmOut.ThreatModelAmendment)
		}
	}

	return stats, auditedFiles, unauditedReasons, "", nil
}

func isScanCancelled(ctx context.Context, store deepScanStore, wsID, scanID uuid.UUID) bool {
	cur, err := store.GetSecurityScan(ctx, wsID, scanID)
	return err == nil && cur != nil && cur.Status == "cancelled"
}

func buildDeepScanAuditSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"findings": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title":              map[string]any{"type": "string"},
						"description":        map[string]any{"type": "string"},
						"remediation":        map[string]any{"type": "string"},
						"filePath":           map[string]any{"type": "string"},
						"startLine":          map[string]any{"type": "integer"},
						"endLine":            map[string]any{"type": "integer"},
						"severity":           map[string]any{"type": "string"},
						"cwe":                map[string]any{"type": "string"},
						"vulnerabilityClass": map[string]any{"type": "string"},
					},
					"required": []string{"title", "description", "filePath", "startLine", "severity"},
				},
			},
			"coverageUpdates": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"surface":  map[string]any{"type": "string"},
						"riskArea": map[string]any{"type": "string"},
						"outcome":  map[string]any{"type": "string"},
						"evidence": map[string]any{"type": "string"},
					},
					"required": []string{"surface", "riskArea", "outcome", "evidence"},
				},
			},
			"threatModelAmendment": map[string]any{"type": "string"},
		},
		"required": []string{"findings"},
	}
}

func reconcileScannedFilesIntoLedger(
	ledger *scan.RepoCoverageLedger,
	examinedFiles []string,
	candByPath map[string]scan.RepoFileCandidate,
	fileFindings map[string][]string,
	llmAudited map[string]bool,
	unauditedReasons map[string]string,
	llmUnavailableReason string,
	scanID string,
) {
	for _, p := range examinedFiles {
		cand := candByPath[p]
		riskArea := cand.SurfaceTag
		if riskArea == "" {
			riskArea = "application_code"
		}
		findings := fileFindings[p]
		if len(findings) > 0 {
			_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
				Surface:       p,
				RiskArea:      riskArea,
				FilePath:      p,
				FileSHA:       cand.BlobSHA,
				PriorityTier:  cand.Tier,
				Outcome:       scan.OutcomeReported,
				Evidence:      fmt.Sprintf("%d finding(s): %s", len(findings), strings.Join(findings, "; ")),
				ScanID:        scanID,
				FindingsCount: len(findings),
			})
			continue
		}
		if reason, skipped := unauditedReasons[p]; skipped {
			_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
				Surface:      p,
				RiskArea:     riskArea,
				FilePath:     p,
				FileSHA:      cand.BlobSHA,
				PriorityTier: cand.Tier,
				Outcome:      scan.OutcomeNeedsFollowUp,
				Evidence:     reason,
				ScanID:       scanID,
			})
			continue
		}
		if !llmAudited[p] {
			ev := "Static RepositoryScanner checked; LLM deep audit skipped"
			if llmUnavailableReason != "" {
				ev = fmt.Sprintf("Static RepositoryScanner checked; LLM deep audit unavailable (%s)", llmUnavailableReason)
			}
			_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
				Surface:      p,
				RiskArea:     riskArea,
				FilePath:     p,
				FileSHA:      cand.BlobSHA,
				PriorityTier: cand.Tier,
				Outcome:      scan.OutcomeNeedsFollowUp,
				Evidence:     ev,
				ScanID:       scanID,
			})
			continue
		}
		_, _ = ledger.RecordOrUpdate(scan.CoverageEntry{
			Surface:      p,
			RiskArea:     riskArea,
			FilePath:     p,
			FileSHA:      cand.BlobSHA,
			PriorityTier: cand.Tier,
			Outcome:      scan.OutcomeNoIssueFound,
			Evidence:     fmt.Sprintf("Examined via RepositoryScanner + playbook-guided LLM audit (tier=%s)", cand.Tier),
			ScanID:       scanID,
		})
	}
}

type dastPreviewConfig struct {
	Enabled         bool     `json:"enabled"`
	Authorized      bool     `json:"authorized"`
	TargetURL       string   `json:"targetUrl"`
	AllowedTargets  []string `json:"allowedTargets"`
	OpenAPISpecPath string   `json:"openApiSpecPath,omitempty"`
	ScanMode        string   `json:"scanMode,omitempty"`
}

var newPreviewDASTRunner = func() *previewdast.Runner {
	return previewdast.NewRunnerFromEnv()
}

func runConfiguredPreviewDAST(
	ctx context.Context,
	store deepScanStore,
	wsID, repoID, scanID uuid.UUID,
	repoFullName string,
	upsertFinding func(filePath, title, description, remediation, sev, cwe, vulnClass string, startLine, endLine int),
) *previewdast.Result {
	if store == nil {
		return nil
	}
	param, err := store.GetOrganizationParameter(ctx, wsID, "dast_preview_config")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return nil
	}
	var cfg dastPreviewConfig
	if uErr := json.Unmarshal(param.ConfigValue, &cfg); uErr != nil {
		slog.Warn("Invalid dast_preview_config org parameter", "workspace_id", wsID, "error", uErr)
		return &previewdast.Result{
			Status:            "denied",
			UnavailableReason: "invalid_dast_preview_config",
		}
	}
	if !cfg.Enabled {
		return nil
	}

	res, runErr := newPreviewDASTRunner().Run(ctx, previewdast.Request{
		WorkspaceID:         wsID,
		RepositoryID:        repoID,
		ScanID:              scanID,
		TargetURL:           cfg.TargetURL,
		AllowedTargets:      cfg.AllowedTargets,
		WorkspaceAuthorized: cfg.Authorized,
		OpenAPISpecPath:     cfg.OpenAPISpecPath,
		ScanMode:            cfg.ScanMode,
	})
	if runErr != nil {
		slog.Warn("Preview DAST check rejected or failed", "repo", repoFullName, "error", runErr)
	}
	if res == nil {
		return nil
	}
	for _, f := range res.Findings {
		loc := strings.TrimSpace(f.Endpoint)
		if loc == "" {
			loc = strings.TrimSpace(res.TargetURL)
		}
		desc := f.Description
		if strings.TrimSpace(f.Evidence) != "" {
			desc += "\n\nEvidence: " + f.Evidence
		}
		upsertFinding(loc, f.Title, desc, f.Remediation, f.Severity, f.CWE, "dast", 1, 1)
	}
	return res
}

// IsDeepScanCodeFile identifies source files eligible for deep security inspection.
func IsDeepScanCodeFile(path string) bool {
	if strings.Contains(path, "node_modules/") || strings.Contains(path, "vendor/") || strings.Contains(path, ".min.") {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".py", ".rb", ".java", ".cs", ".rs", ".php", ".yaml", ".yml", ".tf":
		return true
	default:
		return false
	}
}

func CollectManifestFilesForSBOM(
	ctx context.Context,
	scmCtx *ResolvedSCMContext,
	ref string,
	treeItems []*types.TreeItem,
	alreadyFetched map[string]string,
) map[string]string {
	out := make(map[string]string)
	var toFetch []string
	for _, it := range treeItems {
		if it == nil || it.Type == "tree" || it.Type == "dir" {
			continue
		}
		if strings.Contains(it.Path, "node_modules/") || strings.Contains(it.Path, "vendor/") {
			continue
		}
		base := strings.ToLower(filepath.Base(it.Path))
		isManifest := base == "go.mod" || base == "go.sum" || base == "package.json" ||
			base == "package-lock.json" || base == "pnpm-lock.yaml" || base == "yarn.lock" ||
			base == "requirements.txt" || base == "pyproject.toml" || base == "poetry.lock" ||
			base == "uv.lock" || base == "pipfile.lock" || base == "cargo.lock" || base == "gemfile.lock" ||
			strings.HasSuffix(base, ".cdx.json") || strings.HasSuffix(base, ".spdx.json")
		if !isManifest {
			continue
		}
		if existing, ok := alreadyFetched[it.Path]; ok && existing != "" {
			out[it.Path] = existing
			continue
		}
		if len(toFetch) < 25 {
			toFetch = append(toFetch, it.Path)
		}
	}
	if len(toFetch) > 0 && scmCtx != nil && scmCtx.Adapter != nil {
		if batch, err := scmCtx.Adapter.GetRepositoryContentBatch(ctx, scmCtx.OrgData, scmCtx.Descriptor, toFetch, ref); err == nil {
			for p, rf := range batch {
				if rf != nil && rf.Content != "" {
					out[p] = rf.Content
				}
			}
		}
	}
	return out
}
