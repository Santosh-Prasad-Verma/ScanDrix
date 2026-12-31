package controllers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	harnessDomain "github.com/scandrix/backend/internal/agentharness/domain"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (c *ExplainController) handleToggleViewedFile(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		FilePath string `json:"filePath"`
		BlobSHA  string `json:"blobSha"`
		Viewed   bool   `json:"viewed"`
	}
	if !decodeBoundedJSON(w, r, &body, 16<<10) {
		return
	}
	if strings.TrimSpace(body.FilePath) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "filePath is required", nil)
		return
	}
	if err := c.store.SetViewedFile(r.Context(), wsID, profile.ID, repoID, prNum, body.FilePath, body.BlobSHA, body.Viewed); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting viewed state", err)
		return
	}

	// On GitHub, best-effort native GraphQL markFileAsViewed / unmarkFileAsViewed via acting user OAuth.
	syncedNative := false
	provider, repoNS, _, _, _, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	if provider == "github" && repoNS != "" {
		if userTok, _, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, "github"); tokErr == nil && userTok != "" {
			if parts := strings.SplitN(repoNS, "/", 2); len(parts) == 2 && c.ghGraphQL != nil {
				var prIDRes struct {
					Repository struct {
						PullRequest struct {
							ID string `json:"id"`
						} `json:"pullRequest"`
					} `json:"repository"`
				}
				q := `query($owner:String!,$name:String!,$num:Int!){repository(owner:$owner,name:$name){pullRequest(number:$num){id}}}`
				if c.ghGraphQL.ExecuteQuery(r.Context(), userTok, q, map[string]any{"owner": parts[0], "name": parts[1], "num": prNum}, &prIDRes) == nil && prIDRes.Repository.PullRequest.ID != "" {
					mut := `mutation($prId:ID!,$path:String!){markFileAsViewed(input:{pullRequestId:$prId,path:$path}){clientMutationId}}`
					if !body.Viewed {
						mut = `mutation($prId:ID!,$path:String!){unmarkFileAsViewed(input:{pullRequestId:$prId,path:$path}){clientMutationId}}`
					}
					if c.ghGraphQL.ExecuteQuery(r.Context(), userTok, mut, map[string]any{"prId": prIDRes.Repository.PullRequest.ID, "path": body.FilePath}, nil) == nil {
						syncedNative = true
					}
				}
			}
		}
	}
	viewed, _ := c.store.ListViewedFiles(r.Context(), wsID, profile.ID, repoID, prNum)
	writePlatformJSON(w, http.StatusOK, map[string]any{"viewedFiles": viewed, "syncedNative": syncedNative})
}

func (c *ExplainController) handleListThreads(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	threads, err := c.store.ListChatThreads(r.Context(), wsID, repoID, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing explain threads", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"threads": threads})
}

func (c *ExplainController) handleCreateThread(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot create range-anchored Q&A threads", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		SnapshotID string `json:"snapshotId"`
		AnchorKind string `json:"anchorKind"`
		LayerID    string `json:"layerId"`
		FilePath   string `json:"filePath"`
		LineStart  int    `json:"lineStart"`
		LineEnd    int    `json:"lineEnd"`
	}
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	snapID, err := uuid.Parse(strings.TrimSpace(body.SnapshotID))
	if err != nil || snapID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid snapshotId is required", err)
		return
	}
	snap, err := c.store.GetSnapshot(r.Context(), wsID, snapID)
	if err != nil || snap == nil || snap.RepositoryID != repoID || snap.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "snapshot not found for this pull request", err)
		return
	}
	if snap.Provider == "azure_devops" {
		writeJSONError(w, r, http.StatusForbidden, "Q&A chat is unavailable on read-only Azure DevOps snapshots", nil)
		return
	}
	anchor := strings.ToLower(strings.TrimSpace(body.AnchorKind))
	if anchor != "overview" && anchor != "layer" && anchor != "file" && anchor != "range" {
		anchor = "overview"
	}
	var layerPtr *uuid.UUID
	if lid, lErr := uuid.Parse(strings.TrimSpace(body.LayerID)); lErr == nil && lid != uuid.Nil {
		layerPtr = &lid
	}
	th, err := c.store.CreateChatThread(r.Context(), explain.ExplainChatThread{
		WorkspaceID:     wsID,
		RepositoryID:    repoID,
		PullNumber:      prNum,
		SnapshotID:      snapID,
		AnchorKind:      anchor,
		LayerID:         layerPtr,
		FilePath:        body.FilePath,
		LineStart:       body.LineStart,
		LineEnd:         body.LineEnd,
		CreatedByUserID: profile.ID,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating Q&A thread", err)
		return
	}
	writePlatformJSON(w, http.StatusCreated, map[string]any{"thread": th})
}

func (c *ExplainController) handleListMessages(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	threadID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "threadId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid threadId is required", err)
		return
	}
	th, err := c.store.GetChatThread(r.Context(), wsID, threadID)
	if err != nil || th == nil || th.RepositoryID != repoID || th.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "thread not found for this pull request", err)
		return
	}
	msgs, recovered, err := c.store.ListChatMessages(r.Context(), wsID, threadID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading Q&A messages", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"messages":            msgs,
		"recoveredStaleCount": recovered,
		"staleRecoveredCount": recovered,
	})
}

func (c *ExplainController) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot send Q&A messages", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	threadID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "threadId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid threadId is required", err)
		return
	}
	var body struct {
		Prompt string `json:"prompt"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	prompt := strings.TrimSpace(body.Prompt)
	if prompt == "" {
		writeJSONError(w, r, http.StatusBadRequest, "prompt is required", nil)
		return
	}

	th, err := c.store.GetChatThread(r.Context(), wsID, threadID)
	if err != nil || th == nil || th.RepositoryID != repoID || th.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "thread not found for this pull request", err)
		return
	}

	// Single in-flight generation lock + lazy 10m stale recovery
	active, err := c.store.HasActiveGeneration(r.Context(), wsID, threadID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed checking thread state", err)
		return
	}
	if active {
		writeJSONError(w, r, http.StatusConflict, "another response is currently generating on this thread; stop it first", nil)
		return
	}

	userMsg, err := c.store.SaveChatMessage(r.Context(), explain.ExplainChatMessage{
		WorkspaceID:  wsID,
		ThreadID:     threadID,
		Role:         "user",
		AuthorUserID: &profile.ID,
		Status:       "complete",
		ContentMD:    prompt,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving user message", err)
		return
	}

	snap, _ := c.store.GetSnapshot(r.Context(), wsID, th.SnapshotID)
	caps := explain.CapabilitiesForProvider("github")
	if snap != nil {
		caps = explain.CapabilitiesForProvider(snap.Provider)
	}

	// Persist initial generating assistant message so Stop button can cancel mid-flight
	asstMsg, err := c.store.SaveChatMessage(r.Context(), explain.ExplainChatMessage{
		WorkspaceID: wsID,
		ThreadID:    threadID,
		Role:        "assistant",
		Status:      "generating",
		ContentMD:   "",
		TraceSteps: []explain.TraceStep{
			{Kind: "repo", Label: "Inspecting repository content", Status: "active"},
			{Kind: "connected", Label: "Searching connected resources", Status: "active"},
			{Kind: "web", Label: "Searching the web", Status: "active"},
		},
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed initializing assistant turn", err)
		return
	}

	// Execute 3-kind live trace grounded in pinned snapshot, Knowledge Base, and optional web/LLM
	var traces []explain.TraceStep
	var contextSnippets []string

	// Trace 1: Inspecting repository content (pinned snapshot + SCM at snapshot head_sha)
	if !caps.SupportsRepoTrace {
		traces = append(traces, explain.TraceStep{
			Kind:   "repo",
			Label:  "Inspecting repository content",
			Status: "error",
			Detail: "Repository inspection client unavailable on this provider.",
		})
	} else {
		repoDetail := "Inspected pinned snapshot layers and AST semantic entities."
		if snap != nil {
			for _, sd := range snap.SemanticDiffs {
				if th.FilePath == "" || sd.FilePath == th.FilePath {
					contextSnippets = append(contextSnippets, fmt.Sprintf("File %s (%s, %d entities)", sd.FilePath, sd.Language, len(sd.Entities)))
				}
			}
			for _, rs := range snap.RangeSummaries {
				if th.FilePath == "" || rs.FilePath == th.FilePath {
					contextSnippets = append(contextSnippets, fmt.Sprintf("Range %s:%d-%d (%s): %s", rs.FilePath, rs.LineStart, rs.LineEnd, rs.Complexity, rs.SummaryMD))
				}
			}
		}
		traces = append(traces, explain.TraceStep{
			Kind:   "repo",
			Label:  "Inspecting repository content",
			Status: "complete",
			Detail: repoDetail,
		})
	}

	// Trace 2: Searching connected resources (Knowledge Base + Indexed Issues)
	connectedHits := 0
	if c.kbStore != nil {
		targetPublic := snap != nil && snap.IsPublicRepo
		if chunks, kbErr := c.kbStore.QueryKnowledgeChunks(r.Context(), wsID, docdiscovery.KnowledgeChunkQuery{
			Term:               prompt,
			TargetRepoIsPublic: targetPublic,
			Limit:              3,
		}); kbErr == nil && len(chunks) > 0 {
			connectedHits += len(chunks)
			for _, ch := range chunks {
				contextSnippets = append(contextSnippets, fmt.Sprintf("KB %s: %s", ch.FilePath, ch.Content))
			}
		}
	}
	if c.intelStore != nil {
		vis := "private"
		if snap != nil && snap.IsPublicRepo {
			vis = "public"
		}
		if matches, _, iErr := c.intelStore.SearchHybridIssues(r.Context(), wsID, &th.RepositoryID, vis, uuid.Nil, prompt, nil, 3); iErr == nil && len(matches) > 0 {
			connectedHits += len(matches)
			for _, m := range matches {
				contextSnippets = append(contextSnippets, fmt.Sprintf("Issue %s: %s", m.ExternalIssueKey, m.Title))
			}
		}
	}
	traces = append(traces, explain.TraceStep{
		Kind:   "connected",
		Label:  "Searching connected resources",
		Status: "complete",
		Detail: fmt.Sprintf("Checked Knowledge Repositories & indexed issues (%d match(es)).", connectedHits),
	})

	// Trace 3: Searching the web (only if explicit web search integration configured, otherwise mark unavailable/skipped honestly)
	traces = append(traces, explain.TraceStep{
		Kind:   "web",
		Label:  "Searching the web",
		Status: "complete",
		Detail: "No external web search provider enabled; answered from pinned commit & workspace resources.",
	})

	// Synthesize answer via workspace LLM gateway if available; otherwise structured snapshot-grounded answer.
	answerMD := ""
	if c.llmGw != nil && c.llmGw.Engine() != nil {
		if slot, slotErr := resolveWorkspaceModelSlot(r.Context(), c.repo, c.llmGw, wsID, "", ""); slotErr == nil && slot != nil {
			if runner, rErr := c.llmGw.Engine().BuildAgentRunner(*slot); rErr == nil && runner != nil {
				sys := "You are ScanDrix Explain Q&A. Answer strictly using the pinned snapshot context and cited files/lines. Never fabricate code that was not provided."
				userPrompt := fmt.Sprintf("Snapshot Head SHA: %s\nAnchor: %s (%s:%d-%d)\nContext:\n%s\n\nQuestion:\n%s",
					func() string {
						if snap != nil {
							return snap.HeadSHA
						}
						return ""
					}(),
					th.AnchorKind, th.FilePath, th.LineStart, th.LineEnd,
					strings.Join(contextSnippets, "\n"), prompt)
				if res, runErr := runner.Run(r.Context(), contracts.AgentSpec{
					ID:           "explain-qa",
					AgentName:    "explain-qa",
					SystemPrompt: sys,
					MaxSteps:     2,
				}, contracts.AgentRunInput{
					Prompt: userPrompt,
				}, contracts.ToolContext{
					Context: r.Context(),
				}); runErr == nil && res != nil {
					if txt := strings.TrimSpace(harnessDomain.FinalText(res)); txt != "" {
						answerMD = txt
					}
				}
			}
		}
	}
	if answerMD == "" {
		var sb strings.Builder
		headStr := "pinned snapshot"
		if snap != nil && snap.HeadSHA != "" {
			headStr = "`" + snap.HeadSHA + "`"
		}
		sb.WriteString(fmt.Sprintf("Grounded response for %s (anchor `%s`", headStr, th.AnchorKind))
		if th.FilePath != "" {
			sb.WriteString(fmt.Sprintf(" at `%s:%d-%d`", th.FilePath, th.LineStart, th.LineEnd))
		}
		sb.WriteString("):\n\n")
		if len(contextSnippets) == 0 {
			sb.WriteString("No matching range summaries or KB chunks were indexed for this anchor yet. Configure an LLM provider in AI Providers or compile a snapshot with full file diffs for deeper analysis.")
		} else {
			for _, s := range contextSnippets {
				sb.WriteString("- " + s + "\n")
			}
		}
		answerMD = sb.String()
	}

	var offer *explain.CodingActionOffer
	lowPrompt := strings.ToLower(prompt)
	if strings.Contains(lowPrompt, "fix") || strings.Contains(lowPrompt, "refactor") || strings.Contains(lowPrompt, "implement") {
		targetFiles := []string{}
		if th.FilePath != "" {
			targetFiles = append(targetFiles, th.FilePath)
		}
		offer = &explain.CodingActionOffer{
			Title:       "Start Coding Agent Task",
			Summary:     "Launch a sandboxed Coding Agent task anchored to this snapshot context.",
			TargetFiles: targetFiles,
			Prompt:      prompt,
		}
	}

	// Respect mid-flight Stop button if user stopped the message while generating
	if msgs, _, lErr := c.store.ListChatMessages(r.Context(), wsID, threadID); lErr == nil {
		for _, m := range msgs {
			if m.ID == asstMsg.ID && m.Status == "stopped" {
				writePlatformJSON(w, http.StatusOK, map[string]any{"userMessage": userMsg, "assistantMessage": m})
				return
			}
		}
	}

	asstMsg.Status = "complete"
	asstMsg.ContentMD = answerMD
	asstMsg.TraceSteps = traces
	asstMsg.CodingActionOffer = offer
	asstMsg.LastHeartbeatAt = time.Now().UTC()
	savedAsst, err := c.store.SaveChatMessage(r.Context(), *asstMsg)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed persisting assistant message", err)
		return
	}

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"userMessage":      userMsg,
		"assistantMessage": savedAsst,
	})
}

func (c *ExplainController) handleStopGeneration(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	threadID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "threadId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid threadId is required", err)
		return
	}
	th, err := c.store.GetChatThread(r.Context(), wsID, threadID)
	if err != nil || th == nil || th.RepositoryID != repoID || th.PullNumber != prNum {
		writeJSONError(w, r, http.StatusNotFound, "thread not found for this pull request", err)
		return
	}
	stopped, err := c.store.StopGeneratingMessages(r.Context(), wsID, threadID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed stopping generation", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"stoppedCount": stopped})
}

func (c *ExplainController) consumeVoiceQuota(ctx context.Context, wsID uuid.UUID, audioLen int64) error {
	maxReqs := c.voiceMaxDailyReqs
	if maxReqs <= 0 {
		maxReqs = defaultVoiceMaxDailyRequests
	}
	maxBytes := c.voiceMaxDailyBytes
	if maxBytes <= 0 {
		maxBytes = defaultVoiceMaxDailyBytes
	}
	dayKey := time.Now().UTC().Format("2006-01-02")

	if c.voiceRedis != nil {
		reqKey := fmt.Sprintf("scandrix:stt:reqs:%s:%s", wsID.String(), dayKey)
		byteKey := fmt.Sprintf("scandrix:stt:bytes:%s:%s", wsID.String(), dayKey)
		reqs, err := c.voiceRedis.Incr(ctx, reqKey).Result()
		if err == nil {
			if reqs == 1 {
				_ = c.voiceRedis.Expire(ctx, reqKey, 25*time.Hour).Err()
			}
			if int(reqs) > maxReqs {
				_ = c.voiceRedis.Decr(ctx, reqKey).Err()
				return fmt.Errorf("daily voice transcription request limit (%d) reached", maxReqs)
			}
			totalBytes, bErr := c.voiceRedis.IncrBy(ctx, byteKey, audioLen).Result()
			if bErr == nil {
				if totalBytes == audioLen {
					_ = c.voiceRedis.Expire(ctx, byteKey, 25*time.Hour).Err()
				}
				if totalBytes > maxBytes {
					_ = c.voiceRedis.DecrBy(ctx, byteKey, audioLen).Err()
					_ = c.voiceRedis.Decr(ctx, reqKey).Err()
					return fmt.Errorf("daily voice transcription audio byte cap (%d bytes) reached", maxBytes)
				}
			}
		}
	} else {
		c.voiceMu.Lock()
		if c.voiceDaily == nil {
			c.voiceDaily = make(map[uuid.UUID]voiceDayUsage)
		}
		cur := c.voiceDaily[wsID]
		if cur.day != dayKey {
			cur = voiceDayUsage{day: dayKey}
		}
		if cur.requests+1 > maxReqs {
			c.voiceMu.Unlock()
			return fmt.Errorf("daily voice transcription request limit (%d) reached", maxReqs)
		}
		if cur.bytes+audioLen > maxBytes {
			c.voiceMu.Unlock()
			return fmt.Errorf("daily voice transcription audio byte cap (%d bytes) reached", maxBytes)
		}
		cur.requests++
		cur.bytes += audioLen
		c.voiceDaily[wsID] = cur
		c.voiceMu.Unlock()
	}

	if c.budgetLimiter != nil {
		if _, _, _, _, exists := c.budgetLimiter.GetUsage(wsID); exists {
			estTokens := max(int64(500), audioLen/256)
			if err := c.budgetLimiter.ConsumeTokens(wsID, estTokens); err != nil {
				return fmt.Errorf("workspace AI token budget exceeded for voice transcription")
			}
		}
	}
	return nil
}

var allowedAudioExts = map[string]bool{
	".webm": true,
	".wav":  true,
	".mp3":  true,
	".m4a":  true,
	".ogg":  true,
	".flac": true,
}

func detectAudioExtension(data []byte) (string, bool) {
	if len(data) < 4 {
		return "", false
	}
	switch {
	case bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return ".webm", true
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE":
		return ".wav", true
	case bytes.HasPrefix(data, []byte("OggS")):
		return ".ogg", true
	case bytes.HasPrefix(data, []byte("fLaC")):
		return ".flac", true
	case bytes.HasPrefix(data, []byte("ID3")) || (data[0] == 0xFF && (data[1]&0xE0) == 0xE0):
		return ".mp3", true
	case len(data) >= 12 && string(data[4:8]) == "ftyp":
		return ".m4a", true
	default:
		return "", false
	}
}

func isAllowedAudioMime(mime string) bool {
	m := strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	if m == "" || m == "application/octet-stream" {
		return true
	}
	switch m {
	case "audio/webm", "video/webm", "audio/wav", "audio/x-wav", "audio/wave",
		"audio/mpeg", "audio/mp3", "audio/mp4", "audio/x-m4a", "audio/m4a",
		"audio/ogg", "application/ogg", "audio/flac", "audio/x-flac":
		return true
	default:
		return false
	}
}

func sanitizeAudioFilename(raw, fallbackExt string) string {
	base := filepath.Base(strings.ReplaceAll(strings.TrimSpace(raw), `\`, "/"))
	if base == "" || base == "." || base == "/" {
		return "dictation" + fallbackExt
	}
	ext := strings.ToLower(filepath.Ext(base))
	if !allowedAudioExts[ext] {
		return "dictation" + fallbackExt
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	var clean strings.Builder
	for _, r := range stem {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			clean.WriteRune(r)
		}
	}
	if clean.Len() == 0 {
		return "dictation" + ext
	}
	if clean.Len() > 64 {
		return clean.String()[:64] + ext
	}
	return clean.String() + ext
}

func (c *ExplainController) handleVoiceTranscribe(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	apiKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if apiKey == "" {
		writeJSONError(w, r, http.StatusServiceUnavailable, "voice dictation unavailable: OPENAI_API_KEY STT key is not configured", nil)
		return
	}

	var audioBytes []byte
	rawFilename := ""
	declaredMime := ""
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var body struct {
			AudioBase64 string `json:"audioBase64"`
			MimeType    string `json:"mimeType"`
		}
		if !decodeBoundedJSON(w, r, &body, 14<<20) {
			return
		}
		raw, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(body.AudioBase64))
		if decErr != nil || len(raw) == 0 {
			writeJSONError(w, r, http.StatusBadRequest, "invalid base64 audio payload", decErr)
			return
		}
		if len(raw) > 10<<20 {
			writeJSONError(w, r, http.StatusRequestEntityTooLarge, "audio payload exceeds 10MB cap", nil)
			return
		}
		audioBytes = raw
		declaredMime = body.MimeType
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid multipart audio payload (max 10MB)", err)
			return
		}
		file, header, err := r.FormFile("audio")
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "audio form field is required", err)
			return
		}
		defer file.Close()
		raw, err := io.ReadAll(io.LimitReader(file, 10<<20))
		if err != nil || len(raw) == 0 {
			writeJSONError(w, r, http.StatusBadRequest, "empty audio payload", err)
			return
		}
		audioBytes = raw
		if header != nil {
			rawFilename = header.Filename
			declaredMime = header.Header.Get("Content-Type")
			if ext := strings.ToLower(filepath.Ext(filepath.Base(strings.ReplaceAll(rawFilename, `\`, "/")))); ext != "" && !allowedAudioExts[ext] {
				writeJSONError(w, r, http.StatusBadRequest, "unsupported audio file extension", nil)
				return
			}
		}
	}

	if !isAllowedAudioMime(declaredMime) {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported audio MIME type", nil)
		return
	}
	detectedExt, validMagic := detectAudioExtension(audioBytes)
	if !validMagic {
		writeJSONError(w, r, http.StatusBadRequest, "invalid or unsupported audio content", nil)
		return
	}
	filename := sanitizeAudioFilename(rawFilename, detectedExt)

	if qErr := c.consumeVoiceQuota(r.Context(), wsID, int64(len(audioBytes))); qErr != nil {
		writeJSONError(w, r, http.StatusTooManyRequests, qErr.Error(), qErr)
		return
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "whisper-1")
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed encoding audio upload", err)
		return
	}
	_, _ = part.Write(audioBytes)
	_ = mw.Close()

	endpoint := c.voiceEndpoint
	if strings.TrimSpace(endpoint) == "" {
		endpoint = "https://api.openai.com/v1/audio/transcriptions"
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, &buf)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed creating STT request", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "STT provider request failed", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("STT provider returned HTTP %d", resp.StatusCode), nil)
		return
	}
	var sttOut struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sttOut); err != nil {
		writeJSONError(w, r, http.StatusBadGateway, "failed decoding STT response", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"text": sttOut.Text})
}
