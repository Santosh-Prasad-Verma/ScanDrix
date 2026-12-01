package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/pricing"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/scandrix/backend/internal/scan"
	"github.com/scandrix/backend/pkg/models"
)

// ExecuteDeepSecurityScan runs a whole-repository Deep Scan via SCM adapter,
// static RepositoryScanner invariant rules, and structured LLM security audit
// bounded by scan budget constraints.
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

	treeItems, err := scmCtx.Adapter.GetRepositoryTree(runCtx, scmCtx.OrgData, scmCtx.Descriptor.FullName)
	if err != nil {
		msg := fmt.Sprintf("failed reading repository tree: %v", err)
		_ = repo.UpdateSecurityScanResult(runCtx, wsID, scanID, "failed", nil, nil, nil, 0, 0, 0, 0, &msg)
		return
	}

	maxFiles := 120
	if strings.EqualFold(mode, "full") {
		maxFiles = 200
	}
	var candidatePaths []string
	langSet := map[string]struct{}{}
	for _, item := range treeItems {
		if item == nil || item.Type == "tree" || item.Type == "dir" {
			continue
		}
		if IsDeepScanCodeFile(item.Path) {
			candidatePaths = append(candidatePaths, item.Path)
			if ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(item.Path)), "."); ext != "" {
				langSet[ext] = struct{}{}
			}
		}
		if len(candidatePaths) >= maxFiles {
			break
		}
	}

	ref := scmCtx.Tracked.DefaultBranch
	if ref == "" {
		ref = "main"
	}

	examinedFiles := make([]string, 0, len(candidatePaths))
	findingsCountBySev := map[string]int{"critical": 0, "high": 0, "medium": 0, "low": 0}
	var scannedFiles []scan.ScannedFile

	if len(candidatePaths) > 0 {
		batch, batchErr := scmCtx.Adapter.GetRepositoryContentBatch(runCtx, scmCtx.OrgData, scmCtx.Descriptor, candidatePaths, ref)
		if batchErr != nil {
			slog.Warn("Batch file read failed during deep scan", "error", batchErr, "repo_id", repoID)
		} else {
			for p, rf := range batch {
				if rf == nil || rf.Content == "" {
					continue
				}
				examinedFiles = append(examinedFiles, p)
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
		}
	}

	upsertFinding := func(filePath, title, description, remediation, sev, cwe, vulnClass string, startLine, endLine int) {
		sevLower := strings.ToLower(strings.TrimSpace(sev))
		switch sevLower {
		case "critical", "high", "medium", "low":
		default:
			sevLower = "medium"
		}
		findingsCountBySev[sevLower]++
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d:%s", repoID.String(), filePath, startLine, title)))
		fp := hex.EncodeToString(sum[:16])
		metaBytes, _ := json.Marshal(map[string]any{
			"cwe":                cwe,
			"vulnerabilityClass": vulnClass,
		})
		_ = repo.UpsertSecurityScanIssue(
			runCtx, wsID, repoID, scanID,
			title, description, filePath, startLine, endLine,
			strings.ToUpper(sevLower), "security", remediation, fp, metaBytes,
		)
	}

	// 1. Static whole-file scanner checks via internal/scan
	scanner := scan.NewRepositoryScanner()
	staticMode := scan.ModeSecurity
	if strings.EqualFold(mode, "full") {
		staticMode = scan.ModeDeep
	}
	for _, f := range scanner.AnalyzeScannedFiles(scannedFiles, staticMode) {
		upsertFinding(
			f.FilePath, f.Title, f.Description, f.Remediation,
			string(f.Severity), f.RuleID, f.Category,
			f.StartLine, f.EndLine,
		)
	}

	// 2. Structured LLM Deep Security Audit batches (if configured & within budget)
	var (
		totalSpendUSD float64
		totalInTok    int64
		totalOutTok   int64
		totalReqs     int
		finalStatus   = "completed"
	)

	if llmGw != nil && llmGw.Engine() != nil && len(scannedFiles) > 0 {
		reqModel := ""
		if modelID != nil {
			reqModel = strings.TrimSpace(*modelID)
		}
		revReq := llm.ReviewRequest{
			WorkspaceID:   wsID,
			RepoNamespace: scmCtx.Descriptor.FullName,
			Model:         reqModel,
		}
		if param, pErr := repo.GetOrganizationParameter(runCtx, wsID, models.OrgParamKeyBYOKConfig); pErr == nil && param != nil && len(param.ConfigValue) > 0 {
			if cfg, mErr := byok.MigrateLegacyToV2(param.ConfigValue); mErr == nil && cfg != nil {
				revReq.BYOKConfig = cfg
			}
		}

		if slot, sErr := llmGw.ResolveReviewSlot(revReq); sErr == nil && slot != nil && strings.TrimSpace(slot.Model) != "" {
			costCalc := pricing.NewModelCostCalculator(pricing.NewPricingResolver(pricing.NewTokenPricingCatalog()))
			batches := scan.PartitionIntoBatches(scannedFiles, 8000)
			maxBatches := 3
			if strings.EqualFold(mode, "full") {
				maxBatches = 8
			}
			auditSchema := map[string]any{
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
				},
				"required": []string{"findings"},
			}

			for bi, batch := range batches {
				if bi >= maxBatches || runCtx.Err() != nil {
					break
				}
				if cur, gErr := repo.GetSecurityScan(runCtx, wsID, scanID); gErr == nil && cur != nil && cur.Status == "cancelled" {
					finalStatus = "cancelled"
					break
				}
				if maxTokens != nil && *maxTokens > 0 && (totalInTok+totalOutTok) >= *maxTokens {
					finalStatus = "stopped_by_budget"
					break
				}
				if maxUsd != nil && *maxUsd > 0 && totalSpendUSD >= *maxUsd {
					finalStatus = "stopped_by_budget"
					break
				}

				var codePrompt strings.Builder
				for _, sf := range batch.Files {
					content := sf.Content
					if len(content) > 6000 {
						content = content[:6000] + "\n... [truncated]"
					}
					fmt.Fprintf(&codePrompt, "=== %s ===\n%s\n\n", sf.RelativePath, content)
				}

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
				}
				msgs := []kernel.ChatMessage{
					{
						Role:    "system",
						Content: "You are a senior application security auditor. Identify real, concrete security vulnerabilities (auth bypass, IDOR, injection, SSRF, crypto flaws, hardcoded secrets) with exact filePath and line numbers. Never report stylistic nits.",
					},
					{
						Role:    "user",
						Content: fmt.Sprintf("Repository: %s\nBatch %d:\n\n%s", scmCtx.Descriptor.FullName, bi+1, codePrompt.String()),
					},
				}
				execRes, lErr := llmGw.Engine().RunStructured(
					runCtx, *slot, msgs, auditSchema, &llmOut,
					llm.WithTemperature(0.1), llm.WithMaxTokens(2048),
				)
				if lErr != nil {
					slog.Warn("Deep scan LLM batch failed", "scan_id", scanID, "batch", bi, "error", lErr)
					continue
				}
				totalReqs++
				if execRes != nil {
					totalInTok += int64(execRes.Usage.InputTokens)
					totalOutTok += int64(execRes.Usage.OutputTokens)
					if cUsd, cErr := costCalc.TotalCost(runCtx, []pricing.CostUsageRow{{
						Input:  int64(execRes.Usage.InputTokens),
						Output: int64(execRes.Usage.OutputTokens),
						Model:  slot.Model,
					}}, nil); cErr == nil {
						totalSpendUSD += cUsd
					}
				}
				for _, lf := range llmOut.Findings {
					endLine := lf.EndLine
					if endLine < lf.StartLine {
						endLine = lf.StartLine
					}
					upsertFinding(lf.FilePath, lf.Title, lf.Description, lf.Remediation, lf.Severity, lf.CWE, lf.VulnerabilityClass, lf.StartLine, endLine)
				}
			}
		}
	}

	languages := make([]string, 0, len(langSet))
	for l := range langSet {
		languages = append(languages, l)
	}
	coverageBytes, _ := json.Marshal(map[string]any{
		"examinedFiles": examinedFiles,
		"unitsTotal":    len(candidatePaths),
		"unitsDone":     len(examinedFiles),
		"unitsFailed":   0,
		"languages":     languages,
	})
	outcomeBytes, _ := json.Marshal(map[string]any{
		"critical": findingsCountBySev["critical"],
		"high":     findingsCountBySev["high"],
		"medium":   findingsCountBySev["medium"],
		"low":      findingsCountBySev["low"],
	})
	if totalReqs == 0 {
		totalReqs = len(examinedFiles)
	}

	_ = repo.UpdateSecurityScanResult(
		runCtx, wsID, scanID, finalStatus, nil,
		coverageBytes, outcomeBytes,
		totalSpendUSD, totalInTok, totalOutTok, totalReqs, nil,
	)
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
