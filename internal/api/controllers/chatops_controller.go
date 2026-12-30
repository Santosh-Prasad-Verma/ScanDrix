package controllers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/chatops"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/integrations/discord"
	"github.com/scandrix/backend/internal/integrations/slack"
	"github.com/scandrix/backend/internal/integrations/teams"
	"github.com/scandrix/backend/internal/llm"
)

// ChatOpsController implements full Slack / MS Teams / Discord CodeRabbit-style bot ingress
// (`<3s` Slack ACK + async thread replies + `views.publish` App Home, Teams Bot Activity + ConversationReference,
// Discord Ed25519 PING/Interactions) as well as authenticated `/chatops` skills & channel policy management.
type ChatOpsController struct {
	repo               *database.Repository
	store              *chatops.PostgresStore
	dispatcher         *chatops.Dispatcher
	slackSigningSecret string
	teamsWebhookSecret string
	discordPublicKey   string
	discordAppID       string
}

// NewChatOpsController builds the ChatOps ingress + skills controller.
func NewChatOpsController(
	repo *database.Repository,
	llmGw *llm.Gateway,
	appBaseURL, slackSecret, teamsSecret, discordPubKey, discordAppID string,
) *ChatOpsController {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	return &ChatOpsController{
		repo:               repo,
		store:              chatops.NewPostgresStore(dbc),
		dispatcher:         chatops.NewDispatcher(repo, llmGw, appBaseURL),
		slackSigningSecret: slackSecret,
		teamsWebhookSecret: teamsSecret,
		discordPublicKey:   discordPubKey,
		discordAppID:       discordAppID,
	}
}

// ProtectedRoutes mounts workspace-authenticated endpoints under /chatops.
func (c *ChatOpsController) ProtectedRoutes(pe *rbac.PolicyEngine) chi.Router {
	r := chi.NewRouter()
	wrap := func(action rbac.Action, res rbac.Resource, fn http.HandlerFunc) http.Handler {
		if pe == nil {
			return fn
		}
		return rbac.RequirePolicy(pe, action, res)(fn)
	}

	r.Method(http.MethodGet, "/status", wrap(rbac.ActionRead, rbac.ResourceWorkspace, c.handleGetStatus))
	r.Method(http.MethodGet, "/skills", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleListSkills))
	r.Method(http.MethodPost, "/skills", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleUpsertSkill))
	r.Method(http.MethodGet, "/skills/{slug}/download", wrap(rbac.ActionRead, rbac.ResourceReviews, c.handleDownloadSkill))
	r.Method(http.MethodDelete, "/skills/{slug}", wrap(rbac.ActionUpdate, rbac.ResourceReviews, c.handleDeleteSkill))
	r.Method(http.MethodGet, "/bindings", wrap(rbac.ActionRead, rbac.ResourceWorkspace, c.handleListBindings))
	r.Method(http.MethodPut, "/bindings", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertBinding))
	r.Method(http.MethodDelete, "/bindings/{bindingId}", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleDeleteBinding))
	r.Method(http.MethodGet, "/channels", wrap(rbac.ActionRead, rbac.ResourceWorkspace, c.handleListChannels))
	r.Method(http.MethodPut, "/channels/approval", wrap(rbac.ActionManage, rbac.ResourceWorkspace, c.handleUpsertChannelApproval))
	r.Method(http.MethodGet, "/audit", wrap(rbac.ActionRead, rbac.ResourceAuditLogs, c.handleListAudit))
	return r
}

func readChatBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return nil, false
	}
	return b, true
}

// HandleSlackEvents receives Slack Events API requests (`url_verification`, `app_mention`, `message`, `app_home_opened`)
// with HMAC-SHA256 verification and immediate <3s HTTP 200 ACK.
func (c *ChatOpsController) HandleSlackEvents(w http.ResponseWriter, r *http.Request) {
	body, ok := readChatBody(w, r)
	if !ok {
		return
	}
	if err := slack.VerifySlackSignature(c.slackSigningSecret, r.Header, body); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload struct {
		Type           string `json:"type"`
		Challenge      string `json:"challenge"`
		TeamID         string `json:"team_id"`
		IsExtShared    bool   `json:"is_ext_shared_channel"`
		Authorizations []struct {
			IsEnterpriseInstall bool `json:"is_enterprise_install"`
		} `json:"authorizations"`
		Event struct {
			Type        string `json:"type"`
			User        string `json:"user"`
			Text        string `json:"text"`
			Channel     string `json:"channel"`
			ChannelType string `json:"channel_type"`
			TS          string `json:"ts"`
			ThreadTS    string `json:"thread_ts"`
			BotID       string `json:"bot_id"`
		} `json:"event"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if payload.Type == "url_verification" {
		writePlatformJSON(w, http.StatusOK, map[string]string{"challenge": payload.Challenge})
		return
	}

	// Ignore bot self-loops cleanly with 200 OK.
	if payload.Event.BotID != "" {
		w.WriteHeader(http.StatusOK)
		return
	}

	// <3s ACK immediately, execute async goroutine with bounded timeout.
	w.WriteHeader(http.StatusOK)

	if payload.Event.Type == "app_home_opened" && payload.Event.User != "" {
		go c.dispatcher.TriggerAppHomePublish(context.Background(), payload.TeamID, payload.Event.User)
		return
	}
	if payload.Event.Type == "app_mention" || payload.Event.Type == "message" {
		threadTS := payload.Event.ThreadTS
		if threadTS == "" {
			threadTS = payload.Event.TS
		}
		isPublic := payload.IsExtShared || payload.Event.ChannelType == "channel"
		cmd, args := chatops.ParseCommandText(payload.Event.Text)
		env := chatops.ChatEnvelope{
			Provider:        chatops.ProviderSlack,
			TeamOrGuildID:   payload.TeamID,
			ChannelID:       payload.Event.Channel,
			ThreadID:        threadTS,
			ExternalUserID:  payload.Event.User,
			IsExternalGuest: payload.IsExtShared,
			IsPublicChannel: isPublic,
			Command:         cmd,
			Args:            args,
			RawText:         payload.Event.Text,
			ScopeKind:       "interactive",
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			reply := c.dispatcher.Execute(ctx, env)
			if reply.WorkspaceID != uuid.Nil {
				_ = c.dispatcher.PostSlackThreadReply(ctx, reply.WorkspaceID, env.ChannelID, env.ThreadID, reply)
			}
		}()
	}
}

// HandleSlackCommands handles `/scandrix` and `/coderabbit` Slack slash commands cleanly.
func (c *ChatOpsController) HandleSlackCommands(w http.ResponseWriter, r *http.Request) {
	body, ok := readChatBody(w, r)
	if !ok {
		return
	}
	if err := slack.VerifySlackSignature(c.slackSigningSecret, r.Header, body); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	vals, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	cmd, args := chatops.ParseCommandText(vals.Get("text"))
	chID := vals.Get("channel_id")
	isPublic := strings.HasPrefix(chID, "C") || (vals.Get("channel_name") != "directmessage" && !strings.HasPrefix(chID, "D"))
	isExtGuest := vals.Get("is_enterprise_install") == "true"
	env := chatops.ChatEnvelope{
		Provider:        chatops.ProviderSlack,
		TeamOrGuildID:   vals.Get("team_id"),
		ChannelID:       chID,
		ExternalUserID:  vals.Get("user_id"),
		ActorDisplay:    vals.Get("user_name"),
		IsExternalGuest: isExtGuest,
		IsPublicChannel: isPublic,
		Command:         cmd,
		Args:            args,
		RawText:         vals.Get("text"),
		ScopeKind:       "interactive",
		ResponseURL:     vals.Get("response_url"),
	}
	if env.ResponseURL != "" && (cmd == "ask" || cmd == "plan") {
		writePlatformJSON(w, http.StatusOK, map[string]any{
			"response_type": "ephemeral",
			"text":          "Processing `" + cmd + "` in background...",
		})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			reply := c.dispatcher.Execute(ctx, env)
			_ = c.dispatcher.PostSlackResponseURL(ctx, env.ResponseURL, reply)
		}()
		return
	}
	reply := c.dispatcher.Execute(r.Context(), env)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"response_type": "ephemeral",
		"text":          reply.Text,
		"blocks":        reply.Blocks,
	})
}

// HandleTeamsMessages receives MS Teams Bot Framework Activity messages and saves ConversationReference.
func (c *ChatOpsController) HandleTeamsMessages(w http.ResponseWriter, r *http.Request) {
	body, ok := readChatBody(w, r)
	if !ok {
		return
	}
	if err := teams.VerifyTeamsAuth(c.teamsWebhookSecret, r.Header.Get("Authorization"), body); err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var activity struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		ServiceURL  string `json:"serviceUrl"`
		Text        string `json:"text"`
		ChannelData struct {
			Tenant struct {
				ID string `json:"id"`
			} `json:"tenant"`
		} `json:"channelData"`
		Conversation struct {
			ID               string `json:"id"`
			ConversationType string `json:"conversationType"`
		} `json:"conversation"`
		From struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			AadObjectID string `json:"aadObjectId"`
		} `json:"from"`
	}
	if err := json.Unmarshal(body, &activity); err != nil {
		http.Error(w, "invalid Teams activity JSON", http.StatusBadRequest)
		return
	}
	extUserID := activity.From.AadObjectID
	if extUserID == "" {
		extUserID = activity.From.ID
	}
	isExtGuest := strings.Contains(strings.ToUpper(activity.From.ID), "#EXT#") || strings.Contains(strings.ToUpper(extUserID), "#EXT#")
	cmd, args := chatops.ParseCommandText(activity.Text)
	reply := c.dispatcher.Execute(r.Context(), chatops.ChatEnvelope{
		Provider:        chatops.ProviderTeams,
		TeamOrGuildID:   activity.ChannelData.Tenant.ID,
		ChannelID:       activity.Conversation.ID,
		ThreadID:        activity.ID,
		ServiceURL:      activity.ServiceURL,
		ExternalUserID:  extUserID,
		ActorDisplay:    activity.From.Name,
		IsExternalGuest: isExtGuest,
		IsPublicChannel: activity.Conversation.ConversationType == "channel",
		Command:         cmd,
		Args:            args,
		RawText:         activity.Text,
		ScopeKind:       "interactive",
		ConversationRef: body,
	})
	writePlatformJSON(w, http.StatusOK, reply.Card)
}

// HandleDiscordInteractions enforces Ed25519 signature verification and serves PING/Slash interactions.
func (c *ChatOpsController) HandleDiscordInteractions(w http.ResponseWriter, r *http.Request) {
	body, ok := readChatBody(w, r)
	if !ok {
		return
	}
	if err := discord.VerifyDiscordSignature(c.discordPublicKey, r.Header, body); err != nil {
		http.Error(w, "invalid request signature", http.StatusUnauthorized)
		return
	}
	var interaction struct {
		Type      int    `json:"type"`
		Token     string `json:"token"`
		GuildID   string `json:"guild_id"`
		ChannelID string `json:"channel_id"`
		Member    *struct {
			User struct {
				ID       string `json:"id"`
				Username string `json:"username"`
			} `json:"user"`
		} `json:"member"`
		User *struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
		Data *struct {
			Name    string `json:"name"`
			Options []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"options"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &interaction); err != nil {
		http.Error(w, "invalid interaction JSON", http.StatusBadRequest)
		return
	}
	if interaction.Type == 1 {
		writePlatformJSON(w, http.StatusOK, map[string]int{"type": 1})
		return
	}
	var userID, userName string
	if interaction.Member != nil {
		userID = interaction.Member.User.ID
		userName = interaction.Member.User.Username
	} else if interaction.User != nil {
		userID = interaction.User.ID
		userName = interaction.User.Username
	}
	rawCmd := ""
	if interaction.Data != nil {
		rawCmd = interaction.Data.Name
		for _, opt := range interaction.Data.Options {
			rawCmd += " " + opt.Value
		}
	}
	cmd, args := chatops.ParseCommandText(rawCmd)
	env := chatops.ChatEnvelope{
		Provider:        chatops.ProviderDiscord,
		TeamOrGuildID:   interaction.GuildID,
		ChannelID:       interaction.ChannelID,
		ExternalUserID:  userID,
		ActorDisplay:    userName,
		IsPublicChannel: interaction.GuildID != "",
		Command:         cmd,
		Args:            args,
		RawText:         rawCmd,
		ScopeKind:       "interactive",
		ApplicationID:   c.discordAppID,
		InteractionTok:  interaction.Token,
	}
	if (cmd == "ask" || cmd == "plan") && c.discordAppID != "" && interaction.Token != "" {
		writePlatformJSON(w, http.StatusOK, map[string]int{"type": 5})
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			reply := c.dispatcher.Execute(ctx, env)
			_ = c.dispatcher.SendDiscordInteractionFollowup(ctx, env.ApplicationID, env.InteractionTok, reply)
		}()
		return
	}
	reply := c.dispatcher.Execute(r.Context(), env)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"type": 4,
		"data": map[string]any{
			"content": reply.Text,
			"embeds":  reply.Embeds,
		},
	})
}

func (c *ChatOpsController) handleListSkills(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	skills, err := c.store.ListSkills(r.Context(), wsID, r.URL.Query().Get("public") == "true")
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing chatops skills", err)
		return
	}
	if skills == nil {
		skills = []chatops.SkillArtifact{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

func (c *ChatOpsController) handleUpsertSkill(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	var sk chatops.SkillArtifact
	if !decodeBoundedJSON(w, r, &sk, 256<<10) {
		return
	}
	sk.WorkspaceID = wsID
	sk.AuthorUserID = profile.ID
	saved, err := c.store.UpsertSkill(r.Context(), sk)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid chatops skill payload", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *ChatOpsController) handleDownloadSkill(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	sk, err := c.store.GetSkillBySlug(r.Context(), wsID, slug)
	if err != nil {
		writeJSONError(w, r, http.StatusNotFound, "skill not found", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, sk)
}

func (c *ChatOpsController) handleDeleteSkill(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	slug := chi.URLParam(r, "slug")
	if err := c.store.DeleteSkill(r.Context(), wsID, slug); err != nil {
		writeJSONError(w, r, http.StatusNotFound, "skill not found", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"deleted": true, "slug": slug})
}

func (c *ChatOpsController) handleListBindings(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	bindings, err := c.store.ListWorkspaceBindings(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing workspace bindings", err)
		return
	}
	if bindings == nil {
		bindings = []chatops.WorkspaceBinding{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"bindings": bindings})
}

func (c *ChatOpsController) handleUpsertBinding(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	var b chatops.WorkspaceBinding
	if !decodeBoundedJSON(w, r, &b, 32<<10) {
		return
	}
	b.WorkspaceID = wsID
	b.LinkedByUserID = profile.ID
	saved, err := c.store.UpsertWorkspaceBinding(r.Context(), b)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid chatops binding payload", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *ChatOpsController) handleDeleteBinding(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "bindingId"))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid bindingId", err)
		return
	}
	if err := c.store.DeleteWorkspaceBinding(r.Context(), wsID, id); err != nil {
		writeJSONError(w, r, http.StatusNotFound, "binding not found", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (c *ChatOpsController) handleListChannels(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	channels, err := c.store.ListChannelApprovals(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing channel approvals", err)
		return
	}
	if channels == nil {
		channels = []chatops.ChannelApproval{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"channels": channels})
}

func (c *ChatOpsController) handleUpsertChannelApproval(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	var approval chatops.ChannelApproval
	if !decodeBoundedJSON(w, r, &approval, 32<<10) {
		return
	}
	approval.WorkspaceID = wsID
	approval.ApprovedByUserID = profile.ID
	saved, err := c.store.UpsertChannelApproval(r.Context(), approval)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid channel approval payload", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, saved)
}

func (c *ChatOpsController) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := requireWorkspaceAndActor(w, r); !ok {
		return
	}
	teamsAppID := strings.TrimSpace(os.Getenv("MICROSOFT_APP_ID"))
	if teamsAppID == "" {
		teamsAppID = strings.TrimSpace(os.Getenv("TEAMS_APP_ID"))
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"slack_configured":   strings.TrimSpace(c.slackSigningSecret) != "" && strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN")) != "",
		"slack_signing_only": strings.TrimSpace(c.slackSigningSecret) != "",
		"teams_configured":   strings.TrimSpace(c.teamsWebhookSecret) != "" || teamsAppID != "",
		"discord_configured": strings.TrimSpace(c.discordPublicKey) != "" && strings.TrimSpace(c.discordAppID) != "",
	})
}

func (c *ChatOpsController) handleListAudit(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.store == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "chatops store unavailable", nil)
		return
	}
	audits, err := c.store.ListCommandAudits(r.Context(), wsID, 100)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing chatops audit logs", err)
		return
	}
	if audits == nil {
		audits = []chatops.CommandAudit{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"audits": audits})
}
