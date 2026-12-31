package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/chatops"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/integrations/slack"
	"github.com/scandrix/backend/internal/integrations/teams"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

const (
	maxBotActionBodyBytes int64 = 2 << 20 // 2 MiB max payload for interactive bot callbacks
	botReplayTTL                = 10 * time.Minute
	maxBotMemReplayKeys         = 10_000
)

// BotActionRepo abstracts the database mutations performed by interactive bot callbacks.
type BotActionRepo interface {
	InsertOutboxEvent(ctx context.Context, event *models.OutboxRecord) error
	ResolveFindingByTicketKey(ctx context.Context, wsID uuid.UUID, platform, ticketKey, targetStatus, dismissalReason string) (int, error)
}

// BotActionAuthzStore verifies ChatOps workspace bindings, channel approvals, and linked member RBAC roles.
type BotActionAuthzStore interface {
	ResolveWorkspaceBinding(ctx context.Context, provider chatops.Provider, teamOrGuildID string) (uuid.UUID, error)
	ResolveWorkspaceForSlackTeam(ctx context.Context, teamID string) (uuid.UUID, error)
	IsChannelApproved(ctx context.Context, wsID uuid.UUID, provider chatops.Provider, teamOrGuildID, channelID string) (bool, error)
	GetWorkspaceMemberRole(ctx context.Context, wsID, userID uuid.UUID) (role string, active bool, err error)
	ResolveSlackUserByExternalID(ctx context.Context, workspaceID uuid.UUID, teamID, slackUserID string) (*triage.UserSlackLink, error)
}

type postgresBotAuthzAdapter struct {
	chatStore   *chatops.PostgresStore
	triageStore *triage.PostgresStore
}

func (a *postgresBotAuthzAdapter) ResolveWorkspaceBinding(ctx context.Context, provider chatops.Provider, teamOrGuildID string) (uuid.UUID, error) {
	return a.chatStore.ResolveWorkspaceBinding(ctx, provider, teamOrGuildID)
}

func (a *postgresBotAuthzAdapter) ResolveWorkspaceForSlackTeam(ctx context.Context, teamID string) (uuid.UUID, error) {
	return a.chatStore.ResolveWorkspaceForSlackTeam(ctx, teamID)
}

func (a *postgresBotAuthzAdapter) IsChannelApproved(ctx context.Context, wsID uuid.UUID, provider chatops.Provider, teamOrGuildID, channelID string) (bool, error) {
	return a.chatStore.IsChannelApproved(ctx, wsID, provider, teamOrGuildID, channelID)
}

func (a *postgresBotAuthzAdapter) GetWorkspaceMemberRole(ctx context.Context, wsID, userID uuid.UUID) (string, bool, error) {
	return a.chatStore.GetWorkspaceMemberRole(ctx, wsID, userID)
}

func (a *postgresBotAuthzAdapter) ResolveSlackUserByExternalID(ctx context.Context, workspaceID uuid.UUID, teamID, slackUserID string) (*triage.UserSlackLink, error) {
	return a.triageStore.ResolveSlackUserByExternalID(ctx, workspaceID, teamID, slackUserID)
}

func readBoundedBotPayload(w http.ResponseWriter, r *http.Request) ([]byte, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBotActionBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return nil, http.StatusRequestEntityTooLarge, "Request body too large"
		}
		return nil, http.StatusBadRequest, "Failed reading request body"
	}
	return rawBody, 0, ""
}

// BotActionsController handles inbound interactive button callbacks from Slack Block Kit and MS Teams Adaptive Cards.
type BotActionsController struct {
	repo               *database.Repository
	actionRepo         BotActionRepo
	authz              BotActionAuthzStore
	replayGuard        *ingestion.ReplayGuard
	policyEngine       *rbac.PolicyEngine
	slackSigningSecret string
	teamsWebhookSecret string
	memReplayMu        sync.Mutex
	memReplay          map[string]time.Time
}

// NewBotActionsController instantiates the interactive bot controller.
func NewBotActionsController(
	repo *database.Repository,
	slackSigningSecret string,
	teamsWebhookSecret string,
) *BotActionsController {
	var actionRepo BotActionRepo
	var authz BotActionAuthzStore
	var replayGuard *ingestion.ReplayGuard
	if repo != nil {
		actionRepo = repo
		if repo.Client() != nil {
			authz = &postgresBotAuthzAdapter{
				chatStore:   chatops.NewPostgresStore(repo.Client()),
				triageStore: triage.NewPostgresStore(repo.Client()),
			}
			replayGuard = ingestion.NewReplayGuard(nil, ingestion.NewPgReplayStore(repo.Client()))
		}
	}
	return &BotActionsController{
		repo:               repo,
		actionRepo:         actionRepo,
		authz:              authz,
		replayGuard:        replayGuard,
		policyEngine:       rbac.NewPolicyEngine(),
		slackSigningSecret: slackSigningSecret,
		teamsWebhookSecret: teamsWebhookSecret,
		memReplay:          make(map[string]time.Time),
	}
}

// WithReplayGuard overrides the replay deduplication guard (e.g. Redis + Postgres in production or tests).
func (c *BotActionsController) WithReplayGuard(guard *ingestion.ReplayGuard) *BotActionsController {
	c.replayGuard = guard
	return c
}

func (c *BotActionsController) claimBotInteraction(ctx context.Context, provider models.SCMProvider, interactionID, eventType string, wsID uuid.UUID, rawBody []byte) (bool, error) {
	id := strings.TrimSpace(interactionID)
	if id == "" {
		sum := sha256.Sum256(rawBody)
		id = hex.EncodeToString(sum[:])
	}
	if c.replayGuard != nil {
		return c.replayGuard.Claim(ctx, provider, id, eventType, wsID, rawBody)
	}
	// Bounded in-memory fallback when no durable replay store is attached.
	now := time.Now().UTC()
	key := strings.ToLower(string(provider)) + ":" + id
	c.memReplayMu.Lock()
	defer c.memReplayMu.Unlock()
	if c.memReplay == nil {
		c.memReplay = make(map[string]time.Time)
	}
	if exp, exists := c.memReplay[key]; exists && exp.After(now) {
		return false, nil
	}
	if len(c.memReplay) >= maxBotMemReplayKeys {
		for k, exp := range c.memReplay {
			if !exp.After(now) {
				delete(c.memReplay, k)
			}
		}
	}
	c.memReplay[key] = now.Add(botReplayTTL)
	return true, nil
}

func (c *BotActionsController) releaseBotInteraction(ctx context.Context, provider models.SCMProvider, interactionID string, rawBody []byte) {
	id := strings.TrimSpace(interactionID)
	if id == "" {
		sum := sha256.Sum256(rawBody)
		id = hex.EncodeToString(sum[:])
	}
	if c.replayGuard != nil {
		c.replayGuard.ReleaseRedisFastPath(ctx, provider, id)
		return
	}
	key := strings.ToLower(string(provider)) + ":" + id
	c.memReplayMu.Lock()
	delete(c.memReplay, key)
	c.memReplayMu.Unlock()
}

// WithAuthzStore overrides authorization and mutation stores for unit tests.
func (c *BotActionsController) WithAuthzStore(authz BotActionAuthzStore, actionRepo BotActionRepo) *BotActionsController {
	c.authz = authz
	if actionRepo != nil {
		c.actionRepo = actionRepo
	}
	return c
}

// HandleSlackActions processes interactive button clicks (e.g. [Approve PR], [Request Changes]).
func (c *BotActionsController) HandleSlackActions(w http.ResponseWriter, r *http.Request) {
	rawBody, statusCode, errMsg := readBoundedBotPayload(w, r)
	if statusCode != 0 {
		http.Error(w, errMsg, statusCode)
		return
	}

	// 1. Cryptographic HMAC-SHA256 signature verification (fail-closed)
	if err := slack.VerifySlackSignature(c.slackSigningSecret, r.Header, rawBody); err != nil {
		slog.Warn("Slack bot signature verification failed", "reason", err.Error())
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// 2. Parse interaction payload
	payload, err := slack.ParseInteractionPayload(r, rawBody)
	if err != nil {
		slog.Warn("Invalid Slack bot interaction payload", "error", err)
		http.Error(w, "Invalid interaction payload", http.StatusBadRequest)
		return
	}

	if len(payload.Actions) == 0 {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "no_action"})
		return
	}

	action := payload.Actions[0]
	var actionVal slack.BlockActionValue
	if action.Value != "" {
		_ = json.Unmarshal([]byte(action.Value), &actionVal)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	actor := payload.User.Username
	if actor == "" {
		actor = payload.User.Name
	}
	if actor == "" {
		actor = "slack-user"
	}

	if isExternalActorID(payload.User.ID) {
		http.Error(w, "External guest accounts cannot execute workspace actions", http.StatusForbidden)
		return
	}

	var claimedWS uuid.UUID
	if actionVal.WorkspaceID != "" {
		claimedWS, _ = uuid.Parse(actionVal.WorkspaceID)
	}

	slackInteractionID := strings.TrimSpace(payload.TriggerID)
	if slackInteractionID == "" {
		h := sha256.New()
		h.Write([]byte(payload.Team.ID + ":" + payload.User.ID + ":" + action.ActionID + ":"))
		h.Write(rawBody)
		slackInteractionID = hex.EncodeToString(h.Sum(nil))
	}

	switch action.ActionID {
	case "approve_pr", "request_changes", "resolve_finding":
		wsUUID, ok := c.authorizeSlackAction(w, ctx, payload.Team.ID, payload.User.ID, claimedWS, true)
		if !ok {
			return
		}
		claimed, claimErr := c.claimBotInteraction(ctx, models.SCMProvider("slack"), slackInteractionID, action.ActionID, wsUUID, rawBody)
		if claimErr != nil {
			slog.Error("Slack interaction replay check failed", "workspace_id", wsUUID, "error", claimErr)
			http.Error(w, "Failed processing action", http.StatusInternalServerError)
			return
		}
		if !claimed {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "duplicate_ignored"})
			return
		}
		if action.ActionID == "resolve_finding" {
			findingKey := actionVal.FindingID
			if findingKey != "" && c.actionRepo != nil {
				if _, err := c.actionRepo.ResolveFindingByTicketKey(ctx, wsUUID, "slack", findingKey, "RESOLVED", "Resolved via Slack Bot action"); err != nil {
					c.releaseBotInteraction(ctx, models.SCMProvider("slack"), slackInteractionID, rawBody)
					slog.Error("Failed resolving finding via Slack action", "workspace_id", wsUUID, "finding_key", findingKey, "error", err)
					http.Error(w, "Failed processing action", http.StatusInternalServerError)
					return
				}
			}
			resp := map[string]any{
				"response_type": "ephemeral",
				"text":          fmt.Sprintf("🎯 Finding `%s` was marked RESOLVED by @%s.", findingKey, actor),
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		eventType := "pr.review.approved"
		verdict := "APPROVED"
		if action.ActionID == "request_changes" {
			eventType = "pr.review.changes_requested"
			verdict = "CHANGES_REQUESTED"
		}
		eventPayload, _ := json.Marshal(map[string]any{
			"repo":         actionVal.Repo,
			"pr_number":    actionVal.PRNumber,
			"actor":        actor,
			"source":       "slack",
			"verdict":      verdict,
			"workspace_id": wsUUID.String(),
			"timestamp":    time.Now().UTC().Format(time.RFC3339),
		})
		if c.actionRepo != nil {
			if err := c.actionRepo.InsertOutboxEvent(ctx, &models.OutboxRecord{
				ID:          uuid.New(),
				WorkspaceID: wsUUID,
				EventType:   eventType,
				Payload:     eventPayload,
			}); err != nil {
				c.releaseBotInteraction(ctx, models.SCMProvider("slack"), slackInteractionID, rawBody)
				slog.Error("Failed recording Slack outbox event", "workspace_id", wsUUID, "action", action.ActionID, "pr_number", actionVal.PRNumber, "error", err)
				http.Error(w, "Failed processing action", http.StatusInternalServerError)
				return
			}
		}

		resp := slack.BuildResolutionResponse(actionVal.Repo, actionVal.PRNumber, action.ActionID, actor)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		return
	case "triage_follow_pr", "triage_unfollow_pr", "triage_bump_p0", "triage_ignore_close":
		var triageVal struct {
			WorkspaceID string `json:"workspace_id"`
			TriagePRID  string `json:"triage_pr_id"`
			PRNumber    int    `json:"pr_number"`
		}
		_ = json.Unmarshal([]byte(action.Value), &triageVal)
		tWsID, _ := uuid.Parse(triageVal.WorkspaceID)
		tPRID, _ := uuid.Parse(triageVal.TriagePRID)
		if c.repo == nil || c.repo.Client() == nil || tWsID == uuid.Nil || tPRID == uuid.Nil {
			http.Error(w, "Missing triage context", http.StatusBadRequest)
			return
		}
		requiresWrite := action.ActionID == "triage_bump_p0" || action.ActionID == "triage_ignore_close"
		boundWS, ok := c.authorizeSlackAction(w, ctx, payload.Team.ID, payload.User.ID, tWsID, requiresWrite)
		if !ok {
			return
		}
		claimed, claimErr := c.claimBotInteraction(ctx, models.SCMProvider("slack"), slackInteractionID, action.ActionID, boundWS, rawBody)
		if claimErr != nil {
			slog.Error("Slack triage interaction replay check failed", "workspace_id", boundWS, "error", claimErr)
			http.Error(w, "Failed processing action", http.StatusInternalServerError)
			return
		}
		if !claimed {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "duplicate_ignored"})
			return
		}
		tStore := triage.NewPostgresStore(c.repo.Client())
		link, lErr := tStore.ResolveSlackUserByExternalID(ctx, boundWS, payload.Team.ID, payload.User.ID)
		if lErr != nil || link == nil || link.UserID == uuid.Nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"response_type": "ephemeral",
				"text":          "Your Slack profile is not linked to a ScanDrix workspace user yet. Link your Slack identity under Triage -> Slack Settings in the ScanDrix dashboard.",
			})
			return
		}
		var msgText string
		switch action.ActionID {
		case "triage_follow_pr":
			_, err = tStore.UpsertSlackSubscription(ctx, triage.SlackSubscription{
				WorkspaceID:   boundWS,
				UserID:        link.UserID,
				Kind:          "pr_home_follow",
				TriagePRID:    &tPRID,
				EnabledEvents: []string{"ready_to_merge", "checks_failing", "author_action_needed"},
			})
			msgText = fmt.Sprintf("Following PR #%d on your Slack Home tab.", triageVal.PRNumber)
		case "triage_unfollow_pr":
			subs, _ := tStore.ListSlackSubscriptions(ctx, boundWS, link.UserID)
			for _, sub := range subs {
				if sub.Kind == "pr_home_follow" && sub.TriagePRID != nil && *sub.TriagePRID == tPRID {
					_ = tStore.DeleteSlackSubscription(ctx, boundWS, link.UserID, sub.ID)
				}
			}
			msgText = fmt.Sprintf("Unfollowed PR #%d.", triageVal.PRNumber)
		case "triage_bump_p0":
			p0 := string(triage.PriorityP0)
			err = tStore.SetManualPriority(ctx, boundWS, tPRID, link.UserID, &p0, fmt.Sprintf("Escalated from Slack by %s", actor))
			msgText = fmt.Sprintf("PR #%d escalated to P0.", triageVal.PRNumber)
		case "triage_ignore_close":
			err = tStore.IgnoreCloseCandidate(ctx, boundWS, link.UserID, tPRID)
			msgText = fmt.Sprintf("Suppressed close-candidate suggestion for PR #%d.", triageVal.PRNumber)
		}
		if err != nil {
			c.releaseBotInteraction(ctx, models.SCMProvider("slack"), slackInteractionID, rawBody)
			http.Error(w, "Failed updating triage state", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"response_type": "ephemeral",
			"text":          msgText,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// HandleTeamsActions processes Microsoft Teams Adaptive Card button clicks.
func (c *BotActionsController) HandleTeamsActions(w http.ResponseWriter, r *http.Request) {
	rawBody, statusCode, errMsg := readBoundedBotPayload(w, r)
	if statusCode != 0 {
		http.Error(w, errMsg, statusCode)
		return
	}

	// 1. Validate authorization (fail-closed)
	if err := teams.VerifyTeamsAuth(c.teamsWebhookSecret, r.Header.Get("Authorization"), rawBody); err != nil {
		slog.Warn("Teams bot authorization verification failed", "reason", err.Error())
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// 2. Parse Teams Action Invoke
	invoke, err := teams.ParseTeamsAction(r, rawBody)
	if err != nil {
		slog.Warn("Invalid Teams bot action payload", "error", err)
		http.Error(w, "Invalid action payload", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	actor := invoke.From.Name
	if actor == "" {
		actor = "teams-user"
	}

	actorID := invoke.From.AadObjectID
	if actorID == "" {
		actorID = invoke.From.ID
	}
	if isExternalActorID(actorID) || isExternalActorID(invoke.From.ID) {
		http.Error(w, "External guest accounts cannot execute workspace actions", http.StatusForbidden)
		return
	}

	var claimedWS uuid.UUID
	if invoke.Value.WorkspaceID != "" {
		claimedWS, _ = uuid.Parse(invoke.Value.WorkspaceID)
	}

	actionName := invoke.Value.Action
	teamsSum := sha256.New()
	teamsSum.Write([]byte(extractTeamsTenantID(invoke) + ":" + invoke.Conversation.ID + ":" + actorID + ":" + actionName + ":"))
	teamsSum.Write(rawBody)
	teamsInteractionID := hex.EncodeToString(teamsSum.Sum(nil))

	switch actionName {
	case "approve_pr", "request_changes":
		wsUUID, ok := c.authorizeTeamsAction(w, ctx, extractTeamsTenantID(invoke), invoke.Conversation.ID, claimedWS)
		if !ok {
			return
		}
		claimed, claimErr := c.claimBotInteraction(ctx, models.SCMProvider("teams"), teamsInteractionID, actionName, wsUUID, rawBody)
		if claimErr != nil {
			slog.Error("Teams interaction replay check failed", "workspace_id", wsUUID, "error", claimErr)
			http.Error(w, "Failed processing action", http.StatusInternalServerError)
			return
		}
		if !claimed {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "duplicate_ignored"})
			return
		}
		eventType := "pr.review.approved"
		verdict := "APPROVED"
		if actionName == "request_changes" {
			eventType = "pr.review.changes_requested"
			verdict = "CHANGES_REQUESTED"
		}
		eventPayload, _ := json.Marshal(map[string]any{
			"repo":         invoke.Value.Repo,
			"pr_number":    invoke.Value.PRNumber,
			"actor":        actor,
			"source":       "teams",
			"verdict":      verdict,
			"workspace_id": wsUUID.String(),
			"timestamp":    time.Now().UTC().Format(time.RFC3339),
		})
		if c.actionRepo != nil {
			if err := c.actionRepo.InsertOutboxEvent(ctx, &models.OutboxRecord{
				ID:          uuid.New(),
				WorkspaceID: wsUUID,
				EventType:   eventType,
				Payload:     eventPayload,
			}); err != nil {
				c.releaseBotInteraction(ctx, models.SCMProvider("teams"), teamsInteractionID, rawBody)
				slog.Error("Failed recording Teams outbox event", "workspace_id", wsUUID, "action", actionName, "pr_number", invoke.Value.PRNumber, "error", err)
				http.Error(w, "Failed processing action", http.StatusInternalServerError)
				return
			}
		}

		card := teams.BuildResolutionCard(invoke.Value.Repo, invoke.Value.PRNumber, actionName, actor)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(card)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func isExternalActorID(id string) bool {
	return id != "" && containsUpperExt(id)
}

func containsUpperExt(v string) bool {
	for i := 0; i+5 <= len(v); i++ {
		if (v[i] == '#') && (v[i+1] == 'E' || v[i+1] == 'e') && (v[i+2] == 'X' || v[i+2] == 'x') && (v[i+3] == 'T' || v[i+3] == 't') && v[i+4] == '#' {
			return true
		}
	}
	return false
}

func extractTeamsTenantID(invoke *teams.TeamsActionInvoke) string {
	if invoke == nil || invoke.ChannelData == nil {
		return ""
	}
	if tenantMap, ok := invoke.ChannelData["tenant"].(map[string]any); ok {
		if id, ok := tenantMap["id"].(string); ok {
			return id
		}
	}
	return ""
}

func (c *BotActionsController) authorizeSlackAction(w http.ResponseWriter, ctx context.Context, teamID, slackUserID string, claimedWS uuid.UUID, requiresWrite bool) (uuid.UUID, bool) {
	if c.authz == nil {
		if c.actionRepo != nil || c.repo != nil {
			if claimedWS == uuid.Nil {
				http.Error(w, "Missing workspace_id", http.StatusBadRequest)
				return uuid.Nil, false
			}
		}
		return claimedWS, true
	}

	if teamID == "" {
		http.Error(w, "Workspace binding required", http.StatusForbidden)
		return uuid.Nil, false
	}
	boundWS, err := c.authz.ResolveWorkspaceBinding(ctx, chatops.ProviderSlack, teamID)
	if err != nil || boundWS == uuid.Nil {
		boundWS, err = c.authz.ResolveWorkspaceForSlackTeam(ctx, teamID)
	}
	if err != nil || boundWS == uuid.Nil {
		http.Error(w, "Slack workspace is not linked to a ScanDrix tenant", http.StatusForbidden)
		return uuid.Nil, false
	}
	if claimedWS != uuid.Nil && claimedWS != boundWS {
		http.Error(w, "Workspace binding mismatch", http.StatusForbidden)
		return uuid.Nil, false
	}
	if slackUserID == "" {
		http.Error(w, "Linked ScanDrix user required", http.StatusForbidden)
		return uuid.Nil, false
	}
	link, lErr := c.authz.ResolveSlackUserByExternalID(ctx, boundWS, teamID, slackUserID)
	if lErr != nil || link == nil || link.UserID == uuid.Nil {
		http.Error(w, "Slack user is not linked to this ScanDrix workspace", http.StatusForbidden)
		return uuid.Nil, false
	}
	role, active, rErr := c.authz.GetWorkspaceMemberRole(ctx, boundWS, link.UserID)
	if rErr != nil || !active {
		http.Error(w, "Linked workspace user is inactive or removed", http.StatusForbidden)
		return uuid.Nil, false
	}
	if requiresWrite {
		pe := c.policyEngine
		if pe == nil {
			pe = rbac.NewPolicyEngine()
		}
		if !pe.Can(models.UserRole(role), rbac.ActionUpdate, rbac.ResourceReviews) {
			http.Error(w, "Insufficient workspace permissions for bot action", http.StatusForbidden)
			return uuid.Nil, false
		}
	}
	return boundWS, true
}

func (c *BotActionsController) authorizeTeamsAction(w http.ResponseWriter, ctx context.Context, tenantID, channelID string, claimedWS uuid.UUID) (uuid.UUID, bool) {
	if c.authz == nil {
		if c.actionRepo != nil || c.repo != nil {
			if claimedWS == uuid.Nil {
				http.Error(w, "Missing workspace_id", http.StatusBadRequest)
				return uuid.Nil, false
			}
		}
		return claimedWS, true
	}

	if tenantID == "" {
		http.Error(w, "Teams tenant binding required", http.StatusForbidden)
		return uuid.Nil, false
	}
	boundWS, err := c.authz.ResolveWorkspaceBinding(ctx, chatops.ProviderTeams, tenantID)
	if err != nil || boundWS == uuid.Nil {
		http.Error(w, "Teams tenant is not linked to a ScanDrix workspace", http.StatusForbidden)
		return uuid.Nil, false
	}
	if claimedWS != uuid.Nil && claimedWS != boundWS {
		http.Error(w, "Workspace binding mismatch", http.StatusForbidden)
		return uuid.Nil, false
	}
	if channelID == "" {
		http.Error(w, "Approved Teams channel required for interactive actions", http.StatusForbidden)
		return uuid.Nil, false
	}
	approved, cErr := c.authz.IsChannelApproved(ctx, boundWS, chatops.ProviderTeams, tenantID, channelID)
	if cErr != nil || !approved {
		http.Error(w, "Teams channel is not approved for interactive actions", http.StatusForbidden)
		return uuid.Nil, false
	}
	return boundWS, true
}
