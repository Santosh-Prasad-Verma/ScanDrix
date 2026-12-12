package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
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
	"github.com/scandrix/backend/internal/platform/domain/types"
)

// CustomAgentsController exposes /code-review/custom-agents endpoints.
type CustomAgentsController struct {
	repo        *database.Repository
	scmResolver *apiservices.SCMContextResolver
	llmGateway  *llm.Gateway
}

// NewCustomAgentsController constructs the Custom Agents controller.
func NewCustomAgentsController(repo *database.Repository, scmResolver *apiservices.SCMContextResolver, gw *llm.Gateway) *CustomAgentsController {
	return &CustomAgentsController{
		repo:        repo,
		scmResolver: scmResolver,
		llmGateway:  gw,
	}
}

// Routes mounts /code-review/custom-agents endpoints.
func (c *CustomAgentsController) Routes() chi.Router {
	r := chi.NewRouter()

	r.Get("/status", c.handleStatus)
	r.Post("/resolve", c.handleResolve)
	r.Post("/try", c.handleTryStart)
	r.Get("/try/{runId}", c.handleTryPoll)

	return r
}

func (c *CustomAgentsController) handleStatus(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	if c.repo == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}

	windowDays := 30
	if raw := r.URL.Query().Get("windowDays"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil && n > 0 && n <= 365 {
			windowDays = n
		}
	}
	var repoID *uuid.UUID
	if rawRepo := strings.TrimSpace(r.URL.Query().Get("repositoryId")); rawRepo != "" && !strings.EqualFold(rawRepo, "global") {
		if rid, parseErr := c.resolveRepositoryUUID(r.Context(), wsID, rawRepo); parseErr == nil {
			repoID = &rid
		}
	}

	agents, err := c.repo.GetCustomAgentsStatus(r.Context(), wsID, repoID, windowDays)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying custom agent status", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"windowDays": windowDays,
		"agents":     agents,
	})
}

func (c *CustomAgentsController) handleResolve(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}

	var req struct {
		RepositoryID string `json:"repositoryId"`
		TeamID       string `json:"teamId"`
		Discover     bool   `json:"discover"`
		Knowledge    []struct {
			Path       string `json:"path"`
			Kind       string `json:"kind"`
			Repository string `json:"repository"`
			Ref        string `json:"ref"`
			LinkedTo   []any  `json:"linkedTo"`
		} `json:"knowledge"`
		Source *struct {
			Repository string `json:"repository"`
			Ref        string `json:"ref"`
		} `json:"source"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoName := "global"
	branch := "main"
	repoIDStr := req.RepositoryID
	var candidates []map[string]any
	var discoveredAvailable bool
	var discoveredReason string
	var connectedRepos []string

	if c.repo != nil {
		if repos, listErr := c.repo.ListTrackedRepositories(r.Context(), wsID); listErr == nil {
			for _, tr := range repos {
				connectedRepos = append(connectedRepos, tr.NamespacePath)
				if tr.ID.String() == req.RepositoryID {
					repoName = tr.NamespacePath
					if tr.DefaultBranch != "" {
						branch = tr.DefaultBranch
					}
				}
			}
		}
	}

	if req.RepositoryID != "" && !strings.EqualFold(req.RepositoryID, "global") && c.scmResolver != nil {
		if rid, parseErr := c.resolveRepositoryUUID(r.Context(), wsID, req.RepositoryID); parseErr == nil {
			scmCtx, scmErr := c.scmResolver.Resolve(r.Context(), wsID, rid)
			if scmErr != nil {
				discoveredReason = scmErr.Error()
			} else {
				repoName = scmCtx.Tracked.NamespacePath
				if scmCtx.Tracked.DefaultBranch != "" {
					branch = scmCtx.Tracked.DefaultBranch
				}
				if req.Discover {
					tree, treeErr := scmCtx.Adapter.GetRepositoryTree(r.Context(), scmCtx.OrgData, scmCtx.Descriptor.FullName)
					if treeErr != nil {
						discoveredReason = treeErr.Error()
					} else {
						discoveredAvailable = true
						for _, item := range tree {
							if item == nil || item.Type == "tree" || item.Type == "dir" {
								continue
							}
							lower := strings.ToLower(item.Path)
							base := strings.ToLower(filepath.Base(item.Path))
							if base == "skill.md" || strings.HasSuffix(lower, ".md") || strings.Contains(lower, "agents") || strings.Contains(lower, ".scandrix") || strings.Contains(lower, ".drixy") {
								kind := "doc"
								if base == "skill.md" || strings.Contains(lower, "/skills/") {
									kind = "skill"
								}
								candidates = append(candidates, map[string]any{
									"path":            item.Path,
									"kind":            kind,
									"name":            filepath.Base(item.Path),
									"drixyRuleSource": false,
									"kodyRuleSource":  false,
								})
							}
							if len(candidates) >= 60 {
								break
							}
						}
					}
				}
			}
		}
	}

	mcpIntegrations := make([]map[string]any, 0)
	if c.repo != nil {
		if sources, mcpErr := c.repo.ListWorkspaceMCPTaskSources(r.Context(), wsID); mcpErr == nil {
			for _, src := range sources {
				toolsRaw, _ := src["tools"].([]string)
				toolObjs := make([]map[string]any, 0, len(toolsRaw))
				for _, t := range toolsRaw {
					toolObjs = append(toolObjs, map[string]any{"name": t})
				}
				mcpIntegrations = append(mcpIntegrations, map[string]any{
					"integrationId": src["integrationId"],
					"name":          src["name"],
					"tools":         toolObjs,
				})
			}
		}
	}

	items := make([]map[string]any, 0, len(req.Knowledge))
	for _, k := range req.Knowledge {
		items = append(items, map[string]any{
			"path":            k.Path,
			"kind":            k.Kind,
			"found":           true,
			"name":            filepath.Base(k.Path),
			"issues":          []any{},
			"linkedTo":        k.LinkedTo,
			"drixyRuleSource": false,
			"kodyRuleSource":  false,
			"repository":      k.Repository,
			"ref":             k.Ref,
			"branch":          branch,
		})
	}

	knowledgeSection := map[string]any{
		"status":                "ok",
		"items":                 items,
		"budgets":               []any{},
		"candidates":            candidates,
		"connectedRepositories": connectedRepos,
		"discoveredIn": map[string]any{
			"branch":    branch,
			"available": discoveredAvailable,
			"reason":    discoveredReason,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"repository": map[string]any{
			"id":     repoIDStr,
			"name":   repoName,
			"branch": branch,
		},
		"agentIssues": []string{},
		"astGrep": map[string]any{
			"ruleCount": 0,
			"ruleIds":   []string{},
			"errors":    []string{},
		},
		"knowledge": knowledgeSection,
		"mcp": map[string]any{
			"status":       "ok",
			"integrations": mcpIntegrations,
		},
	})
}

func (c *CustomAgentsController) handleTryStart(w http.ResponseWriter, r *http.Request) {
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
		RepositoryID string `json:"repositoryId"`
		PRNumber     int    `json:"prNumber"`
		PRURL        string `json:"prUrl"`
		Agent        struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Instructions string `json:"instructions"`
			Scope        struct {
				Include []string `json:"include"`
				Exclude []string `json:"exclude"`
			} `json:"scope"`
			Models struct {
				Run string `json:"run"`
			} `json:"models"`
		} `json:"agent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid request payload", err)
		return
	}

	repoID, err := c.resolveRepositoryUUID(r.Context(), wsID, req.RepositoryID)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repositoryId", err)
		return
	}
	if req.PRNumber <= 0 && strings.TrimSpace(req.PRURL) != "" {
		if _, parsedPR, urlErr := parsePullRequestURL(req.PRURL); urlErr == nil && parsedPR > 0 {
			req.PRNumber = parsedPR
		}
	}
	if req.PRNumber <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "prNumber must be positive", nil)
		return
	}

	start := time.Now()
	status := "completed"
	var reason string
	var warnings []map[string]any
	findings := make([]map[string]any, 0)
	toolCalls := make([]map[string]any, 0)

	if c.scmResolver == nil {
		status = "failed"
		reason = "SCM integration is not configured on this server"
	} else {
		scmCtx, scmErr := c.scmResolver.Resolve(r.Context(), wsID, repoID)
		if scmErr != nil {
			status = "failed"
			reason = scmErr.Error()
		} else {
			files, filesErr := scmCtx.Adapter.GetFilesByPullRequestId(r.Context(), scmCtx.OrgData, &scmCtx.Descriptor, req.PRNumber)
			if filesErr != nil {
				status = "failed"
				reason = fmt.Sprintf("could not load PR #%d diff: %v", req.PRNumber, filesErr)
			} else {
				toolCalls = append(toolCalls, map[string]any{
					"tool":          "scm.get_pull_request_files",
					"input":         fmt.Sprintf("%s#%d", scmCtx.Descriptor.FullName, req.PRNumber),
					"outputPreview": fmt.Sprintf("Loaded %d changed file(s)", len(files)),
					"durationMs":    time.Since(start).Milliseconds(),
				})

				scopedFiles := make([]*types.PullRequestFile, 0, len(files))
				for _, f := range files {
					if f != nil && matchesAgentScope(f.Filename, req.Agent.Scope.Include, req.Agent.Scope.Exclude) {
						scopedFiles = append(scopedFiles, f)
					}
				}
				if len(scopedFiles) == 0 {
					status = "skipped"
					reason = fmt.Sprintf("None of the %d changed files matched the agent scope filters.", len(files))
				} else {
					slot, slotErr := resolveWorkspaceModelSlot(r.Context(), c.repo, c.llmGateway, wsID, scmCtx.Descriptor.FullName, req.Agent.Models.Run)
					if slotErr != nil {
						warnings = append(warnings, map[string]any{
							"kind":   "llm_unavailable",
							"detail": slotErr.Error(),
						})
						status = "incomplete"
						reason = slotErr.Error()
					} else {
						prDiffCtx, includedFiles := buildBoundedPRContext(scopedFiles, 28000)
						agentInstructions := strings.TrimSpace(req.Agent.Instructions)
						if agentInstructions == "" {
							agentInstructions = "Review the pull request diff for correctness bugs, security vulnerabilities, and architectural regressions."
						}
						sysPrompt := fmt.Sprintf("You are custom code review agent %q.\nInstructions:\n%s\n\nReturn ONLY verified findings grounded strictly in the provided diff lines.", req.Agent.Name, agentInstructions)
						userPrompt := fmt.Sprintf("Repository: %s\nPull Request: #%d\nIncluded Files (%d/%d):\n\n%s",
							scmCtx.Descriptor.FullName, req.PRNumber, len(includedFiles), len(scopedFiles), prDiffCtx)

						findingSchema := map[string]any{
							"type": "object",
							"properties": map[string]any{
								"summary": map[string]any{"type": "string"},
								"findings": map[string]any{
									"type": "array",
									"items": map[string]any{
										"type": "object",
										"properties": map[string]any{
											"file":      map[string]any{"type": "string"},
											"lineStart": map[string]any{"type": "integer"},
											"lineEnd":   map[string]any{"type": "integer"},
											"severity":  map[string]any{"type": "string"},
											"kind":      map[string]any{"type": "string"},
											"summary":   map[string]any{"type": "string"},
											"body":      map[string]any{"type": "string"},
											"comment":   map[string]any{"type": "string"},
											"wouldPost": map[string]any{"type": "boolean"},
										},
										"required": []string{"file", "severity", "summary", "body", "wouldPost"},
									},
								},
							},
							"required": []string{"summary", "findings"},
						}

						var llmOut struct {
							Summary  string `json:"summary"`
							Findings []struct {
								File      string `json:"file"`
								LineStart int    `json:"lineStart"`
								LineEnd   int    `json:"lineEnd"`
								Severity  string `json:"severity"`
								Kind      string `json:"kind"`
								Summary   string `json:"summary"`
								Body      string `json:"body"`
								Comment   string `json:"comment"`
								WouldPost bool   `json:"wouldPost"`
							} `json:"findings"`
						}

						llmStart := time.Now()
						msgs := []kernel.ChatMessage{
							{Role: "system", Content: sysPrompt},
							{Role: "user", Content: userPrompt},
						}
						execRes, llmErr := c.llmGateway.Engine().RunStructured(
							r.Context(),
							*slot,
							msgs,
							findingSchema,
							&llmOut,
							llm.WithTemperature(0.1),
							llm.WithMaxTokens(4096),
						)
						if llmErr != nil {
							status = "failed"
							reason = fmt.Sprintf("custom agent model execution failed: %v", llmErr)
							toolCalls = append(toolCalls, map[string]any{
								"tool":       "llm.agent_review",
								"input":      slot.Model,
								"error":      llmErr.Error(),
								"durationMs": time.Since(llmStart).Milliseconds(),
							})
						} else {
							tokenTotal := 0
							if execRes != nil {
								tokenTotal = execRes.Usage.TotalTokens
							}
							toolCalls = append(toolCalls, map[string]any{
								"tool":          "llm.agent_review",
								"input":         slot.Model,
								"outputPreview": fmt.Sprintf("Analyzed %d file(s), %d finding(s), %d tokens", len(includedFiles), len(llmOut.Findings), tokenTotal),
								"durationMs":    time.Since(llmStart).Milliseconds(),
							})
							for _, lf := range llmOut.Findings {
								kind := strings.ToLower(strings.TrimSpace(lf.Kind))
								if kind != "convention" {
									kind = "bug"
								}
								commentText := strings.TrimSpace(lf.Comment)
								if commentText == "" {
									commentText = lf.Body
								}
								findings = append(findings, map[string]any{
									"file":      lf.File,
									"lineStart": lf.LineStart,
									"lineEnd":   lf.LineEnd,
									"severity":  strings.ToLower(strings.TrimSpace(lf.Severity)),
									"kind":      kind,
									"summary":   lf.Summary,
									"body":      lf.Body,
									"verdict":   "kept",
									"wouldPost": lf.WouldPost,
									"comment":   commentText,
								})
							}
							if len(includedFiles) < len(scopedFiles) {
								warnings = append(warnings, map[string]any{
									"kind":   "context_truncated",
									"detail": fmt.Sprintf("Evaluated %d of %d scoped files due to prompt context budget.", len(includedFiles), len(scopedFiles)),
								})
							}
						}
					}
				}
			}
		}
	}

	traceObj := map[string]any{
		"status":       status,
		"reason":       reason,
		"models":       map[string]any{"run": req.Agent.Models.Run},
		"skillsOpened": []any{},
		"toolCalls":    toolCalls,
		"findings":     findings,
		"warnings":     warnings,
		"durationMs":   time.Since(start).Milliseconds(),
	}
	traceBytes, _ := json.Marshal(traceObj)

	runID, err := c.repo.CreateCustomAgentTryRun(r.Context(), wsID, &repoID, req.Agent.ID, req.PRNumber, status, traceBytes)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving custom agent try run", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"runId":  runID.String(),
		"status": "done",
		"result": traceObj,
		"trace":  traceObj,
	})
}

func (c *CustomAgentsController) handleTryPoll(w http.ResponseWriter, r *http.Request) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", nil)
		return
	}
	runID, err := uuid.Parse(chi.URLParam(r, "runId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid runId", err)
		return
	}
	status, traceRaw, err := c.repo.GetCustomAgentTryRun(r.Context(), wsID, runID)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "try run not found", err)
		return
	}
	var trace any
	_ = json.Unmarshal(traceRaw, &trace)
	viewStatus := "done"
	if status == "running" && trace == nil {
		viewStatus = "running"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"runId":  runID.String(),
		"status": viewStatus,
		"result": trace,
		"trace":  trace,
	})
}

func (c *CustomAgentsController) resolveRepositoryUUID(ctx context.Context, wsID uuid.UUID, raw string) (uuid.UUID, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return uuid.Nil, fmt.Errorf("repositoryId is required")
	}
	if id, err := uuid.Parse(ref); err == nil {
		return id, nil
	}
	if c.repo != nil {
		if repos, err := c.repo.ListTrackedRepositories(ctx, wsID); err == nil {
			for _, tr := range repos {
				if strings.EqualFold(tr.ExternalID, ref) || strings.EqualFold(tr.NamespacePath, ref) {
					return tr.ID, nil
				}
			}
		}
	}
	return uuid.Nil, fmt.Errorf("unknown repositoryId: %s", ref)
}
