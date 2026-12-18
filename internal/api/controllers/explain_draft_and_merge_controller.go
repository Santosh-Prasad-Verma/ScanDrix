package controllers

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/platform"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (c *ExplainController) handleGetDraftReview(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	dr, err := c.store.GetDraftReview(r.Context(), wsID, repoID, prNum, profile.ID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading draft review", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"draft": dr})
}

func (c *ExplainController) handleUpsertDraftReview(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot create draft reviews", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		SnapshotID string                     `json:"snapshotId"`
		Comments   []explain.DraftCommentItem `json:"comments"`
	}
	if !decodeBoundedJSON(w, r, &body, 512<<10) {
		return
	}
	snapID, err := uuid.Parse(strings.TrimSpace(body.SnapshotID))
	if err != nil || snapID == uuid.Nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid snapshotId is required", err)
		return
	}
	provider, repoNS, liveHeadSHA, _, _, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	snap, _ := c.store.GetSnapshot(r.Context(), wsID, snapID)
	if snap != nil && snap.Provider != "" {
		provider = snap.Provider
	}
	if provider == "azure_devops" {
		writeJSONError(w, r, http.StatusForbidden, "draft reviews are unsupported on read-only Azure DevOps snapshots", nil)
		return
	}

	// Detect stranded draft comments if snapshot head SHA diverged from live HEAD
	headDrifted := snap != nil && liveHeadSHA != "" && snap.HeadSHA != "" && snap.HeadSHA != liveHeadSHA
	extReviewID := ""

	// On GitHub, sync pending review directly under the acting user's OAuth token.
	if provider == "github" && repoNS != "" {
		userTok, _, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, "github")
		if tokErr != nil || userTok == "" {
			writeJSONError(w, r, http.StatusPreconditionRequired, "personal GitHub OAuth sign-in is required to sync pending reviews (org bot tokens are never used for human drafts)", nil)
			return
		}
		if parts := strings.SplitN(repoNS, "/", 2); len(parts) == 2 && c.ghAdv != nil {
			owner, repo, validRepo := validateGitHubOwnerRepo(parts[0], parts[1])
			if validRepo {
				existing, _ := c.store.GetDraftReview(r.Context(), wsID, repoID, prNum, profile.ID)
				if existing != nil && isDigitsOnly(existing.ExternalReviewID) {
					// Replace stale GitHub pending review so updated/added comments stay synced on GitHub.
					delEndpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d/reviews/%s", url.PathEscape(owner), url.PathEscape(repo), prNum, existing.ExternalReviewID)
					// #nosec G704 -- host pinned to api.github.com and path segments validated above
					if delReq, dErr := http.NewRequestWithContext(r.Context(), http.MethodDelete, delEndpoint, nil); dErr == nil {
						delReq.Header.Set("Authorization", "Bearer "+userTok)
						delReq.Header.Set("Accept", "application/vnd.github+json")
						if delResp, doErr := c.httpClient.Do(delReq); doErr == nil { // #nosec G704 -- pinned api.github.com request validated above
							_ = delResp.Body.Close()
						}
					}
				}
				// Create native GitHub PENDING review (omitting `event` keeps it PENDING)
				endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), prNum)
				payload := map[string]any{}
				if snap != nil && snap.HeadSHA != "" {
					payload["commit_id"] = snap.HeadSHA
				}
				var ghComments []map[string]any
				for _, cm := range body.Comments {
					if cm.FilePath != "" && cm.Line > 0 {
						ghComments = append(ghComments, map[string]any{
							"path": cm.FilePath,
							"line": cm.Line,
							"side": nonEmptyExplainStr(cm.Side, "RIGHT"),
							"body": cm.Body,
						})
					}
				}
				if len(ghComments) > 0 {
					payload["comments"] = ghComments
				}
				rawBody, _ := json.Marshal(payload)
				// #nosec G704 -- host pinned to api.github.com and owner/repo segments validated above
				req, reqErr := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(rawBody))
				if reqErr == nil {
					req.Header.Set("Authorization", "Bearer "+userTok)
					req.Header.Set("Accept", "application/vnd.github+json")
					req.Header.Set("Content-Type", "application/json")
					if resp, doErr := c.httpClient.Do(req); doErr == nil { // #nosec G704 -- pinned api.github.com request validated above
						defer resp.Body.Close()
						if resp.StatusCode >= 200 && resp.StatusCode < 300 {
							var created struct {
								ID int64 `json:"id"`
							}
							if json.NewDecoder(resp.Body).Decode(&created) == nil && created.ID > 0 {
								extReviewID = strconv.FormatInt(created.ID, 10)
							}
						}
					}
				}
			}
		}
	}

	saved, err := c.store.UpsertDraftReview(r.Context(), explain.ExplainDraftReview{
		WorkspaceID:      wsID,
		RepositoryID:     repoID,
		PullNumber:       prNum,
		SnapshotID:       snapID,
		UserID:           profile.ID,
		Provider:         provider,
		ExternalReviewID: extReviewID,
		Comments:         body.Comments,
		ExpiresAt:        time.Now().UTC().Add(explain.DraftReviewTTL),
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving draft review", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"draft":       saved,
		"headDrifted": headDrifted,
		"liveHeadSha": liveHeadSHA,
	})
}

func (c *ExplainController) handleSubmitDraftReview(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot submit pull request reviews", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		Event           string `json:"event"` // APPROVE | REQUEST_CHANGES | COMMENT
		Body            string `json:"body"`
		ExpectedHeadSHA string `json:"expectedHeadSha"`
	}
	if !decodeBoundedJSON(w, r, &body, 128<<10) {
		return
	}
	event := strings.ToUpper(strings.TrimSpace(body.Event))
	if event != "APPROVE" && event != "REQUEST_CHANGES" && event != "COMMENT" {
		event = "COMMENT"
	}

	provider, repoNS, liveHeadSHA, _, _, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	if body.ExpectedHeadSHA != "" && liveHeadSHA != "" && body.ExpectedHeadSHA != liveHeadSHA {
		writePlatformJSON(w, http.StatusConflict, map[string]any{
			"status":      "stale_snapshot",
			"error":       "New commits landed on this PR since the displayed snapshot; switch to the latest snapshot before submitting.",
			"liveHeadSha": liveHeadSHA,
		})
		return
	}

	userTok, userLogin, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, provider)
	if tokErr != nil || userTok == "" {
		writeJSONError(w, r, http.StatusPreconditionRequired, fmt.Sprintf("personal %s OAuth token required to submit a review", provider), nil)
		return
	}

	draft, _ := c.store.GetDraftReview(r.Context(), wsID, repoID, prNum, profile.ID)
	if provider == "github" && repoNS != "" {
		parts := strings.SplitN(repoNS, "/", 2)
		if len(parts) != 2 {
			writeJSONError(w, r, http.StatusBadRequest, "invalid repository namespace", nil)
			return
		}
		owner, repo, validRepo := validateGitHubOwnerRepo(parts[0], parts[1])
		if !validRepo {
			writeJSONError(w, r, http.StatusBadRequest, "invalid repository namespace", nil)
			return
		}
		endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d/reviews", url.PathEscape(owner), url.PathEscape(repo), prNum)
		if draft != nil && isDigitsOnly(draft.ExternalReviewID) {
			endpoint = fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d/reviews/%s/events", url.PathEscape(owner), url.PathEscape(repo), prNum, draft.ExternalReviewID)
		}
		payload := map[string]any{
			"event": event,
			"body":  body.Body,
		}
		raw, _ := json.Marshal(payload)
		// #nosec G704 -- host pinned to api.github.com and path segments validated above
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed building GitHub review request", err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+userTok)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.httpClient.Do(req) // #nosec G704 -- pinned api.github.com request validated above
		if err != nil {
			writeJSONError(w, r, http.StatusBadGateway, "GitHub review submission failed", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			msgBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
			writeJSONError(w, r, http.StatusUnprocessableEntity, fmt.Sprintf("GitHub rejected review (%d): %s", resp.StatusCode, string(msgBytes)), nil)
			return
		}
	} else if repoNS != "" {
		// Submit staged draft comments & verdict to GitLab/Bitbucket/Forgejo strictly under the acting user's personal OAuth token.
		adapter, adErr := platform.NewAdapter(platform.AdapterConfig{
			Provider: models.SCMProvider(provider),
			Token:    userTok,
		})
		if adErr != nil || adapter == nil {
			writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("live %s review adapter unavailable; draft preserved", provider), adErr)
			return
		}
		if draft != nil && len(draft.Comments) > 0 {
			specs := make([]platform.InlineCommentSpec, 0, len(draft.Comments))
			for _, cm := range draft.Comments {
				specs = append(specs, platform.InlineCommentSpec{
					FilePath:  cm.FilePath,
					Line:      cm.Line,
					StartLine: cm.StartLine,
					Body:      cm.Body,
				})
			}
			if postErr := adapter.PostInlineComments(r.Context(), repoNS, prNum, specs); postErr != nil {
				writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("failed posting %s inline review comments; draft preserved", provider), postErr)
				return
			}
		}
		conclusion := platform.ConclusionNeutral
		if event == "APPROVE" {
			conclusion = platform.ConclusionSuccess
		} else if event == "REQUEST_CHANGES" {
			conclusion = platform.ConclusionFailure
		}
		summaryText := strings.TrimSpace(body.Body)
		if summaryText == "" {
			summaryText = fmt.Sprintf("Submitted %s review via ScanDrix Explain.", event)
		}
		if sumErr := adapter.PostReviewSummary(r.Context(), repoNS, prNum, summaryText, conclusion); sumErr != nil {
			writeJSONError(w, r, http.StatusBadGateway, fmt.Sprintf("failed posting %s review summary; draft preserved", provider), sumErr)
			return
		}
	} else {
		writeJSONError(w, r, http.StatusPreconditionFailed, "repository namespace unresolved; cannot submit review to SCM", nil)
		return
	}

	_ = c.store.DeleteDraftReview(r.Context(), wsID, repoID, prNum, profile.ID)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"submitted": true,
		"actor":     userLogin,
		"event":     event,
	})
}

func (c *ExplainController) handleValidateCommentImage(w http.ResponseWriter, r *http.Request) {
	_, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	var body struct {
		Filename      string `json:"filename"`
		ContentBase64 string `json:"contentBase64"`
	}
	if !decodeBoundedJSON(w, r, &body, 8<<20) {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.ContentBase64))
	if err != nil || len(raw) == 0 {
		writeJSONError(w, r, http.StatusBadRequest, "invalid image payload", err)
		return
	}
	const maxImgBytes = 5 * 1024 * 1024
	if len(raw) > maxImgBytes {
		writeJSONError(w, r, http.StatusRequestEntityTooLarge, "image attachment exceeds 5 MB cap", nil)
		return
	}
	var mimeType string
	switch {
	case len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		mimeType = "image/png"
	case len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff:
		mimeType = "image/jpeg"
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		mimeType = "image/gif"
	case len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")):
		mimeType = "image/webp"
	default:
		writeJSONError(w, r, http.StatusUnsupportedMediaType, "unsupported image magic bytes (allowed: PNG, JPEG, GIF, WebP)", nil)
		return
	}
	sum := sha256.Sum256(raw)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"valid":     true,
		"mimeType":  mimeType,
		"sizeBytes": len(raw),
		"sha256":    hex.EncodeToString(sum[:]),
	})
}

func (c *ExplainController) handleResolveProviderThread(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot resolve PR threads", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		ThreadNodeID string `json:"threadNodeId"`
		ThreadID     string `json:"threadId"`
		Resolve      *bool  `json:"resolve"`
	}
	if !decodeBoundedJSON(w, r, &body, 32<<10) {
		return
	}
	nodeID := strings.TrimSpace(body.ThreadNodeID)
	if nodeID == "" {
		nodeID = strings.TrimSpace(body.ThreadID)
	}
	if nodeID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "threadNodeId is required", nil)
		return
	}
	resolve := true
	if body.Resolve != nil {
		resolve = *body.Resolve
	}
	provider, _, _, _, _, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	userTok, _, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, provider)
	if tokErr != nil || userTok == "" {
		writeJSONError(w, r, http.StatusPreconditionRequired, "personal SCM OAuth token required to resolve/reopen review threads", nil)
		return
	}
	if provider == "github" && c.ghGraphQL != nil {
		mut := `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}`
		if !resolve {
			mut = `mutation($id:ID!){unresolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}`
		}
		if err := c.ghGraphQL.ExecuteQuery(r.Context(), userTok, mut, map[string]any{"id": nodeID}, nil); err != nil {
			writeJSONError(w, r, http.StatusBadGateway, "GitHub thread resolution failed", err)
			return
		}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"resolved": resolve, "threadNodeId": nodeID, "threadId": nodeID})
}

func (c *ExplainController) handleGetMergeStatus(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	provider, repoNS, liveHeadSHA, _, _, isDraft, mergeable, mergeState := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	caps := explain.CapabilitiesForProvider(provider)
	userTok, _, _ := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, provider)

	// Query GitHub Merge Queue entry status via GraphQL if user OAuth token is available
	mergeQueueState := "not_queued"
	if provider == "github" && userTok != "" && repoNS != "" && c.ghGraphQL != nil {
		if parts := strings.SplitN(repoNS, "/", 2); len(parts) == 2 {
			var mqRes struct {
				Repository struct {
					PullRequest struct {
						MergeQueueEntry *struct {
							State    string `json:"state"`
							Position int    `json:"position"`
						} `json:"mergeQueueEntry"`
					} `json:"pullRequest"`
				} `json:"repository"`
			}
			q := `query($owner:String!,$name:String!,$num:Int!){repository(owner:$owner,name:$name){pullRequest(number:$num){mergeQueueEntry{state position}}}}`
			if c.ghGraphQL.ExecuteQuery(r.Context(), userTok, q, map[string]any{"owner": parts[0], "name": parts[1], "num": prNum}, &mqRes) == nil {
				if mqRes.Repository.PullRequest.MergeQueueEntry != nil {
					mergeQueueState = strings.ToLower(mqRes.Repository.PullRequest.MergeQueueEntry.State)
				}
			}
		}
	}

	var unavailableReasons []string
	if !caps.SupportsDirectMerge {
		unavailableReasons = append(unavailableReasons, fmt.Sprintf("Direct merge from Explain is unsupported on %s.", provider))
	}
	if userTok == "" {
		unavailableReasons = append(unavailableReasons, "Personal OAuth authentication is required to execute merge.")
	}
	if isDraft {
		unavailableReasons = append(unavailableReasons, "Pull request is still marked as Draft.")
	}
	if mergeable != nil && !*mergeable {
		unavailableReasons = append(unavailableReasons, "Pull request has merge conflicts.")
	}
	if mergeState == "blocked" || mergeState == "unstable" {
		unavailableReasons = append(unavailableReasons, "Required status checks or reviews are blocking merge ("+mergeState+").")
	}

	writePlatformJSON(w, http.StatusOK, map[string]any{
		"provider":           provider,
		"liveHeadSha":        liveHeadSHA,
		"isDraft":            isDraft,
		"mergeable":          mergeable,
		"mergeableState":     mergeState,
		"mergeQueueState":    mergeQueueState,
		"available":          len(unavailableReasons) == 0,
		"unavailableReasons": unavailableReasons,
		"allowedMethods":     []string{"merge", "squash", "rebase"},
	})
}

func (c *ExplainController) handleMergePR(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot merge pull requests", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	var body struct {
		ExpectedHeadSHA string `json:"expectedHeadSha"`
		MergeMethod     string `json:"mergeMethod"` // merge | squash | rebase | enqueue
		CommitTitle     string `json:"commitTitle"`
		CommitMessage   string `json:"commitMessage"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	provider, repoNS, liveHeadSHA, _, _, isDraft, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	if !explain.CapabilitiesForProvider(provider).SupportsDirectMerge {
		writePlatformJSON(w, http.StatusPreconditionFailed, map[string]any{
			"outcome": "unavailable",
			"reason":  "Direct merge is only supported for GitHub pull requests.",
		})
		return
	}
	if isDraft {
		writePlatformJSON(w, http.StatusPreconditionFailed, map[string]any{
			"outcome": "unavailable",
			"reason":  "Pull request is still in draft state; mark ready first.",
		})
		return
	}
	if strings.TrimSpace(body.ExpectedHeadSHA) == "" || (liveHeadSHA != "" && body.ExpectedHeadSHA != liveHeadSHA) {
		writePlatformJSON(w, http.StatusConflict, map[string]any{
			"outcome":     "rejected",
			"reason":      "Stale-snapshot protection: expected_head_sha does not match live PR HEAD SHA.",
			"liveHeadSha": liveHeadSHA,
		})
		return
	}
	userTok, _, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, "github")
	if tokErr != nil || userTok == "" {
		writePlatformJSON(w, http.StatusPreconditionRequired, map[string]any{
			"outcome": "unavailable",
			"reason":  "Personal GitHub OAuth token is required to merge.",
		})
		return
	}
	parts := strings.SplitN(repoNS, "/", 2)
	if len(parts) != 2 || c.ghAdv == nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid repository namespace", nil)
		return
	}

	method := strings.ToLower(strings.TrimSpace(body.MergeMethod))
	if method == "enqueue" && c.ghGraphQL != nil {
		var prIDRes struct {
			Repository struct {
				PullRequest struct {
					ID string `json:"id"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		q := `query($owner:String!,$name:String!,$num:Int!){repository(owner:$owner,name:$name){pullRequest(number:$num){id}}}`
		if err := c.ghGraphQL.ExecuteQuery(r.Context(), userTok, q, map[string]any{"owner": parts[0], "name": parts[1], "num": prNum}, &prIDRes); err != nil {
			writePlatformJSON(w, http.StatusUnprocessableEntity, map[string]any{"outcome": "rejected", "reason": err.Error()})
			return
		}
		mut := `mutation($prId:ID!){enqueuePullRequest(input:{pullRequestId:$prId}){mergeQueueEntry{state position}}}`
		if err := c.ghGraphQL.ExecuteQuery(r.Context(), userTok, mut, map[string]any{"prId": prIDRes.Repository.PullRequest.ID}, nil); err != nil {
			writePlatformJSON(w, http.StatusUnprocessableEntity, map[string]any{"outcome": "rejected", "reason": err.Error()})
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"outcome": "queued", "mergeQueueState": "queued"})
		return
	}

	if method != "squash" && method != "rebase" {
		method = "merge"
	}
	res, err := c.ghAdv.MergePullRequest(r.Context(), userTok, parts[0], parts[1], prNum, platformgithub.MergePullRequestInput{
		SHA:           body.ExpectedHeadSHA,
		MergeMethod:   method,
		CommitTitle:   body.CommitTitle,
		CommitMessage: body.CommitMessage,
	})
	if err != nil {
		writePlatformJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"outcome": "rejected",
			"reason":  err.Error(),
		})
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"outcome": "merged",
		"result":  res,
	})
}

func (c *ExplainController) handleMarkReady(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if profile.Role == models.RoleViewer {
		writeJSONError(w, r, http.StatusForbidden, "viewers cannot mark pull requests ready", nil)
		return
	}
	repoID, prNum, ok := parseExplainRouteParams(w, r)
	if !ok {
		return
	}
	provider, repoNS, _, _, _, _, _, _ := c.resolveLivePRMetadata(r.Context(), wsID, repoID, prNum)
	userTok, _, tokErr := c.resolveUserOAuthToken(r.Context(), wsID, profile.ID, provider)
	if tokErr != nil || userTok == "" {
		writeJSONError(w, r, http.StatusPreconditionRequired, "personal SCM OAuth token required to mark PR ready for review", nil)
		return
	}
	if provider == "github" && repoNS != "" && c.ghGraphQL != nil {
		parts := strings.SplitN(repoNS, "/", 2)
		if len(parts) == 2 {
			var prIDRes struct {
				Repository struct {
					PullRequest struct {
						ID string `json:"id"`
					} `json:"pullRequest"`
				} `json:"repository"`
			}
			q := `query($owner:String!,$name:String!,$num:Int!){repository(owner:$owner,name:$name){pullRequest(number:$num){id}}}`
			if err := c.ghGraphQL.ExecuteQuery(r.Context(), userTok, q, map[string]any{"owner": parts[0], "name": parts[1], "num": prNum}, &prIDRes); err != nil {
				writeJSONError(w, r, http.StatusBadGateway, "failed looking up GitHub pull request", err)
				return
			}
			mut := `mutation($prId:ID!){markPullRequestReadyForReview(input:{pullRequestId:$prId}){pullRequest{isDraft}}}`
			if err := c.ghGraphQL.ExecuteQuery(r.Context(), userTok, mut, map[string]any{"prId": prIDRes.Repository.PullRequest.ID}, nil); err != nil {
				writeJSONError(w, r, http.StatusUnprocessableEntity, "failed marking pull request ready for review", err)
				return
			}
		}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"ready": true})
}

func nonEmptyExplainStr(v, fb string) string {
	if strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fb
}

func validateGitHubOwnerRepo(owner, repo string) (string, string, bool) {
	o, r := strings.TrimSpace(owner), strings.TrimSpace(repo)
	if !isSafeGitHubSegment(o) || !isSafeGitHubSegment(r) {
		return "", "", false
	}
	return o, r, true
}

func isSafeGitHubSegment(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 100 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func isDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
