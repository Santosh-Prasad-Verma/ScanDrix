package chatops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/enterprise/rbac"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/planning"
	"github.com/scandrix/backend/internal/triage"
	"github.com/scandrix/backend/pkg/models"
)

// ReplyPayload holds normalized response text + platform-native Slack Block Kit / Teams Card / Discord Embed payloads.
type ReplyPayload struct {
	WorkspaceID  uuid.UUID        `json:"-"`
	Allowed      bool             `json:"allowed"`
	DeniedReason string           `json:"denied_reason,omitempty"`
	Text         string           `json:"text"`
	Blocks       []map[string]any `json:"blocks,omitempty"`
	Card         map[string]any   `json:"card,omitempty"`
	Embeds       []map[string]any `json:"embeds,omitempty"`
}

type dispatchStore interface {
	ResolveWorkspaceBinding(ctx context.Context, provider Provider, teamOrGuildID string) (uuid.UUID, error)
	ResolveWorkspaceForSlackTeam(ctx context.Context, teamID string) (uuid.UUID, error)
	GetWorkspaceMemberRole(ctx context.Context, wsID, userID uuid.UUID) (role string, active bool, err error)
	SaveConversationRef(ctx context.Context, env ChatEnvelope, linkedUserID *uuid.UUID) error
	IsChannelApproved(ctx context.Context, wsID uuid.UUID, provider Provider, teamOrGuildID, channelID string) (bool, error)
	DailySpendForScope(ctx context.Context, wsID uuid.UUID, scopeKind string) (float64, error)
	RecordCommandAudit(ctx context.Context, audit CommandAudit) error
	ListSkills(ctx context.Context, wsID uuid.UUID, publicOnly bool) ([]SkillArtifact, error)
	GetSkillBySlug(ctx context.Context, wsID uuid.UUID, slug string) (*SkillArtifact, error)
	UpsertSkill(ctx context.Context, sk SkillArtifact) (*SkillArtifact, error)
	DeleteSkill(ctx context.Context, wsID uuid.UUID, slug string) error
}

type dispatchTriageStore interface {
	ResolveSlackUserByExternalID(ctx context.Context, workspaceID uuid.UUID, teamID, slackUserID string) (*triage.UserSlackLink, error)
	GetFocusView(ctx context.Context, workspaceID, userID uuid.UUID, repoID *uuid.UUID) (triage.FocusViewResponse, error)
	ListPRs(ctx context.Context, workspaceID, userID uuid.UUID, filter triage.ListPRFilter) ([]triage.TriagePR, error)
	ListSlackSubscriptions(ctx context.Context, workspaceID, userID uuid.UUID) ([]triage.SlackSubscription, error)
}

// Dispatcher validates identity/channel/spend policies and executes CodeRabbit-style ChatOps commands
// across Slack, MS Teams, and Discord backed by live PostgreSQL Triage, Plan, Review, and Skills stores.
type Dispatcher struct {
	repo          *database.Repository
	store         dispatchStore
	triageStore   dispatchTriageStore
	planningStore *planning.PostgresStore
	slackSvc      *triage.SlackService
	llmGw         *llm.Gateway
	policyEngine  *rbac.PolicyEngine
	httpClient    *http.Client
	allowLocal    bool
}

// NewDispatcher initializes a ChatOps dispatcher bound to real workspace stores.
func NewDispatcher(repo *database.Repository, llmGw *llm.Gateway, appBaseURL string) *Dispatcher {
	var dbc *database.Client
	if repo != nil {
		dbc = repo.Client()
	}
	var store dispatchStore
	if ps := NewPostgresStore(dbc); ps != nil {
		store = ps
	}
	var ts dispatchTriageStore
	if tps := triage.NewPostgresStore(dbc); tps != nil {
		ts = tps
	}
	return &Dispatcher{
		repo:          repo,
		store:         store,
		triageStore:   ts,
		planningStore: planning.NewPostgresStore(dbc),
		slackSvc:      triage.NewSlackService(appBaseURL),
		llmGw:         llmGw,
		policyEngine:  rbac.NewPolicyEngine(),
		httpClient: netguard.NewClient(15, netguard.Options{
			BlockPrivateNetworks: true,
		}),
	}
}

// ParseCommandText extracts canonical verb & arguments from mentions (`<@U123> plan ...` or `/coderabbit focus`).
func ParseCommandText(raw string) (cmd, args string) {
	trimmed := strings.TrimSpace(raw)
	for strings.HasPrefix(trimmed, "<@") {
		if end := strings.Index(trimmed, ">"); end >= 0 {
			trimmed = strings.TrimSpace(trimmed[end+1:])
		} else {
			break
		}
	}
	for _, prefix := range []string{"@scandrix", "@coderabbit", "/scandrix", "/coderabbit"} {
		if strings.HasPrefix(strings.ToLower(trimmed), prefix) {
			trimmed = strings.TrimSpace(trimmed[len(prefix):])
			break
		}
	}
	if trimmed == "" {
		return "help", ""
	}
	fields := strings.Fields(trimmed)
	cmd = strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	if len(fields) > 1 {
		args = strings.TrimSpace(trimmed[len(fields[0]):])
	}
	switch cmd {
	case "focus", "triage", "review", "plan", "ask", "skill", "skills", "status", "help":
		return cmd, args
	default:
		return "ask", trimmed
	}
}

// Execute enforces fail-closed security gates, persists conversation coordinates, runs the command, and audits it.
func (d *Dispatcher) Execute(ctx context.Context, env ChatEnvelope) ReplyPayload {
	if env.Command == "" {
		env.Command, env.Args = ParseCommandText(env.RawText)
	}
	if env.ScopeKind == "" {
		env.ScopeKind = "interactive"
	}

	// 1. Block untrusted external guests / Slack Connect / Entra #EXT# actors fail-closed first.
	if env.IsExternalGuest || strings.Contains(strings.ToUpper(env.ExternalUserID), "#EXT#") || strings.Contains(strings.ToUpper(env.ExternalEmail), "#EXT#") {
		return d.deny(ctx, env, nil, "external_guest_blocked", "External guest / Slack Connect accounts cannot invoke ScanDrix ChatOps commands.")
	}

	// 2. Resolve workspace strictly from server-side bindings (chat_workspace_bindings / user_slack_links).
	// Security (SEC-005): Never trust a caller-supplied WorkspaceID when database bindings are active.
	if d.store != nil {
		var boundWS uuid.UUID
		if strings.TrimSpace(env.TeamOrGuildID) != "" {
			if bws, err := d.store.ResolveWorkspaceBinding(ctx, env.Provider, env.TeamOrGuildID); err == nil && bws != uuid.Nil {
				boundWS = bws
			} else if env.Provider == ProviderSlack {
				if resolved, sErr := d.store.ResolveWorkspaceForSlackTeam(ctx, env.TeamOrGuildID); sErr == nil && resolved != uuid.Nil {
					boundWS = resolved
				}
			}
		}
		if boundWS == uuid.Nil {
			env.WorkspaceID = uuid.Nil
			return d.deny(ctx, env, nil, "workspace_unlinked", "This chat workspace is not linked to a ScanDrix workspace yet. Configure a provider binding under Integrations -> ChatOps.")
		}
		if env.WorkspaceID != uuid.Nil && env.WorkspaceID != boundWS {
			return d.deny(ctx, env, nil, "workspace_mismatch", "Chat provider binding belongs to a different ScanDrix workspace.")
		}
		env.WorkspaceID = boundWS
	}
	if env.WorkspaceID == uuid.Nil {
		return d.deny(ctx, env, nil, "workspace_unlinked", "This chat workspace is not linked to a ScanDrix workspace yet. Configure a provider binding under Integrations -> ChatOps.")
	}

	// 3. Resolve linked ScanDrix user & verify active workspace membership/role (SEC-005).
	var linkedUserID *uuid.UUID
	var linkedRole string
	if env.Provider == ProviderSlack && d.triageStore != nil && env.ExternalUserID != "" {
		if link, err := d.triageStore.ResolveSlackUserByExternalID(ctx, env.WorkspaceID, env.TeamOrGuildID, env.ExternalUserID); err == nil && link != nil && link.UserID != uuid.Nil {
			if d.store != nil {
				role, active, roleErr := d.store.GetWorkspaceMemberRole(ctx, env.WorkspaceID, link.UserID)
				if roleErr != nil || !active {
					linkedUserID = nil
				} else {
					linkedUserID = &link.UserID
					linkedRole = role
				}
			} else {
				linkedUserID = &link.UserID
			}
		}
	}

	// 4. Persist Teams/Slack/Discord ConversationReference cleanly for async thread replies.
	if d.store != nil {
		_ = d.store.SaveConversationRef(ctx, env, linkedUserID)
	}

	// 5. Public-channel maintainer approval gate (prevents arbitrary public Discord/Slack room abuse).
	if env.IsPublicChannel && d.store != nil {
		approved, err := d.store.IsChannelApproved(ctx, env.WorkspaceID, env.Provider, env.TeamOrGuildID, env.ChannelID)
		if err != nil || !approved {
			return d.deny(ctx, env, linkedUserID, "public_channel_unapproved", "This public channel has not been approved for ScanDrix ChatOps by a workspace maintainer (`PUT /api/chatops/channels/approval`).")
		}
	}

	// 6. Enforce split interactive vs automation daily spend caps.
	if d.store != nil {
		spent, err := d.store.DailySpendForScope(ctx, env.WorkspaceID, env.ScopeKind)
		limit := DefaultInteractiveDailyCapUSD
		if env.ScopeKind == "automation" {
			limit = DefaultAutomationDailyCapUSD
		}
		if err == nil && spent >= limit {
			return d.deny(ctx, env, linkedUserID, "daily_chatops_spend_cap", fmt.Sprintf("Daily %s ChatOps spend limit ($%.2f) reached for this workspace.", env.ScopeKind, limit))
		}
	}

	// 7. Execute canonical verb against live backend stores.
	var text string
	switch env.Command {
	case "help":
		text = "*ScanDrix ChatOps Commands*\n• `focus` / `triage` — Show your Now & Next PR triage queues\n• `review <#PR>` — Check latest PR review & security findings status\n• `plan <feature description>` — Create a grounded ScanDrix Coding Plan\n• `skill list` / `skill add <slug> | <markdown>` — Manage reusable workspace skills\n• `ask <question>` — Ask about active PRs, rules, or architecture"
	case "focus", "triage":
		text = d.runFocusCommand(ctx, env.WorkspaceID, linkedUserID)
	case "status":
		text = d.runStatusCommand(ctx, env.WorkspaceID)
	case "review":
		text = d.runReviewLookup(ctx, env.WorkspaceID, env.Args)
	case "plan":
		if linkedUserID == nil || *linkedUserID == uuid.Nil {
			return d.deny(ctx, env, nil, "identity_link_required", "Please link your ScanDrix user profile before creating Coding Plans from chat.")
		}
		if !d.canWriteChatAction(linkedRole) {
			return d.deny(ctx, env, linkedUserID, "insufficient_permissions", "Your workspace role does not permit creating Coding Plans from ChatOps.")
		}
		text = d.runCreatePlanCommand(ctx, env.WorkspaceID, *linkedUserID, env.Args)
	case "skill", "skills":
		if d.isSkillWriteSubcommand(env.Args) {
			if linkedUserID == nil || *linkedUserID == uuid.Nil {
				return d.deny(ctx, env, nil, "identity_link_required", "Link your ScanDrix user profile before managing workspace skills from chat.")
			}
			if !d.canWriteChatAction(linkedRole) {
				return d.deny(ctx, env, linkedUserID, "insufficient_permissions", "Your workspace role does not permit modifying workspace skills from ChatOps.")
			}
		}
		text = d.runSkillCommand(ctx, env, linkedUserID)
	default:
		text = d.runAskCommand(ctx, env.WorkspaceID, env.Args)
	}

	if d.store != nil {
		_ = d.store.RecordCommandAudit(ctx, CommandAudit{
			WorkspaceID:    env.WorkspaceID,
			Provider:       env.Provider,
			ExternalUserID: env.ExternalUserID,
			LinkedUserID:   linkedUserID,
			Command:        env.Command,
			ScopeKind:      env.ScopeKind,
			Status:         "completed",
		})
	}
	return d.formatReply(env, true, "", text)
}

func (d *Dispatcher) deny(ctx context.Context, env ChatEnvelope, linkedUser *uuid.UUID, code, msg string) ReplyPayload {
	if d.store != nil && env.WorkspaceID != uuid.Nil {
		_ = d.store.RecordCommandAudit(ctx, CommandAudit{
			WorkspaceID:    env.WorkspaceID,
			Provider:       env.Provider,
			ExternalUserID: env.ExternalUserID,
			LinkedUserID:   linkedUser,
			Command:        env.Command,
			ScopeKind:      env.ScopeKind,
			Status:         "denied",
			DenialReason:   code,
		})
	}
	return d.formatReply(env, false, code, "⛔ "+msg)
}

func (d *Dispatcher) canWriteChatAction(role string) bool {
	if role == "" {
		return d.store == nil
	}
	pe := d.policyEngine
	if pe == nil {
		pe = rbac.NewPolicyEngine()
	}
	return pe.Can(models.UserRole(strings.ToLower(strings.TrimSpace(role))), rbac.ActionUpdate, rbac.ResourceReviews)
}

func (d *Dispatcher) isSkillWriteSubcommand(args string) bool {
	parts := strings.Fields(strings.TrimSpace(args))
	if len(parts) == 0 {
		return false
	}
	return strings.EqualFold(parts[0], "add") || strings.EqualFold(parts[0], "delete")
}

func (d *Dispatcher) formatReply(env ChatEnvelope, allowed bool, deniedReason, text string) ReplyPayload {
	payload := ReplyPayload{
		WorkspaceID:  env.WorkspaceID,
		Allowed:      allowed,
		DeniedReason: deniedReason,
		Text:         text,
	}
	payload.Blocks = []map[string]any{
		{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": text}},
	}
	payload.Card = map[string]any{
		"type": "message",
		"attachments": []map[string]any{{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content": map[string]any{
				"type":    "AdaptiveCard",
				"version": "1.4",
				"body":    []map[string]any{{"type": "TextBlock", "text": text, "wrap": true}},
			},
		}},
	}
	payload.Embeds = []map[string]any{{
		"title":       "ScanDrix ChatOps",
		"description": text,
		"color":       0x2563EB,
	}}
	return payload
}

func (d *Dispatcher) runFocusCommand(ctx context.Context, wsID uuid.UUID, actor *uuid.UUID) string {
	if d.triageStore == nil {
		return "Triage database store unavailable."
	}
	u := uuid.Nil
	if actor != nil {
		u = *actor
	}
	focus, err := d.triageStore.GetFocusView(ctx, wsID, u, nil)
	if err != nil {
		return fmt.Sprintf("Failed querying focus lanes: %v", err)
	}
	if focus.TotalEvaluated == 0 {
		return "No open pull requests currently queued in Triage Focus lanes."
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("*Focus Now (%d)* · *Up Next (%d)* · *Later (%d)* (Using %.1f complexity units)\n",
		len(focus.Now), len(focus.Next), len(focus.Later), focus.UsedNowUnits))
	for i := 0; i < min(len(focus.Now), 5); i++ {
		pr := focus.Now[i]
		sb.WriteString(fmt.Sprintf("• *[%s]* #%d %s (`%s`)\n", pr.EffectivePriority, pr.PRNumber, pr.Title, pr.WorkflowBucket))
	}
	return strings.TrimSpace(sb.String())
}

func (d *Dispatcher) runStatusCommand(ctx context.Context, wsID uuid.UUID) string {
	if d.repo == nil {
		return "Repository store unavailable."
	}
	repos, err := d.repo.ListTrackedRepositories(ctx, wsID)
	if err != nil {
		return fmt.Sprintf("Failed inspecting workspace repositories: %v", err)
	}
	prs, _ := d.triageStore.ListPRs(ctx, wsID, uuid.Nil, triage.ListPRFilter{State: "open", Limit: 50})
	return fmt.Sprintf("Workspace online: *%d* tracked repository/repositories, *%d* open PR(s) indexed in Triage.", len(repos), len(prs))
}

func (d *Dispatcher) runReviewLookup(ctx context.Context, wsID uuid.UUID, args string) string {
	if d.repo == nil {
		return "Database store unavailable."
	}
	numStr := strings.TrimPrefix(strings.TrimSpace(args), "#")
	prNum, _ := strconv.Atoi(numStr)
	filter := models.PullRequestExecutionFilter{Page: 1, Limit: 5}
	page, err := d.repo.ListPullRequestExecutions(ctx, wsID, filter)
	if err != nil || page == nil || len(page.Data) == 0 {
		return "No recent PR reviews found in this workspace yet."
	}
	for _, r := range page.Data {
		if prNum == 0 || r.PullRequestNumber == prNum {
			return fmt.Sprintf("PR *#%d* (`%s`) — Status: `%s` · Suggestions: *%d* · %s", r.PullRequestNumber, r.RepositoryName, r.Status, r.SuggestionsCount, r.PullRequestTitle)
		}
	}
	return fmt.Sprintf("No recent review record matched PR #%d.", prNum)
}

func (d *Dispatcher) runCreatePlanCommand(ctx context.Context, wsID, userID uuid.UUID, prompt string) string {
	if strings.TrimSpace(prompt) == "" {
		return "Provide a feature prompt: `/scandrix plan <what to build>`"
	}
	if d.planningStore == nil {
		return "Planning database store unavailable."
	}
	title := strings.Split(strings.TrimSpace(prompt), "\n")[0]
	if len(title) > 80 {
		title = title[:80]
	}
	plan := &planning.CodingPlan{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		SourceKind:      "freeform",
		Title:           title,
		InputPrompt:     strings.TrimSpace(prompt),
		Status:          planning.StatusNeedsReview,
		CreatedByUserID: &userID,
	}
	ver := &planning.CodingPlanVersion{
		ID:              uuid.New(),
		WorkspaceID:     wsID,
		PlanID:          plan.ID,
		VersionNum:      1,
		BaseCommitSHA:   "HEAD",
		SummaryMD:       fmt.Sprintf("Plan created from ChatOps: %s", title),
		TriggerReason:   "initial",
		CreatedByUserID: &userID,
	}
	created, _, err := d.planningStore.CreatePlanWithVersion(ctx, plan, ver)
	if err != nil {
		return fmt.Sprintf("Failed creating Coding Plan: %v", err)
	}
	return fmt.Sprintf("Created Coding Plan *%s* (ID `%s`). Open `/plan/%s` in ScanDrix Dashboard to refine and run synthesis.", created.Title, created.ID, created.ID)
}

func (d *Dispatcher) runSkillCommand(ctx context.Context, env ChatEnvelope, linkedUser *uuid.UUID) string {
	if d.store == nil {
		return "Skills store unavailable."
	}
	parts := strings.Fields(strings.TrimSpace(env.Args))
	if len(parts) == 0 || strings.EqualFold(parts[0], "list") {
		items, err := d.store.ListSkills(ctx, env.WorkspaceID, env.IsPublicChannel)
		if err != nil {
			return fmt.Sprintf("Failed listing skills: %v", err)
		}
		if len(items) == 0 {
			return "No workspace chat skills published yet (`skill add <slug> | <SKILL.md content>`)."
		}
		var sb strings.Builder
		sb.WriteString("*Workspace Skills*\n")
		for _, it := range items {
			sb.WriteString(fmt.Sprintf("• `%s` (%s) — sha256:`%s`\n", it.Slug, it.VisibilityScope, it.SHA256Digest[:12]))
		}
		return strings.TrimSpace(sb.String())
	}
	if strings.EqualFold(parts[0], "get") && len(parts) >= 2 {
		sk, err := d.store.GetSkillBySlug(ctx, env.WorkspaceID, parts[1])
		if err != nil {
			return fmt.Sprintf("Skill `%s` not found.", parts[1])
		}
		if env.IsPublicChannel && sk.VisibilityScope != "public" {
			return fmt.Sprintf("Skill `%s` is private and cannot be displayed in a public channel.", sk.Slug)
		}
		return fmt.Sprintf("*%s* (`%s`, sha256:`%s`)\n```markdown\n%s\n```", sk.Slug, sk.VisibilityScope, sk.SHA256Digest[:12], sk.SkillMarkdown)
	}
	if strings.EqualFold(parts[0], "delete") && len(parts) >= 2 {
		if linkedUser == nil || *linkedUser == uuid.Nil {
			return "Link your ScanDrix user profile before deleting workspace skills."
		}
		if err := d.store.DeleteSkill(ctx, env.WorkspaceID, parts[1]); err != nil {
			return fmt.Sprintf("Failed deleting skill `%s`: %v", parts[1], err)
		}
		return fmt.Sprintf("Deleted skill `%s` from workspace catalog.", parts[1])
	}
	if strings.EqualFold(parts[0], "add") {
		if linkedUser == nil || *linkedUser == uuid.Nil {
			return "Link your ScanDrix user profile before authoring reusable workspace skills."
		}
		rest := strings.TrimSpace(strings.TrimPrefix(env.Args, parts[0]))
		chunks := strings.SplitN(rest, "|", 2)
		if len(chunks) != 2 || strings.TrimSpace(chunks[0]) == "" || strings.TrimSpace(chunks[1]) == "" {
			return "Usage: `skill add <slug> | <SKILL.md markdown>`"
		}
		vis := "private"
		if env.IsPublicChannel {
			vis = "public"
		}
		saved, err := d.store.UpsertSkill(ctx, SkillArtifact{
			WorkspaceID:     env.WorkspaceID,
			Slug:            strings.TrimSpace(chunks[0]),
			Name:            strings.TrimSpace(chunks[0]),
			VisibilityScope: vis,
			SkillMarkdown:   strings.TrimSpace(chunks[1]),
			AuthorUserID:    *linkedUser,
		})
		if err != nil {
			return fmt.Sprintf("Failed saving skill: %v", err)
		}
		return fmt.Sprintf("Saved skill `%s` (`%s`, sha256 `%s`). Sync locally with `scandrix skills install %s`.", saved.Slug, saved.VisibilityScope, saved.SHA256Digest[:12], saved.Slug)
	}
	return "Unsupported skill subcommand. Try `skill list`, `skill get <slug>`, `skill add <slug> | <markdown>`, or `skill delete <slug>`."
}

func (d *Dispatcher) runAskCommand(ctx context.Context, wsID uuid.UUID, question string) string {
	if strings.TrimSpace(question) == "" {
		return "Ask any question about recent workspace PRs, Triage priorities, or security findings."
	}
	var contextLines []string
	if d.repo != nil {
		if repos, err := d.repo.ListTrackedRepositories(ctx, wsID); err == nil && len(repos) > 0 {
			for i := 0; i < min(len(repos), 8); i++ {
				contextLines = append(contextLines, fmt.Sprintf("Repo: %s (default branch: %s)", repos[i].NamespacePath, repos[i].DefaultBranch))
			}
		}
	}
	if d.triageStore != nil {
		if prs, err := d.triageStore.ListPRs(ctx, wsID, uuid.Nil, triage.ListPRFilter{State: "open", Search: question, Limit: 5}); err == nil && len(prs) > 0 {
			for _, pr := range prs {
				contextLines = append(contextLines, fmt.Sprintf("Matching Open PR #%d: %s (priority=%s bucket=%s)", pr.PRNumber, pr.Title, pr.EffectivePriority, pr.WorkflowBucket))
			}
		} else if recent, err := d.triageStore.ListPRs(ctx, wsID, uuid.Nil, triage.ListPRFilter{State: "open", Limit: 5}); err == nil {
			for _, pr := range recent {
				contextLines = append(contextLines, fmt.Sprintf("Open PR #%d: %s (priority=%s bucket=%s)", pr.PRNumber, pr.Title, pr.EffectivePriority, pr.WorkflowBucket))
			}
		}
	}
	if d.llmGw != nil && len(contextLines) > 0 {
		sysPrompt := "You are ScanDrix Bot in a developer team chat. Answer concisely using ONLY the verified workspace telemetry provided below. If details are absent, say so explicitly.\n\n" + strings.Join(contextLines, "\n")
		if ans, err := d.llmGw.GenerateChatResponseWithPolicy(ctx, wsID, nil, "", sysPrompt, nil, question); err != nil {
			slog.Warn("chatops.ask.llm_failed", "workspace_id", wsID, "error", err)
		} else if strings.TrimSpace(ans) != "" {
			return strings.TrimSpace(ans)
		}
	}
	if len(contextLines) > 0 {
		return fmt.Sprintf("Workspace context matching %q:\n• %s", question, strings.Join(contextLines[:min(len(contextLines), 5)], "\n• "))
	}
	return fmt.Sprintf("No open PR or tracked repository matched %q yet; run `focus` for priority queues or `review <#PR>` for a specific PR.", question)
}

// PostSlackResponseURL posts delayed slash-command results back to Slack's signed response_url.
func (d *Dispatcher) PostSlackResponseURL(ctx context.Context, responseURL string, reply ReplyPayload) error {
	clean := strings.TrimSpace(responseURL)
	if clean == "" {
		return nil
	}
	if !d.allowLocal {
		if _, err := netguard.Validate(clean, netguard.Options{AllowHostSuffix: "slack.com", BlockPrivateNetworks: true}); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"response_type": "ephemeral",
		"text":          reply.Text,
		"blocks":        reply.Blocks,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, clean, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PostTeamsProactiveReply sends a reply to MS Teams via persisted ConversationReference (`serviceUrl`)
// using MICROSOFT_APP_ID / MICROSOFT_APP_PASSWORD client_credentials when configured.
func (d *Dispatcher) PostTeamsProactiveReply(ctx context.Context, serviceURL, conversationID, replyToActivityID string, reply ReplyPayload) error {
	appID := strings.TrimSpace(os.Getenv("MICROSOFT_APP_ID"))
	if appID == "" {
		appID = strings.TrimSpace(os.Getenv("TEAMS_APP_ID"))
	}
	appSecret := strings.TrimSpace(os.Getenv("MICROSOFT_APP_PASSWORD"))
	if appSecret == "" {
		appSecret = strings.TrimSpace(os.Getenv("TEAMS_APP_PASSWORD"))
	}
	if appID == "" || appSecret == "" || strings.TrimSpace(serviceURL) == "" || strings.TrimSpace(conversationID) == "" {
		return nil
	}
	if !d.allowLocal {
		if _, err := netguard.Validate(serviceURL, netguard.Options{AllowHostSuffix: "botframework.com", BlockPrivateNetworks: true}); err != nil {
			return err
		}
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {appID},
		"client_secret": {appSecret},
		"scope":         {"https://api.botframework.com/.default"},
	}
	tokReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://login.microsoftonline.com/botframework.com/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokResp, err := d.httpClient.Do(tokReq)
	if err != nil {
		return err
	}
	defer tokResp.Body.Close()
	var tokBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(tokResp.Body, 1<<20)).Decode(&tokBody); err != nil || tokBody.AccessToken == "" {
		return fmt.Errorf("teams botframework oauth failed")
	}

	endpoint := strings.TrimRight(serviceURL, "/") + "/v3/conversations/" + url.PathEscape(conversationID) + "/activities"
	if replyToActivityID != "" {
		endpoint += "/" + url.PathEscape(replyToActivityID)
	}
	bodyBytes, _ := json.Marshal(reply.Card)
	msgReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	msgReq.Header.Set("Authorization", "Bearer "+tokBody.AccessToken)
	msgReq.Header.Set("Content-Type", "application/json")
	msgResp, err := d.httpClient.Do(msgReq)
	if err != nil {
		return err
	}
	msgResp.Body.Close()
	return nil
}

// SetSlackAssistantThreadStatus updates Slack's native `assistant.threads.setStatus` spinner.
func (d *Dispatcher) SetSlackAssistantThreadStatus(ctx context.Context, botToken, channelID, threadTS, statusText string) error {
	if strings.TrimSpace(botToken) == "" || channelID == "" || threadTS == "" {
		return nil
	}
	endpoint := "https://slack.com/api/assistant.threads.setStatus"
	if !d.allowLocal {
		if _, err := netguard.Validate(endpoint, netguard.Options{AllowHostSuffix: "slack.com", BlockPrivateNetworks: true}); err != nil {
			return err
		}
	}
	body, _ := json.Marshal(map[string]any{
		"channel_id": channelID,
		"thread_ts":  threadTS,
		"status":     statusText,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+botToken)
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// PostSlackThreadReply posts an async Bot reply inside a Slack thread using chat.postMessage.
func (d *Dispatcher) PostSlackThreadReply(ctx context.Context, wsID uuid.UUID, channelID, threadTS string, reply ReplyPayload) error {
	botToken := d.resolveSlackBotToken(ctx, wsID)
	if botToken == "" || channelID == "" {
		return nil
	}
	endpoint := "https://slack.com/api/chat.postMessage"
	if !d.allowLocal {
		if _, err := netguard.Validate(endpoint, netguard.Options{AllowHostSuffix: "slack.com", BlockPrivateNetworks: true}); err != nil {
			return err
		}
	}
	payload := map[string]any{
		"channel": channelID,
		"text":    reply.Text,
		"blocks":  reply.Blocks,
	}
	if threadTS != "" {
		payload["thread_ts"] = threadTS
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+botToken)
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// SendDiscordInteractionFollowup dispatches an async reply using Discord's 12-minute interaction token webhook.
func (d *Dispatcher) SendDiscordInteractionFollowup(ctx context.Context, appID, interactionToken string, reply ReplyPayload) error {
	if strings.TrimSpace(appID) == "" || strings.TrimSpace(interactionToken) == "" {
		return nil
	}
	endpoint := fmt.Sprintf("https://discord.com/api/v10/webhooks/%s/%s", appID, interactionToken)
	if !d.allowLocal {
		if _, err := netguard.Validate(endpoint, netguard.Options{AllowedHosts: []string{"discord.com"}, BlockPrivateNetworks: true}); err != nil {
			return err
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"content": reply.Text,
		"embeds":  reply.Embeds,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func (d *Dispatcher) resolveSlackBotToken(ctx context.Context, wsID uuid.UUID) string {
	if d.repo != nil && wsID != uuid.Nil {
		if conn, err := d.repo.GetIntegrationConnection(ctx, wsID, models.SCMProvider("slack")); err == nil && conn != nil {
			if tok := strings.TrimSpace(conn.AccessTokenEnc); tok != "" {
				return tok
			}
		}
	}
	return strings.TrimSpace(os.Getenv("SLACK_BOT_TOKEN"))
}

// TriggerAppHomePublish handles Slack `app_home_opened` events by computing Focus Lanes & publishing `views.publish`.
func (d *Dispatcher) TriggerAppHomePublish(ctx context.Context, teamID, slackUserID string) {
	if d.store == nil || d.triageStore == nil || d.slackSvc == nil {
		return
	}
	wsID, err := d.store.ResolveWorkspaceForSlackTeam(ctx, teamID)
	if err != nil || wsID == uuid.Nil {
		return
	}
	botToken := d.resolveSlackBotToken(ctx, wsID)
	if botToken == "" {
		return
	}
	var userID uuid.UUID
	if link, lErr := d.triageStore.ResolveSlackUserByExternalID(ctx, wsID, teamID, slackUserID); lErr == nil && link != nil {
		userID = link.UserID
	}
	focus, fErr := d.triageStore.GetFocusView(ctx, wsID, userID, nil)
	if fErr != nil {
		return
	}
	subs, _ := d.triageStore.ListSlackSubscriptions(ctx, wsID, userID)
	followed := make(map[uuid.UUID]bool)
	for _, s := range subs {
		if s.Kind == "pr_home_follow" && s.TriagePRID != nil {
			followed[*s.TriagePRID] = true
		}
	}
	view := d.slackSvc.BuildAppHomeView(wsID, focus, followed)
	ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = d.slackSvc.PublishAppHome(ctxTimeout, botToken, slackUserID, view)
}
