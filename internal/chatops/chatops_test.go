package chatops

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/triage"
)

func TestParseCommandText(t *testing.T) {
	tests := []struct {
		raw      string
		wantCmd  string
		wantArgs string
	}{
		{"<@U12345> focus", "focus", ""},
		{"@coderabbit plan add rate limiting", "plan", "add rate limiting"},
		{"@scandrix skill add go-sec | check SQL params", "skill", "add go-sec | check SQL params"},
		{"/scandrix review #42", "review", "#42"},
		{"why is tests failing", "ask", "why is tests failing"},
	}
	for _, tc := range tests {
		gotCmd, gotArgs := ParseCommandText(tc.raw)
		if gotCmd != tc.wantCmd || gotArgs != tc.wantArgs {
			t.Fatalf("ParseCommandText(%q) = (%q, %q), want (%q, %q)", tc.raw, gotCmd, gotArgs, tc.wantCmd, tc.wantArgs)
		}
	}
}

func TestDispatcherFailClosedGates(t *testing.T) {
	d := NewDispatcher(nil, nil, "https://app.scandrix.dev")

	// Missing workspace fails closed
	res := d.Execute(context.Background(), ChatEnvelope{Provider: ProviderSlack, Command: "focus"})
	if res.Allowed || res.DeniedReason != "workspace_unlinked" {
		t.Fatalf("expected workspace_unlinked denial, got %+v", res)
	}

	// External guest / Slack Connect fails closed even with workspace set
	res = d.Execute(context.Background(), ChatEnvelope{
		Provider:        ProviderSlack,
		WorkspaceID:     uuid.New(),
		IsExternalGuest: true,
		Command:         "focus",
	})
	if res.Allowed || res.DeniedReason != "external_guest_blocked" {
		t.Fatalf("expected external_guest_blocked denial, got %+v", res)
	}

	// Entra #EXT# Teams guest fails closed
	res = d.Execute(context.Background(), ChatEnvelope{
		Provider:       ProviderTeams,
		WorkspaceID:    uuid.New(),
		ExternalUserID: "alice_contoso.com#EXT#@fabrikam.onmicrosoft.com",
		Command:        "status",
	})
	if res.Allowed || res.DeniedReason != "external_guest_blocked" {
		t.Fatalf("expected Entra #EXT# denial, got %+v", res)
	}

	// Skill SHA-256 verification helper
	const md = "# Safe Go SQL\nAlways use pgx parameterized queries."
	if VerifySkillDigest(md, "0000") {
		t.Fatalf("expected invalid SHA256 digest mismatch")
	}
	_ = httptest.NewRecorder()
}

type mockDispatchStore struct {
	bindings   map[string]uuid.UUID
	slackTeams map[string]uuid.UUID
	roles      map[uuid.UUID]struct {
		role   string
		active bool
	}
	approved map[string]bool
	skills   map[string]SkillArtifact
}

func (m *mockDispatchStore) ResolveWorkspaceBinding(_ context.Context, provider Provider, teamOrGuildID string) (uuid.UUID, error) {
	return m.bindings[string(provider)+":"+teamOrGuildID], nil
}
func (m *mockDispatchStore) ResolveWorkspaceForSlackTeam(_ context.Context, teamID string) (uuid.UUID, error) {
	return m.slackTeams[teamID], nil
}
func (m *mockDispatchStore) GetWorkspaceMemberRole(_ context.Context, wsID, userID uuid.UUID) (string, bool, error) {
	info, ok := m.roles[userID]
	return info.role, info.active, func() error {
		if !ok {
			return nil
		}
		return nil
	}()
}
func (m *mockDispatchStore) SaveConversationRef(context.Context, ChatEnvelope, *uuid.UUID) error {
	return nil
}
func (m *mockDispatchStore) IsChannelApproved(_ context.Context, wsID uuid.UUID, provider Provider, teamOrGuildID, channelID string) (bool, error) {
	return m.approved[wsID.String()+":"+string(provider)+":"+teamOrGuildID+":"+channelID], nil
}
func (m *mockDispatchStore) DailySpendForScope(context.Context, uuid.UUID, string) (float64, error) {
	return 0, nil
}
func (m *mockDispatchStore) RecordCommandAudit(context.Context, CommandAudit) error { return nil }
func (m *mockDispatchStore) ListSkills(context.Context, uuid.UUID, bool) ([]SkillArtifact, error) {
	return nil, nil
}
func (m *mockDispatchStore) GetSkillBySlug(context.Context, uuid.UUID, string) (*SkillArtifact, error) {
	return nil, nil
}
func (m *mockDispatchStore) UpsertSkill(_ context.Context, sk SkillArtifact) (*SkillArtifact, error) {
	sk.SHA256Digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	return &sk, nil
}
func (m *mockDispatchStore) DeleteSkill(context.Context, uuid.UUID, string) error { return nil }

type mockDispatchTriageStore struct {
	slackUsers map[string]*triage.UserSlackLink
}

func (m *mockDispatchTriageStore) ResolveSlackUserByExternalID(_ context.Context, wsID uuid.UUID, teamID, slackUserID string) (*triage.UserSlackLink, error) {
	return m.slackUsers[wsID.String()+":"+teamID+":"+slackUserID], nil
}
func (m *mockDispatchTriageStore) GetFocusView(context.Context, uuid.UUID, uuid.UUID, *uuid.UUID) (triage.FocusViewResponse, error) {
	return triage.FocusViewResponse{}, nil
}
func (m *mockDispatchTriageStore) ListPRs(context.Context, uuid.UUID, uuid.UUID, triage.ListPRFilter) ([]triage.TriagePR, error) {
	return nil, nil
}
func (m *mockDispatchTriageStore) ListSlackSubscriptions(context.Context, uuid.UUID, uuid.UUID) ([]triage.SlackSubscription, error) {
	return nil, nil
}

func TestDispatcher_TenantBindingAndRBACEnforced(t *testing.T) {
	wsBound := uuid.New()
	wsSpoofed := uuid.New()
	viewerUserID := uuid.New()
	memberUserID := uuid.New()

	store := &mockDispatchStore{
		bindings: map[string]uuid.UUID{
			"slack:T_BOUND":   wsBound,
			"discord:G_BOUND": wsBound,
		},
		slackTeams: map[string]uuid.UUID{},
		roles: map[uuid.UUID]struct {
			role   string
			active bool
		}{
			viewerUserID: {role: "viewer", active: true},
			memberUserID: {role: "member", active: true},
		},
		approved: map[string]bool{},
		skills:   map[string]SkillArtifact{},
	}
	triageStore := &mockDispatchTriageStore{
		slackUsers: map[string]*triage.UserSlackLink{
			wsBound.String() + ":T_BOUND:U_VIEWER": {UserID: viewerUserID},
			wsBound.String() + ":T_BOUND:U_MEMBER": {UserID: memberUserID},
		},
	}

	d := NewDispatcher(nil, nil, "https://app.scandrix.dev")
	d.store = store
	d.triageStore = triageStore

	// 1. Unbound team cannot pass an attacker WorkspaceID override
	resUnbound := d.Execute(context.Background(), ChatEnvelope{
		Provider:       ProviderDiscord,
		WorkspaceID:    wsSpoofed,
		TeamOrGuildID:  "G_ATTACKER",
		ExternalUserID: "D_1",
		Command:        "help",
	})
	if resUnbound.Allowed || resUnbound.DeniedReason != "workspace_unlinked" || resUnbound.WorkspaceID != uuid.Nil {
		t.Fatalf("expected unbound WorkspaceID to fail closed with workspace_unlinked, got %+v", resUnbound)
	}

	// 2. Spoofed mismatched WorkspaceID with bound team fails closed with workspace_mismatch
	resMismatch := d.Execute(context.Background(), ChatEnvelope{
		Provider:       ProviderSlack,
		WorkspaceID:    wsSpoofed,
		TeamOrGuildID:  "T_BOUND",
		ExternalUserID: "U_MEMBER",
		Command:        "help",
	})
	if resMismatch.Allowed || resMismatch.DeniedReason != "workspace_mismatch" {
		t.Fatalf("expected workspace_mismatch denial, got %+v", resMismatch)
	}

	// 3. Viewer role cannot invoke write ChatOps commands (plan / skill add)
	resViewer := d.Execute(context.Background(), ChatEnvelope{
		Provider:       ProviderSlack,
		TeamOrGuildID:  "T_BOUND",
		ExternalUserID: "U_VIEWER",
		Command:        "plan",
		Args:           "bypass rbac",
	})
	if resViewer.Allowed || resViewer.DeniedReason != "insufficient_permissions" {
		t.Fatalf("expected Viewer plan command denied with insufficient_permissions, got %+v", resViewer)
	}

	// 4. Active member passes and propagates resolved WorkspaceID on ReplyPayload
	resMember := d.Execute(context.Background(), ChatEnvelope{
		Provider:       ProviderSlack,
		TeamOrGuildID:  "T_BOUND",
		ExternalUserID: "U_MEMBER",
		Command:        "skill",
		Args:           "add safe-rule | always validate inputs",
	})
	if !resMember.Allowed || resMember.WorkspaceID != wsBound {
		t.Fatalf("expected active member skill add to succeed for wsBound, got %+v", resMember)
	}
}
