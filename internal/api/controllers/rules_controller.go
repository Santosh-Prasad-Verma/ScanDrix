package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/api/dtos"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/drixy"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/rules/community"
	"github.com/scandrix/backend/pkg/models"
)

// RulesRepository abstracts rule persistence operations adhering to clean architecture.
type RulesRepository interface {
	ListReviewRules(ctx context.Context, wsID uuid.UUID) ([]models.ReviewRule, error)
	CreateReviewRule(ctx context.Context, rule *models.ReviewRule) error
	DeleteReviewRule(ctx context.Context, wsID, ruleID uuid.UUID) error
}

// RulesController manages security rules, database persistence, and Drixy AI rule synthesis.
type RulesController struct {
	evaluator    *rules.Evaluator
	repo         RulesRepository
	llmGateway   *llm.Gateway
	communitySvc *community.Service
}

// NewRulesController initializes the rules controller.
func NewRulesController(evaluator *rules.Evaluator, repo ...RulesRepository) *RulesController {
	c := &RulesController{
		evaluator:    evaluator,
		communitySvc: community.NewService(),
	}
	if len(repo) > 0 && !isNilInterface(repo[0]) {
		c.repo = repo[0]
	}
	return c
}

// SetRepository configures the database repository.
func (c *RulesController) SetRepository(repo RulesRepository) {
	if isNilInterface(repo) {
		repo = nil
	}
	c.repo = repo
}

// SetLLMGateway configures the AI gateway for rule generation.
func (c *RulesController) SetLLMGateway(gw *llm.Gateway) {
	c.llmGateway = gw
}

// Routes mounts rules endpoints.
func (c *RulesController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/catalog", c.handleGetCatalog)
	r.Get("/community/packs", c.handleListCommunityPacks)
	r.Get("/community/packs/{packID}", c.handleGetCommunityPack)
	r.Post("/community/packs/{packID}/install", c.handleInstallCommunityPack)
	r.Post("/community/import", c.handleImportCommunityPack)
	r.Post("/test", c.handleTestRule)
	r.Post("/test/batch", c.handleTestRuleBatch)
	r.Post("/generate", c.handleGenerateRule)
	r.Get("/", c.handleListRules)
	r.Post("/", c.handleCreateRule)
	r.Delete("/{ruleID}", c.handleDeleteRule)

	return r
}

func (c *RulesController) handleGetCatalog(w http.ResponseWriter, r *http.Request) {
	catalog := rules.DefaultCatalog()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(catalog)
}

func (c *RulesController) handleListRules(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	res := make([]dtos.RuleResponse, 0)
	if c.repo != nil {
		stored, err := c.repo.ListReviewRules(r.Context(), wsID)
		if err == nil {
			for _, sr := range stored {
				res = append(res, dtos.RuleResponse{
					ID:          sr.ID,
					WorkspaceID: sr.WorkspaceID,
					Name:        sr.Name,
					PathPattern: sr.PathPattern,
					RegexRule:   sr.RuleContent,
					Severity:    sr.Severity,
					Category:    "CUSTOM",
					Description: sr.Description,
					Remediation: sr.Remediation,
					Enabled:     sr.IsEnabled,
				})
			}
		}
	}

	// Also merge default catalog if query param include_catalog=true or if no custom rules exist
	includeCatalog := r.URL.Query().Get("include_catalog") == "true"
	if includeCatalog || len(res) == 0 {
		catalog := rules.DefaultCatalog()
		for _, cr := range catalog {
			res = append(res, dtos.RuleResponse{
				ID:          cr.ID,
				WorkspaceID: wsID,
				Name:        cr.Name,
				PathPattern: cr.PathPattern,
				RegexRule:   cr.RegexRule,
				Severity:    cr.Severity,
				Category:    cr.Category,
				Description: cr.Description,
				Remediation: cr.Remediation,
				Enabled:     true,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *RulesController) handleTestRule(w http.ResponseWriter, r *http.Request) {
	var req dtos.TestRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RegexRule == "" {
		http.Error(w, `{"error":"regex_rule is required"}`, http.StatusBadRequest)
		return
	}

	if !rulesengine.IsDetectorRegexSafe(req.RegexRule) {
		http.Error(w, `{"error":"unsafe regex pattern: exceeds length limit or contains catastrophic backtracking"}`, http.StatusBadRequest)
		return
	}
	started := time.Now()
	re, err := regexp.Compile(req.RegexRule)
	if err != nil {
		http.Error(w, `{"error":"invalid regex syntax"}`, http.StatusBadRequest)
		return
	}

	lines := strings.Split(req.CodeSnippet, "\n")
	matchedLines, snippets := matchLines(re, lines)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(dtos.TestRuleResponse{
		Matched:         len(matchedLines) > 0,
		MatchLines:      matchedLines,
		MatchSnippets:   snippets,
		ExecutionTimeMs: time.Since(started).Milliseconds(),
	})
}

// matchLines returns the 1-based line numbers that matched and their trimmed
// text. Shared by the single-file and batch endpoints so the two cannot drift.
func matchLines(re *regexp.Regexp, lines []string) ([]int, []string) {
	matchedLines := make([]int, 0)
	snippets := make([]string, 0)
	for idx, line := range lines {
		if re.MatchString(line) {
			matchedLines = append(matchedLines, idx+1)
			snippets = append(snippets, strings.TrimSpace(line))
		}
	}
	return matchedLines, snippets
}

// Bounds on a batch dry run. A dry run is an interactive sample, not an import,
// so these are generous for real use and small enough that one request cannot
// pin a core. Exceeding them is reported via `truncated` rather than hidden.
const (
	// MaxBatchFiles and MaxBatchTotalBytes bound one batch request. They are
	// exported because they are part of the endpoint's contract: a client that
	// wants to chunk a larger dry run has to know the ceiling.
	MaxBatchFiles      = 500
	MaxBatchTotalBytes = 16 << 20 // 16 MiB
)

// handleTestRuleBatch matches one pattern against many files in a single call.
//
// The dashboard previously issued one POST /rules/test per file, so a dry run
// over a handful of pull requests cost a few hundred sequential round trips.
func (c *RulesController) handleTestRuleBatch(w http.ResponseWriter, r *http.Request) {
	var req dtos.TestRuleBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RegexRule == "" {
		http.Error(w, `{"error":"regex_rule is required"}`, http.StatusBadRequest)
		return
	}

	if !rulesengine.IsDetectorRegexSafe(req.RegexRule) {
		http.Error(w, `{"error":"unsafe regex pattern: exceeds length limit or contains catastrophic backtracking"}`, http.StatusBadRequest)
		return
	}
	compileStart := time.Now()
	re, err := regexp.Compile(req.RegexRule)
	if err != nil {
		http.Error(w, `{"error":"invalid regex syntax"}`, http.StatusBadRequest)
		return
	}
	compileMs := time.Since(compileStart).Milliseconds()

	resp := dtos.TestRuleBatchResponse{
		Files:     make([]dtos.RuleTestFileResult, 0, len(req.Files)),
		MatchRate: 0,
		CompileMs: compileMs,
	}

	matchStart := time.Now()
	totalBytes := 0
	for _, f := range req.Files {
		if len(resp.Files) >= MaxBatchFiles {
			resp.Truncated = true
			break
		}
		if totalBytes >= MaxBatchTotalBytes {
			resp.Truncated = true
			break
		}
		totalBytes += len(f.Content)

		lines := strings.Split(f.Content, "\n")
		resp.TotalLines += len(lines)
		matchedLines, snippets := matchLines(re, lines)
		resp.Files = append(resp.Files, dtos.RuleTestFileResult{
			Path:          f.Path,
			Matched:       len(matchedLines) > 0,
			MatchLines:    matchedLines,
			MatchSnippets: snippets,
		})
	}
	resp.MatchTimeMs = time.Since(matchStart).Milliseconds()

	// FilesScanned is the denominator that makes the match rate mean anything.
	// A truncated batch is counted only over the files actually inspected, so
	// the rate never claims coverage that was not performed.
	resp.FilesScanned = len(resp.Files)
	for _, fr := range resp.Files {
		if fr.Matched {
			resp.FilesMatched++
		}
	}
	if resp.FilesScanned > 0 {
		resp.MatchRate = float64(resp.FilesMatched) / float64(resp.FilesScanned)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *RulesController) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req dtos.CreateRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" || req.RegexRule == "" {
		http.Error(w, `{"error":"name and regex_rule are required"}`, http.StatusBadRequest)
		return
	}
	if !rulesengine.IsDetectorRegexSafe(req.RegexRule) {
		http.Error(w, `{"error":"unsafe regex pattern: exceeds length limit or contains catastrophic backtracking"}`, http.StatusBadRequest)
		return
	}
	if _, err := regexp.Compile(req.RegexRule); err != nil {
		http.Error(w, `{"error":"invalid regex syntax"}`, http.StatusBadRequest)
		return
	}

	ruleID := uuid.New()
	rule := models.ReviewRule{
		ID:          ruleID,
		WorkspaceID: wsID,
		Name:        req.Name,
		Description: req.Description,
		Severity:    req.Severity,
		RuleType:    "REGEX",
		RuleContent: req.RegexRule,
		PathPattern: req.PathPattern,
		Remediation: req.Remediation,
		IsEnabled:   true,
	}

	if c.repo != nil {
		if err := c.repo.CreateReviewRule(r.Context(), &rule); err != nil {
			slog.Error("failed creating rule in database", "error", err, "workspace_id", wsID)
			http.Error(w, `{"error":"failed to create review rule"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(dtos.RuleResponse{
		ID:          ruleID,
		WorkspaceID: wsID,
		Name:        req.Name,
		PathPattern: req.PathPattern,
		RegexRule:   req.RegexRule,
		Severity:    req.Severity,
		Category:    req.Category,
		Description: req.Description,
		Remediation: req.Remediation,
		Enabled:     req.Enabled,
	})
}

func (c *RulesController) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	ruleIDStr := chi.URLParam(r, "ruleID")
	ruleID, err := uuid.Parse(ruleIDStr)
	if err != nil {
		http.Error(w, `{"error":"invalid rule ID format"}`, http.StatusBadRequest)
		return
	}

	if c.repo != nil {
		if err := c.repo.DeleteReviewRule(r.Context(), wsID, ruleID); err != nil {
			http.Error(w, `{"error":"failed deleting rule"}`, http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": ruleID.String()})
}

func (c *RulesController) handleGenerateRule(w http.ResponseWriter, r *http.Request) {
	var req dtos.GenerateRuleRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Prompt) == "" {
		http.Error(w, `{"error":"prompt is required"}`, http.StatusBadRequest)
		return
	}

	if c.llmGateway == nil {
		http.Error(w, `{"error":"LLM gateway is uninitialized or not configured for rule generation"}`, http.StatusServiceUnavailable)
		return
	}

	systemPrompt := fmt.Sprintf(`You are %s (ScanDrix Autonomous Review Agent & Rule Synthesizer).
Your task is to take a developer's natural language policy requirement and synthesize a production-grade static analysis rule definition in strict JSON format.

JSON Schema:
{
  "name": "<concise rule title>",
  "regex_rule": "<valid Go/RE2 regular expression pattern to detect the issue>",
  "path_pattern": "<glob pattern for target files, e.g. **/*.go, **/*.ts, *>",
  "severity": "<CRITICAL | HIGH | MEDIUM | LOW | INFO>",
  "category": "<SECURITY | QUALITY | PERFORMANCE | COMPLIANCE>",
  "description": "<technical explanation of the defect and risk>",
  "remediation": "<concrete steps and code advice to resolve it>",
  "explanation": "<rationale behind this rule's detection pattern>"
}

Output ONLY valid JSON. No markdown fences, no conversational prose.`, drixy.Name)

	userMsg := fmt.Sprintf("Synthesize a Drixy rule for: %s", req.Prompt)
	if req.CodeContext != "" {
		userMsg += fmt.Sprintf("\nTarget Code Context:\n%s", req.CodeContext)
	}
	if req.Language != "" {
		userMsg += fmt.Sprintf("\nLanguage: %s", req.Language)
	}

	aiResp, err := c.llmGateway.GenerateChatResponse(r.Context(), systemPrompt, nil, userMsg)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "Failed generating rule via LLM", err)
		return
	}

	// Clean and parse JSON response
	cleaned := strings.TrimSpace(aiResp)
	if start := strings.Index(cleaned, "```json"); start != -1 {
		rest := cleaned[start+7:]
		if end := strings.Index(rest, "```"); end != -1 {
			cleaned = strings.TrimSpace(rest[:end])
		}
	} else if start := strings.Index(cleaned, "```"); start != -1 {
		rest := cleaned[start+3:]
		if end := strings.Index(rest, "```"); end != -1 {
			cleaned = strings.TrimSpace(rest[:end])
		}
	}

	var resp dtos.GenerateRuleResponse
	if err := json.Unmarshal([]byte(cleaned), &resp); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed parsing AI generated rule schema", err)
		return
	}

	if resp.Name == "" {
		http.Error(w, `{"error":"AI generated rule is missing name"}`, http.StatusBadGateway)
		return
	}
	if resp.RegexRule == "" {
		http.Error(w, `{"error":"AI generated rule is missing regex_rule"}`, http.StatusBadGateway)
		return
	}
	if resp.Severity == "" {
		http.Error(w, `{"error":"AI generated rule is missing severity"}`, http.StatusBadGateway)
		return
	}
	if resp.Category == "" {
		http.Error(w, `{"error":"AI generated rule is missing category"}`, http.StatusBadGateway)
		return
	}

	resp.Severity = models.FindingSeverity(strings.ToUpper(string(resp.Severity)))

	// Validate compiled regex strictly — reject if invalid
	if _, err := regexp.Compile(resp.RegexRule); err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "AI generated invalid regular expression", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *RulesController) handleListCommunityPacks(w http.ResponseWriter, r *http.Request) {
	search := r.URL.Query().Get("search")
	category := r.URL.Query().Get("category")
	tag := r.URL.Query().Get("tag")

	packs := c.communitySvc.ListPacks(search, category, tag)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(packs)
}

func (c *RulesController) handleGetCommunityPack(w http.ResponseWriter, r *http.Request) {
	packID := chi.URLParam(r, "packID")
	pack, err := c.communitySvc.GetPack(packID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "Community rule pack not found", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pack)
}

func (c *RulesController) handleInstallCommunityPack(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}
	if c.repo == nil {
		http.Error(w, `{"error":"database repository not configured"}`, http.StatusInternalServerError)
		return
	}

	packID := chi.URLParam(r, "packID")
	count, err := c.communitySvc.InstallPack(r.Context(), wsID, packID, c.repo)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "Failed installing rule pack", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":         true,
		"pack_id":         packID,
		"installed_count": count,
	})
}

func (c *RulesController) handleImportCommunityPack(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		http.Error(w, `{"error":"missing workspace context"}`, http.StatusUnauthorized)
		return
	}

	var req struct {
		URL         string `json:"url"`
		AutoInstall bool   `json:"auto_install"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid request payload"}`, http.StatusBadRequest)
		return
	}

	if strings.TrimSpace(req.URL) == "" {
		http.Error(w, `{"error":"url is required"}`, http.StatusBadRequest)
		return
	}

	pack, count, err := c.communitySvc.ImportAndInstall(r.Context(), wsID, req.URL, req.AutoInstall, c.repo)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "Failed importing rule pack", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success":         true,
		"pack":            pack,
		"installed_count": count,
	})
}

