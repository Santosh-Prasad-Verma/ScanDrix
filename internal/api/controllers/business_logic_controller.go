package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	apiservices "github.com/scandrix/backend/internal/api/services"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	mcpclient "github.com/scandrix/backend/internal/mcp/manager/client"
	"github.com/scandrix/backend/internal/mcp/manager/internalauth"
	mcpmodels "github.com/scandrix/backend/internal/mcp/manager/models"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/internal/review/rulesengine"
)

// BusinessLogicController exposes /business-logic endpoints for task-tracker intent validation.
type BusinessLogicController struct {
	repo        *database.Repository
	analytics   *database.PostgresAnalyticsRepository
	scmResolver *apiservices.SCMContextResolver
	llmGateway  *llm.Gateway
}

// NewBusinessLogicController constructs the Business Logic validation controller.
func NewBusinessLogicController(
	repo *database.Repository,
	analytics *database.PostgresAnalyticsRepository,
	scmResolver *apiservices.SCMContextResolver,
) *BusinessLogicController {
	return &BusinessLogicController{
		repo:        repo,
		analytics:   analytics,
		scmResolver: scmResolver,
	}
}

// WithLLMGateway attaches the AI gateway for evaluating PR diffs against task acceptance criteria.
func (c *BusinessLogicController) WithLLMGateway(gw *llm.Gateway) *BusinessLogicController {
	if c != nil {
		c.llmGateway = gw
	}
	return c
}

// Routes mounts /business-logic endpoints.
func (c *BusinessLogicController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/status", c.handleStatus)
	r.Get("/task-sources", c.handleTaskSources)
	r.Get("/task-sources/{integrationId}/tools", c.handleReadTools)
	r.Post("/try", c.handleTryReadTask)
	r.Post("/test", c.handleTestOnPullRequest)
	r.Post("/test/post", c.handlePostTestResult)
	r.Get("/intent", c.handleIntentCockpit)

	return r
}

func (c *BusinessLogicController) handleStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	var repoID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("repositoryId")); raw != "" && !strings.EqualFold(raw, "global") {
		if id, parseErr := uuid.Parse(raw); parseErr == nil {
			repoID = &id
		}
	}

	res, err := c.repo.GetBusinessLogicStatus(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying business logic status", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (c *BusinessLogicController) handleTaskSources(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	sources, err := c.repo.ListWorkspaceMCPTaskSources(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying task sources", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(sources)
}

func (c *BusinessLogicController) handleReadTools(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	integID := chi.URLParam(r, "integrationId")
	sources, err := c.repo.ListWorkspaceMCPTaskSources(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying tools", err)
		return
	}

	out := make([]map[string]any, 0)
	for _, s := range sources {
		if fmt.Sprint(s["integrationId"]) != integID {
			continue
		}
		if tools, ok := s["tools"].([]string); ok {
			for _, t := range tools {
				lower := strings.ToLower(t)
				recommended := strings.Contains(lower, "get") || strings.Contains(lower, "read") || strings.Contains(lower, "issue") || strings.Contains(lower, "ticket")
				out = append(out, map[string]any{
					"name":        t,
					"recommended": recommended,
				})
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

var defaultTaskKeyRe = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,9}-\d+)\b`)

type mcpTaskLookupResult struct {
	Status       string
	Tracker      string
	Message      string
	Tools        []string
	Title        string
	URL          string
	Description  string
	Criteria     []string
	FromSettings bool
	NotWhereSaid bool
	HasAttach    bool
}

func (c *BusinessLogicController) fetchMCPHeadersFromManager(ctx context.Context, wsID uuid.UUID, integrationID, kind string) (string, map[string]string, error) {
	mgrRaw := strings.TrimRight(strings.TrimSpace(os.Getenv("SCANDRIX_MCP_MANAGER_URL")), "/")
	if mgrRaw == "" {
		mgrRaw = strings.TrimRight(strings.TrimSpace(os.Getenv("MCP_MANAGER_URL")), "/")
	}
	if mgrRaw == "" {
		return "", nil, fmt.Errorf("SCANDRIX_MCP_MANAGER_URL is not configured")
	}
	internalSecret := strings.TrimSpace(os.Getenv("INTERNAL_MCP_MANAGER_SECRET"))
	if internalSecret == "" {
		return "", nil, internalauth.ErrMissingInternalSecret
	}
	if wsID == uuid.Nil {
		return "", nil, fmt.Errorf("workspace ID required for internal MCP lookup")
	}
	parsedBase, err := url.Parse(mgrRaw)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" {
		return "", nil, fmt.Errorf("invalid SCANDRIX_MCP_MANAGER_URL scheme or host")
	}
	cleanID := strings.TrimSpace(integrationID)
	if cleanID == "" || strings.ContainsAny(cleanID, "/\\") || strings.Contains(cleanID, "..") {
		return "", nil, fmt.Errorf("invalid integration identifier")
	}
	subPath := fmt.Sprintf("/internal/mcp/integration/scandrixmcp/%s/connection-config", url.PathEscape(cleanID))
	if kind == "custom" {
		subPath = fmt.Sprintf("/internal/mcp/integration/custom/%s/connection-config", url.PathEscape(cleanID))
	}
	target := &url.URL{
		Scheme: parsedBase.Scheme,
		Host:   parsedBase.Host,
		Path:   strings.TrimRight(parsedBase.Path, "/") + subPath,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil) // #nosec G704 -- destination host comes exclusively from server env SCANDRIX_MCP_MANAGER_URL validated for http(s) scheme+host and integrationID is path-escaped without separators
	if err != nil {
		return "", nil, err
	}
	if signErr := internalauth.SignRequest(req, internalSecret, wsID.String(), time.Now().UTC()); signErr != nil {
		return "", nil, signErr
	}
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Do(req) // #nosec G704 -- internal service-to-service lookup against operator-configured SCANDRIX_MCP_MANAGER_URL
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return "", nil, fmt.Errorf("mcp-manager returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		Headers map[string]string `json:"headers"`
		MCPURL  string            `json:"mcpUrl"`
		URL     string            `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", nil, err
	}
	resolvedURL := strings.TrimSpace(payload.MCPURL)
	if resolvedURL == "" {
		resolvedURL = strings.TrimSpace(payload.URL)
	}
	return resolvedURL, payload.Headers, nil
}

func pickTaskReadTool(preferred string, tools []string) string {
	pref := strings.TrimSpace(preferred)
	if pref != "" {
		for _, t := range tools {
			if strings.EqualFold(t, pref) {
				return t
			}
		}
		return pref
	}
	for _, t := range tools {
		l := strings.ToLower(t)
		if l == "get_issue" || l == "get_task" || l == "get_ticket" || l == "read_issue" {
			return t
		}
	}
	for _, t := range tools {
		l := strings.ToLower(t)
		if (strings.Contains(l, "get") || strings.Contains(l, "read") || strings.Contains(l, "fetch")) &&
			(strings.Contains(l, "issue") || strings.Contains(l, "task") || strings.Contains(l, "ticket")) {
			return t
		}
	}
	if len(tools) > 0 {
		return tools[0]
	}
	return ""
}

func extractCriteriaLines(desc, loc, heading string) ([]string, bool, bool) {
	lines := strings.Split(desc, "\n")
	var all []string
	var headingMatches []string
	inHeading := false
	targetHeading := strings.ToLower(strings.TrimSpace(heading))

	for _, line := range lines {
		tr := strings.TrimSpace(line)
		if tr == "" {
			continue
		}
		if strings.HasPrefix(tr, "#") {
			hLower := strings.ToLower(strings.TrimLeft(tr, "# "))
			if targetHeading != "" {
				inHeading = strings.Contains(hLower, targetHeading)
			} else {
				inHeading = strings.Contains(hLower, "acceptance") || strings.Contains(hLower, "criteria") || strings.Contains(hLower, "requirement")
			}
			continue
		}
		isBullet := strings.HasPrefix(tr, "- ") || strings.HasPrefix(tr, "* ") ||
			(len(tr) > 2 && tr[0] >= '0' && tr[0] <= '9' && (tr[1] == '.' || tr[1] == ')'))
		clean := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(tr, "- [ ]"), "- [x]"), "- "), "* "))
		if isBullet && clean != "" {
			all = append(all, clean)
			if inHeading {
				headingMatches = append(headingMatches, clean)
			}
		}
	}
	if loc == "heading" && targetHeading != "" {
		if len(headingMatches) > 0 {
			return headingMatches, true, false
		}
		return all, false, true
	}
	if len(headingMatches) > 0 {
		return headingMatches, false, false
	}
	return all, false, false
}

func (c *BusinessLogicController) lookupTaskViaMCP(
	ctx context.Context,
	wsID uuid.UUID,
	source map[string]any,
	taskKey, explicitTool, criteriaLoc, criteriaHeading, criteriaField string,
) mcpTaskLookupResult {
	trackerName := fmt.Sprint(source["name"])
	integID := fmt.Sprint(source["integrationId"])
	kind := fmt.Sprint(source["kind"])
	provider := fmt.Sprint(source["provider"])
	mcpURL := strings.TrimSpace(fmt.Sprint(source["mcpUrl"]))
	if mcpURL == "<nil>" {
		mcpURL = ""
	}
	var allowedTools []string
	if tList, ok := source["tools"].([]string); ok {
		allowedTools = tList
	}

	mgrURL, headers, hdrErr := c.fetchMCPHeadersFromManager(ctx, wsID, integID, kind)
	if mcpURL == "" && mgrURL != "" {
		mcpURL = mgrURL
	}
	if mcpURL == "" {
		msg := fmt.Sprintf("MCP server endpoint URL is not configured for tracker %s", trackerName)
		if hdrErr != nil {
			msg = fmt.Sprintf("Could not resolve MCP connection credentials for %s: %v", trackerName, hdrErr)
		}
		return mcpTaskLookupResult{
			Status:  "unavailable",
			Tracker: trackerName,
			Message: msg,
			Tools:   allowedTools,
		}
	}

	client := mcpclient.NewMCPClient(mcpURL, headers, trackerName, mcpmodels.MCPProviderType(provider))
	if len(allowedTools) == 0 {
		if discovered, dErr := client.GetTools(ctx); dErr == nil {
			for _, dt := range discovered {
				allowedTools = append(allowedTools, dt.Name)
			}
		}
	}
	toolName := pickTaskReadTool(explicitTool, allowedTools)
	if toolName == "" {
		return mcpTaskLookupResult{
			Status:  "cant_read",
			Tracker: trackerName,
			Message: fmt.Sprintf("No read tool available on MCP tracker %s", trackerName),
			Tools:   allowedTools,
		}
	}

	rawResult, callErr := client.CallTool(ctx, toolName, map[string]any{
		"id":       taskKey,
		"key":      taskKey,
		"issueId":  taskKey,
		"issueKey": taskKey,
		"taskId":   taskKey,
	})
	if callErr != nil {
		errLower := strings.ToLower(callErr.Error())
		status := "unavailable"
		if strings.Contains(errLower, "not found") || strings.Contains(errLower, "404") {
			status = "not_found"
		}
		return mcpTaskLookupResult{
			Status:  status,
			Tracker: trackerName,
			Message: fmt.Sprintf("MCP tool %s failed: %v", toolName, callErr),
			Tools:   allowedTools,
		}
	}

	// MCP tools return `{ content: [{ type: "text", text: "..." }] }` or raw JSON object.
	textPayload := rawResult
	var mcpEnvelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal([]byte(rawResult), &mcpEnvelope) == nil && len(mcpEnvelope.Content) > 0 {
		var joined strings.Builder
		for _, part := range mcpEnvelope.Content {
			if strings.TrimSpace(part.Text) != "" {
				joined.WriteString(part.Text)
				joined.WriteString("\n")
			}
		}
		if s := strings.TrimSpace(joined.String()); s != "" {
			textPayload = s
		}
	}

	var parsed map[string]any
	title := ""
	desc := textPayload
	taskURL := ""
	hasAttach := false
	if json.Unmarshal([]byte(textPayload), &parsed) == nil && parsed != nil {
		for _, k := range []string{"title", "summary", "name"} {
			if v, ok := parsed[k].(string); ok && strings.TrimSpace(v) != "" {
				title = strings.TrimSpace(v)
				break
			}
		}
		if criteriaLoc == "field" && strings.TrimSpace(criteriaField) != "" {
			if fv, ok := parsed[strings.TrimSpace(criteriaField)].(string); ok {
				desc = fv
			}
		} else {
			for _, k := range []string{"description", "body", "acceptanceCriteria", "acceptance_criteria", "content"} {
				if v, ok := parsed[k].(string); ok && strings.TrimSpace(v) != "" {
					desc = v
					break
				}
			}
		}
		for _, k := range []string{"url", "htmlUrl", "webUrl", "permalink"} {
			if v, ok := parsed[k].(string); ok && strings.TrimSpace(v) != "" {
				taskURL = strings.TrimSpace(v)
				break
			}
		}
		if att, ok := parsed["attachments"].([]any); ok && len(att) > 0 {
			hasAttach = true
		}
	}

	criteria, fromSettings, notWhereSaid := extractCriteriaLines(desc, criteriaLoc, criteriaHeading)
	return mcpTaskLookupResult{
		Status:       "found",
		Tracker:      trackerName,
		Tools:        allowedTools,
		Title:        title,
		URL:          taskURL,
		Description:  desc,
		Criteria:     criteria,
		FromSettings: fromSettings,
		NotWhereSaid: notWhereSaid,
		HasAttach:    hasAttach,
	}
}

func (c *BusinessLogicController) handleTryReadTask(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var req struct {
		TeamID       string `json:"teamId"`
		Task         string `json:"task"`
		RepositoryID string `json:"repositoryId"`
		Settings     struct {
			TaskSource       string `json:"taskSource"`
			TaskSourceTool   string `json:"taskSourceTool"`
			TaskIDPattern    string `json:"taskIdPattern"`
			CriteriaLocation string `json:"criteriaLocation"`
			CriteriaHeading  string `json:"criteriaHeading"`
			CriteriaField    string `json:"criteriaField"`
		} `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	re := defaultTaskKeyRe
	if pat := strings.TrimSpace(req.Settings.TaskIDPattern); pat != "" {
		if !rulesengine.IsDetectorRegexSafe(pat) {
			writeJSONError(w, r, http.StatusBadRequest, "unsafe taskIdPattern regex", nil)
			return
		}
		compiled, compErr := regexp.Compile(pat)
		if compErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid taskIdPattern regex syntax", nil)
			return
		}
		re = compiled
	}
	matches := re.FindStringSubmatch(req.Task)
	if len(matches) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "no_reference",
			"message": "No task identifier matched in input.",
		})
		return
	}
	sources, _ := c.repo.ListWorkspaceMCPTaskSources(r.Context(), wsID)
	if len(sources) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "no_tracker",
			"message": "No MCP task tracker plugin is connected to this workspace.",
		})
		return
	}

	selected := sources[0]
	if req.Settings.TaskSource != "" {
		for _, s := range sources {
			if fmt.Sprint(s["integrationId"]) == req.Settings.TaskSource {
				selected = s
				break
			}
		}
	}

	taskKey := matches[1]
	lookup := c.lookupTaskViaMCP(
		r.Context(),
		wsID,
		selected,
		taskKey,
		req.Settings.TaskSourceTool,
		req.Settings.CriteriaLocation,
		req.Settings.CriteriaHeading,
		req.Settings.CriteriaField,
	)

	resp := map[string]any{
		"status":  lookup.Status,
		"message": lookup.Message,
	}
	if lookup.Status == "found" {
		resp["task"] = map[string]any{
			"id":                   taskKey,
			"title":                lookup.Title,
			"tracker":              lookup.Tracker,
			"url":                  lookup.URL,
			"descriptionLength":    len(lookup.Description),
			"acceptanceCriteria":   len(lookup.Criteria),
			"criteriaFromSettings": lookup.FromSettings,
			"criteriaNotWhereSaid": lookup.NotWhereSaid,
			"canJudge":             len(strings.TrimSpace(lookup.Description)) > 0,
			"hasAttachments":       lookup.HasAttach,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (c *BusinessLogicController) handleTestOnPullRequest(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	var req struct {
		TeamID    string `json:"teamId"`
		PRURL     string `json:"prUrl"`
		TaskInput string `json:"taskInput"`
		Settings  struct {
			TaskSource       string `json:"taskSource"`
			TaskSourceTool   string `json:"taskSourceTool"`
			TaskIDPattern    string `json:"taskIdPattern"`
			CriteriaLocation string `json:"criteriaLocation"`
			CriteriaHeading  string `json:"criteriaHeading"`
			CriteriaField    string `json:"criteriaField"`
			TeamGuidance     string `json:"teamGuidance"`
			RequireTask      bool   `json:"requireTask"`
		} `json:"settings"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoFullName, prNum, parseErr := parsePullRequestURL(req.PRURL)
	if parseErr != nil {
		writeJSONError(w, r, http.StatusBadRequest, parseErr.Error(), nil)
		return
	}

	repos, err := c.repo.ListTrackedRepositories(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed resolving repositories", err)
		return
	}
	var matchedRepoID *uuid.UUID
	for _, tr := range repos {
		if strings.EqualFold(tr.NamespacePath, repoFullName) {
			id := tr.ID
			matchedRepoID = &id
			break
		}
	}
	if matchedRepoID == nil {
		writeJSONError(w, r, http.StatusNotFound, "pull request repository is not tracked in this workspace", nil)
		return
	}

	prTitle, prBody, prAuthor := "", "", ""
	var prFiles []*types.PullRequestFile
	if c.scmResolver != nil {
		if scmCtx, scmErr := c.scmResolver.Resolve(r.Context(), wsID, *matchedRepoID); scmErr == nil {
			if pr, prErr := scmCtx.Adapter.GetPullRequestByNumber(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, prNum); prErr == nil && pr != nil {
				prTitle = pr.Title
				prAuthor = pr.Author
				prBody = pr.Description
				if prBody == "" {
					prBody = pr.Body
				}
			}
			if files, fErr := scmCtx.Adapter.GetFilesByPullRequestId(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, prNum); fErr == nil {
				prFiles = files
			}
		}
	}

	re := defaultTaskKeyRe
	if pat := strings.TrimSpace(req.Settings.TaskIDPattern); pat != "" {
		if !rulesengine.IsDetectorRegexSafe(pat) {
			writeJSONError(w, r, http.StatusBadRequest, "unsafe taskIdPattern regex", nil)
			return
		}
		compiled, compErr := regexp.Compile(pat)
		if compErr != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid taskIdPattern regex syntax", nil)
			return
		}
		re = compiled
	}
	refs := make([]map[string]any, 0)
	seenKeys := make(map[string]bool)
	uniqueKeys := make([]string, 0)
	for _, candidate := range []struct {
		src  string
		text string
	}{
		{"command", req.TaskInput},
		{"title", prTitle},
		{"body", prBody},
	} {
		for _, m := range re.FindAllString(candidate.text, -1) {
			refs = append(refs, map[string]any{
				"raw":    m,
				"id":     m,
				"kind":   "issue_key",
				"source": candidate.src,
				"intent": "closes",
			})
			if !seenKeys[m] {
				seenKeys[m] = true
				uniqueKeys = append(uniqueKeys, m)
			}
		}
	}

	sources, _ := c.repo.ListWorkspaceMCPTaskSources(r.Context(), wsID)
	attempts := make([]map[string]any, 0)
	trackers := make([]string, 0)
	trackerSeen := make(map[string]bool)
	tasks := make([]map[string]any, 0)
	verdictTasks := make([]map[string]any, 0)

	type fetchedTask struct {
		ID     string
		Lookup mcpTaskLookupResult
	}
	var fetchedTasks []fetchedTask

	if len(uniqueKeys) > 0 && len(sources) > 0 {
		targetSources := sources
		if req.Settings.TaskSource != "" {
			for _, s := range sources {
				if fmt.Sprint(s["integrationId"]) == req.Settings.TaskSource {
					targetSources = []map[string]any{s}
					break
				}
			}
		}
		for _, key := range uniqueKeys {
			for _, s := range targetSources {
				res := c.lookupTaskViaMCP(
					r.Context(),
					wsID,
					s,
					key,
					req.Settings.TaskSourceTool,
					req.Settings.CriteriaLocation,
					req.Settings.CriteriaHeading,
					req.Settings.CriteriaField,
				)
				attemptStatus := "error"
				if res.Status == "found" {
					attemptStatus = "found"
				} else if res.Status == "not_found" {
					attemptStatus = "not_found"
				}
				attempts = append(attempts, map[string]any{
					"reference": key,
					"tracker":   res.Tracker,
					"status":    attemptStatus,
					"message":   res.Message,
					"tools":     res.Tools,
				})
				if res.Tracker != "" && !trackerSeen[res.Tracker] {
					trackerSeen[res.Tracker] = true
					trackers = append(trackers, res.Tracker)
				}
				if res.Status == "found" {
					tasks = append(tasks, map[string]any{
						"tracker":           res.Tracker,
						"id":                key,
						"title":             res.Title,
						"url":               res.URL,
						"criteria":          res.Criteria,
						"descriptionLength": len(res.Description),
					})
					fetchedTasks = append(fetchedTasks, fetchedTask{ID: key, Lookup: res})
					break
				}
			}
		}
	}

	verdictStatus := "task_missing"
	passed := true
	verdictMsg := "No task reference found in PR title, body, or command input."
	metCount, partialCount, missingCount, outOfScopeCount := 0, 0, 0, 0
	var couldntReadReason *string

	if req.Settings.RequireTask && len(refs) == 0 {
		verdictStatus = "task_required"
		passed = false
		verdictMsg = "A linked task reference is required by policy."
	} else if len(uniqueKeys) > 0 && len(fetchedTasks) == 0 {
		verdictStatus = "skipped"
		passed = true
		reason := fmt.Sprintf("Detected task reference(s) (%s), but no connected MCP tracker returned task details.", strings.Join(uniqueKeys, ", "))
		verdictMsg = reason
		couldntReadReason = &reason
	} else if len(fetchedTasks) > 0 {
		// Evaluate PR diff against task acceptance criteria using LLM gateway when configured.
		slot, slotErr := resolveWorkspaceModelSlot(r.Context(), c.repo, c.llmGateway, wsID, repoFullName, "")
		if slotErr != nil {
			verdictStatus = "skipped"
			passed = true
			reason := fmt.Sprintf("Loaded %d task(s) from MCP, but AI verification could not run: %v", len(fetchedTasks), slotErr)
			verdictMsg = reason
			couldntReadReason = &reason
		} else {
			prDiffCtx, _ := buildBoundedPRContext(prFiles, 24000)
			var taskCtx strings.Builder
			for _, ft := range fetchedTasks {
				fmt.Fprintf(&taskCtx, "Task %s (%s): %s\nDescription:\n%s\nCriteria: %v\n\n",
					ft.ID, ft.Lookup.Tracker, ft.Lookup.Title, ft.Lookup.Description, ft.Lookup.Criteria)
			}
			evalSchema := map[string]any{
				"type": "object",
				"properties": map[string]any{
					"verdictStatus": map[string]any{"type": "string"},
					"passed":        map[string]any{"type": "boolean"},
					"message":       map[string]any{"type": "string"},
					"requirements": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"taskId":      map[string]any{"type": "string"},
								"requirement": map[string]any{"type": "string"},
								"state":       map[string]any{"type": "string"},
								"note":        map[string]any{"type": "string"},
							},
							"required": []string{"taskId", "requirement", "state"},
						},
					},
					"outOfScope": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"change": map[string]any{"type": "string"},
							},
							"required": []string{"change"},
						},
					},
				},
				"required": []string{"verdictStatus", "passed", "message", "requirements"},
			}
			var evalOut struct {
				VerdictStatus string `json:"verdictStatus"`
				Passed        bool   `json:"passed"`
				Message       string `json:"message"`
				Requirements  []struct {
					TaskID      string `json:"taskId"`
					Requirement string `json:"requirement"`
					State       string `json:"state"`
					Note        string `json:"note"`
				} `json:"requirements"`
				OutOfScope []struct {
					Change string `json:"change"`
				} `json:"outOfScope"`
			}
			sysPrompt := "You verify pull request diffs against linked project-management ticket acceptance criteria. State must be one of: met, partial, missing, check_manually."
			if strings.TrimSpace(req.Settings.TeamGuidance) != "" {
				sysPrompt += "\nTeam Guidance:\n" + req.Settings.TeamGuidance
			}
			userPrompt := fmt.Sprintf("PR #%d: %s\n\nTasks:\n%s\nChanged Files & Diff:\n%s", prNum, prTitle, taskCtx.String(), prDiffCtx)
			_, llmErr := c.llmGateway.Engine().RunStructured(
				r.Context(),
				*slot,
				[]kernel.ChatMessage{
					{Role: "system", Content: sysPrompt},
					{Role: "user", Content: userPrompt},
				},
				evalSchema,
				&evalOut,
				llm.WithTemperature(0.1),
				llm.WithMaxTokens(2048),
			)
			if llmErr != nil {
				verdictStatus = "skipped"
				passed = true
				reason := fmt.Sprintf("LLM acceptance-criteria verification failed: %v", llmErr)
				verdictMsg = reason
				couldntReadReason = &reason
			} else {
				passed = evalOut.Passed
				verdictMsg = evalOut.Message
				switch evalOut.VerdictStatus {
				case "compliant", "issues_found", "task_too_thin":
					verdictStatus = evalOut.VerdictStatus
				default:
					if evalOut.Passed {
						verdictStatus = "compliant"
					} else {
						verdictStatus = "issues_found"
					}
				}
				reqsByTask := map[string][]map[string]any{}
				for _, rItem := range evalOut.Requirements {
					st := strings.ToLower(strings.TrimSpace(rItem.State))
					switch st {
					case "met":
						metCount++
					case "partial":
						partialCount++
					case "missing":
						missingCount++
					default:
						st = "check_manually"
					}
					reqsByTask[rItem.TaskID] = append(reqsByTask[rItem.TaskID], map[string]any{
						"requirement": rItem.Requirement,
						"state":       st,
						"note":        rItem.Note,
					})
				}
				outOfScopeList := make([]map[string]any, 0, len(evalOut.OutOfScope))
				for _, o := range evalOut.OutOfScope {
					outOfScopeCount++
					outOfScopeList = append(outOfScopeList, map[string]any{"change": o.Change})
				}
				for _, ft := range fetchedTasks {
					tReqs := reqsByTask[ft.ID]
					if tReqs == nil {
						tReqs = []map[string]any{}
					}
					verdictTasks = append(verdictTasks, map[string]any{
						"tracker":      ft.Lookup.Tracker,
						"id":           ft.ID,
						"title":        ft.Lookup.Title,
						"passed":       passed,
						"requirements": tReqs,
						"outOfScope":   outOfScopeList,
					})
				}
			}
		}
	}

	var teamUUID *uuid.UUID
	if tid, pErr := uuid.Parse(strings.TrimSpace(req.TeamID)); pErr == nil && tid != uuid.Nil {
		teamUUID = &tid
	}
	primaryTracker, primaryTask := "", ""
	if len(fetchedTasks) > 0 {
		primaryTracker = fetchedTasks[0].Lookup.Tracker
		primaryTask = fetchedTasks[0].ID
	} else if len(uniqueKeys) > 0 {
		primaryTask = uniqueKeys[0]
	}
	_ = c.repo.RecordBusinessLogicRun(
		r.Context(), wsID, teamUUID, matchedRepoID, prNum, prAuthor,
		primaryTracker, primaryTask, verdictStatus,
		metCount, partialCount, missingCount, outOfScopeCount, couldntReadReason,
	)

	commentBody := fmt.Sprintf("### ScanDrix Business Logic Check\n\n%s", verdictMsg)
	payload := map[string]any{
		"pullRequest": map[string]any{
			"number":         prNum,
			"url":            req.PRURL,
			"title":          prTitle,
			"repositoryName": repoFullName,
		},
		"references": refs,
		"attempts":   attempts,
		"trackers":   trackers,
		"tasks":      tasks,
		"verdict": map[string]any{
			"status":  verdictStatus,
			"passed":  passed,
			"message": verdictMsg,
			"tasks":   verdictTasks,
		},
		"comment": map[string]any{
			"posted":        false,
			"body":          commentBody,
			"editsExisting": false,
		},
	}
	payloadBytes, _ := json.Marshal(payload)
	token, saveErr := c.repo.SaveBusinessLogicPreview(r.Context(), wsID, matchedRepoID, prNum, req.PRURL, commentBody, payloadBytes)
	if saveErr != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating preview token", saveErr)
		return
	}
	payload["previewToken"] = token

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(payload)
}

func (c *BusinessLogicController) handlePostTestResult(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	var req struct {
		PreviewToken string `json:"previewToken"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.PreviewToken) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "previewToken is required", err)
		return
	}

	commentBody, prNum, repoID, err := c.repo.MarkBusinessLogicPreviewPosted(r.Context(), wsID, req.PreviewToken)
	if err != nil || repoID == nil || prNum <= 0 {
		writeJSONError(w, r, http.StatusNotFound, "preview token not found or expired", err)
		return
	}
	if c.scmResolver == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "SCM integration unavailable", nil)
		return
	}
	scmCtx, err := c.scmResolver.Resolve(r.Context(), wsID, *repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "failed resolving workspace SCM integration", err)
		return
	}
	if _, err := scmCtx.Adapter.CreateCommentInPullRequest(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, prNum, commentBody); err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "failed posting comment to PR", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"posted": "created"})
}

func (c *BusinessLogicController) handleIntentCockpit(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	end := time.Now().UTC()
	start := end.AddDate(0, 0, -30)
	if raw := r.URL.Query().Get("startDate"); raw != "" {
		if t, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			start = t.UTC()
		} else if t, parseErr := time.Parse("2006-01-02", raw); parseErr == nil {
			start = t.UTC()
		}
	}
	if raw := r.URL.Query().Get("endDate"); raw != "" {
		if t, parseErr := time.Parse(time.RFC3339, raw); parseErr == nil {
			end = t.UTC()
		} else if t, parseErr := time.Parse("2006-01-02", raw); parseErr == nil {
			end = t.UTC().Add(24 * time.Hour)
		}
	}
	var teamUUID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("teamId")); raw != "" {
		if tid, parseErr := uuid.Parse(raw); parseErr == nil {
			teamUUID = &tid
		}
	}
	repoFilter := strings.TrimSpace(r.URL.Query().Get("repository"))

	res, err := c.repo.GetIntentCockpit(r.Context(), wsID, start, end, teamUUID, repoFilter)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying intent cockpit", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func parsePullRequestURL(raw string) (string, int, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", 0, fmt.Errorf("invalid pull request URL")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	// GitHub: owner/repo/pull/123
	// Bitbucket: owner/repo/pull-requests/123
	// GitLab: owner/[subgroup/...]repo/-/merge_requests/123 (or without /-/)
	for k := 0; k+1 < len(parts); k++ {
		seg := parts[k]
		if seg != "pull" && seg != "pull-requests" && seg != "merge_requests" {
			continue
		}
		n, convErr := strconv.Atoi(parts[k+1])
		if convErr != nil || n <= 0 {
			continue
		}
		repoEnd := k
		if repoEnd > 0 && parts[repoEnd-1] == "-" {
			repoEnd--
		}
		if repoEnd >= 2 {
			return strings.Join(parts[:repoEnd], "/"), n, nil
		}
	}
	return "", 0, fmt.Errorf("could not extract repository and pull request number from URL")
}
