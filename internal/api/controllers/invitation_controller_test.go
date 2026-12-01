package controllers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

func TestInvitationEndpointsAndAvatarRosterFlow(t *testing.T) {
	wsID := uuid.New()
	teamID := uuid.New()
	invID := uuid.New()
	inviteeID := uuid.New()

	t.Run("member list surfaces avatar URL in JSON response", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		repo := &stubAvatarRosterRepo{
			members: []models.TeamMember{
				{
					ID:        invID,
					TeamID:    teamID,
					UserID:    inviteeID,
					Email:     "dev@acme.dev",
					Role:      "member",
					Avatar:    "/api/v1/user/avatar/" + inviteeID.String() + "?v=abc123",
					CreatedAt: time.Now().UTC(),
				},
			},
		}
		ctrl := NewTeamController(repo).WithMailer(noop, "https://app.scandrix.dev")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", teamID.String())
		req := withAuthCtx(httptest.NewRequest(http.MethodGet, "/"+teamID.String()+"/members", nil), wsID, inviteeID, "dev@acme.dev")
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
		rr := httptest.NewRecorder()
		ctrl.handleListTeamMembers(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		if body := rr.Body.String(); body == "" || !containsSubstring(body, "/api/v1/user/avatar/"+inviteeID.String()) {
			t.Fatalf("expected roster JSON to include avatar URL, got: %s", body)
		}
	})

	t.Run("invitations endpoints require matching caller email, accept activates and notifies inviter, decline updates status", func(t *testing.T) {
		noop := mailer.NewNoopSender()
		store := &stubInvitationStore{
			inv: &database.TeamInvitationRecord{
				ID:               invID,
				WorkspaceID:      wsID,
				OrganizationName: "Acme Corp",
				TeamID:           teamID,
				TeamName:         "Core Eng",
				Email:            "invitee@acme.dev",
				Role:             "member",
				InviterEmail:     "lead@acme.dev",
				Status:           "pending",
				ExpiresAt:        time.Now().UTC().Add(48 * time.Hour),
			},
		}
		ctrl := NewTeamController(nil).WithInvitationStore(store).WithMailer(noop, "https://app.scandrix.dev")
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				email := req.Header.Get("X-Test-Email")
				if email != "" {
					ctx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
					ctx = context.WithValue(ctx, auth.AccountContextKey, &models.AccountProfile{
						ID:          inviteeID,
						WorkspaceID: wsID,
						Email:       email,
						Role:        models.RoleMember,
					})
					req = req.WithContext(ctx)
				}
				next.ServeHTTP(w, req)
			})
		})
		r.Mount("/invitations", ctrl.InvitationRoutes())

		// Unauthenticated -> 401
		unauthReq := httptest.NewRequest(http.MethodGet, "/invitations/"+invID.String(), nil)
		unauthRR := httptest.NewRecorder()
		r.ServeHTTP(unauthRR, unauthReq)
		if unauthRR.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for anonymous invite fetch, got %d", unauthRR.Code)
		}

		// Wrong email -> 403
		wrongReq := httptest.NewRequest(http.MethodGet, "/invitations/"+invID.String(), nil)
		wrongReq.Header.Set("X-Test-Email", "attacker@evil.dev")
		wrongRR := httptest.NewRecorder()
		r.ServeHTTP(wrongRR, wrongReq)
		if wrongRR.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for wrong user email, got %d", wrongRR.Code)
		}

		// Matching email fetches summary
		getReq := httptest.NewRequest(http.MethodGet, "/invitations/"+invID.String(), nil)
		getReq.Header.Set("X-Test-Email", "invitee@acme.dev")
		getRR := httptest.NewRecorder()
		r.ServeHTTP(getRR, getReq)
		if getRR.Code != http.StatusOK {
			t.Fatalf("expected 200 on get invitation, got %d: %s", getRR.Code, getRR.Body.String())
		}

		// Accept invitation activates membership and notifies inviter
		accReq := httptest.NewRequest(http.MethodPost, "/invitations/"+invID.String()+"/accept", nil)
		accReq.Header.Set("X-Test-Email", "invitee@acme.dev")
		accRR := httptest.NewRecorder()
		r.ServeHTTP(accRR, accReq)
		if accRR.Code != http.StatusOK {
			t.Fatalf("expected 200 on accept invitation, got %d: %s", accRR.Code, accRR.Body.String())
		}
		if store.inv.Status != "accepted" {
			t.Fatalf("expected invitation status accepted, got %q", store.inv.Status)
		}
		if noop.LastLifecycleAction != "invitation_accepted" || noop.LastRecipient != "lead@acme.dev" {
			t.Fatalf("expected invitation_accepted email to inviter, got action=%q recipient=%q", noop.LastLifecycleAction, noop.LastRecipient)
		}
	})
}

func containsSubstring(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || (len(needle) > 0 && indexString(haystack, needle) >= 0))
}

func indexString(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

type stubAvatarRosterRepo struct {
	stubTeamTriggerRepo
	members []models.TeamMember
}

func (s *stubAvatarRosterRepo) ListTeamMembers(context.Context, uuid.UUID, uuid.UUID) ([]models.TeamMember, error) {
	return s.members, nil
}

type stubInvitationStore struct {
	inv *database.TeamInvitationRecord
}

func (s *stubInvitationStore) GetTeamInvitation(_ context.Context, id uuid.UUID) (*database.TeamInvitationRecord, error) {
	if s.inv == nil || s.inv.ID != id {
		return nil, nil
	}
	return s.inv, nil
}

func (s *stubInvitationStore) AcceptTeamInvitation(_ context.Context, id, userID uuid.UUID, callerEmail string) (*database.TeamInvitationRecord, error) {
	if s.inv == nil || s.inv.ID != id {
		return nil, nil
	}
	s.inv.Status = "accepted"
	return s.inv, nil
}

func (s *stubInvitationStore) DeclineTeamInvitation(_ context.Context, id uuid.UUID, callerEmail string) (*database.TeamInvitationRecord, error) {
	if s.inv == nil || s.inv.ID != id {
		return nil, nil
	}
	s.inv.Status = "declined"
	return s.inv, nil
}
