package chatops

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Provider names canonical chat platforms supported by ChatEnvelope.
type Provider string

const (
	ProviderSlack   Provider = "slack"
	ProviderTeams   Provider = "teams"
	ProviderDiscord Provider = "discord"
)

// ChatEnvelope normalizes inbound Slack/Teams/Discord mentions, slash commands, and actions.
type ChatEnvelope struct {
	Provider        Provider        `json:"provider"`
	WorkspaceID     uuid.UUID       `json:"workspace_id"`
	TeamOrGuildID   string          `json:"team_or_guild_id"`
	ChannelID       string          `json:"channel_id"`
	ThreadID        string          `json:"thread_id"`
	ServiceURL      string          `json:"service_url,omitempty"`
	ExternalUserID  string          `json:"external_user_id"`
	ExternalEmail   string          `json:"external_email,omitempty"`
	ActorDisplay    string          `json:"actor_display,omitempty"`
	IsExternalGuest bool            `json:"is_external_guest"` // e.g. Slack Connect / external guest
	IsPublicChannel bool            `json:"is_public_channel"`
	Command         string          `json:"command"`   // focus | triage | review | plan | ask | skill | status | help
	Args            string          `json:"args"`
	RawText         string          `json:"raw_text"`
	ScopeKind       string          `json:"scope_kind"` // interactive | automation
	ResponseURL     string          `json:"response_url,omitempty"`
	ApplicationID   string          `json:"application_id,omitempty"`
	InteractionTok  string          `json:"interaction_token,omitempty"`
	ConversationRef json.RawMessage `json:"conversation_ref,omitempty"`
}

// SkillArtifact mirrors public.chat_skill_artifacts.
type SkillArtifact struct {
	ID              uuid.UUID `json:"id"`
	WorkspaceID     uuid.UUID `json:"workspace_id"`
	Slug            string    `json:"slug"`
	Name            string    `json:"name"`
	Description     string    `json:"description"`
	VisibilityScope string    `json:"visibility_scope"` // public | private
	SkillMarkdown   string    `json:"skill_markdown"`
	SHA256Digest    string    `json:"sha256_digest"`
	AuthorUserID    uuid.UUID `json:"author_user_id"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// CommandAudit mirrors public.chat_command_audit.
type CommandAudit struct {
	ID             uuid.UUID  `json:"id"`
	WorkspaceID    uuid.UUID  `json:"workspace_id"`
	Provider       Provider   `json:"provider"`
	ExternalUserID string     `json:"external_user_id"`
	LinkedUserID   *uuid.UUID `json:"linked_user_id,omitempty"`
	Command        string     `json:"command"`
	ScopeKind      string     `json:"scope_kind"`
	TokensUsed     int        `json:"tokens_used"`
	CostUSD        float64    `json:"cost_usd"`
	Status         string     `json:"status"`
	DenialReason   string     `json:"denial_reason,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// ChannelApproval mirrors public.chat_channel_approvals.
type ChannelApproval struct {
	ID                 uuid.UUID `json:"id"`
	WorkspaceID        uuid.UUID `json:"workspace_id"`
	Provider           Provider  `json:"provider"`
	TeamOrGuildID      string    `json:"team_or_guild_id"`
	ChannelID          string    `json:"channel_id"`
	AllowPublicChannel bool      `json:"allow_public_channel"`
	ApprovedByUserID   uuid.UUID `json:"approved_by_user_id"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// WorkspaceBinding mirrors public.chat_workspace_bindings (links Slack team / Teams tenant / Discord guild to a workspace).
type WorkspaceBinding struct {
	ID             uuid.UUID `json:"id"`
	WorkspaceID    uuid.UUID `json:"workspace_id"`
	Provider       Provider  `json:"provider"`
	TeamOrGuildID  string    `json:"team_or_guild_id"`
	DisplayName    string    `json:"display_name"`
	LinkedByUserID uuid.UUID `json:"linked_by_user_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}
