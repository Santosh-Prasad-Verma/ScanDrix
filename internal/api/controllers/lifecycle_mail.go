package controllers

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

type workspaceOwnerLookup interface {
	GetWorkspaceOwner(ctx context.Context, wsID uuid.UUID) (email, displayName string, err error)
}

type workspaceRecordLookup interface {
	GetWorkspaceByID(ctx context.Context, id uuid.UUID) (*models.Workspace, error)
}

type userByIDLookup interface {
	GetUserByID(ctx context.Context, userUUID uuid.UUID) (*database.UserRecord, error)
}

type teamMembersLister interface {
	ListTeamMembers(ctx context.Context, wsID, teamID uuid.UUID) ([]models.TeamMember, error)
}

func resolveWorkspaceOwnerAndName(ctx context.Context, lookup any, wsID uuid.UUID) (ownerEmail, ownerName, orgName string) {
	orgName = "your workspace"
	if lookup == nil || wsID == uuid.Nil {
		return "", "", orgName
	}
	if wsLookup, ok := lookup.(workspaceRecordLookup); ok {
		if ws, err := wsLookup.GetWorkspaceByID(ctx, wsID); err == nil && ws != nil && strings.TrimSpace(ws.Name) != "" {
			orgName = strings.TrimSpace(ws.Name)
		}
	}
	if ownerLookup, ok := lookup.(workspaceOwnerLookup); ok {
		if email, name, err := ownerLookup.GetWorkspaceOwner(ctx, wsID); err == nil {
			ownerEmail = strings.TrimSpace(email)
			ownerName = strings.TrimSpace(name)
		}
	}
	return ownerEmail, ownerName, orgName
}

func emailLocalPart(email string) string {
	trimmed := strings.TrimSpace(email)
	if at := strings.Index(trimmed, "@"); at > 0 {
		return trimmed[:at]
	}
	return trimmed
}

func resolveMemberEmailAndName(ctx context.Context, lookup any, wsID, teamID, userID uuid.UUID) (email, name string) {
	if lookup == nil || userID == uuid.Nil {
		return "", ""
	}
	if uLookup, ok := lookup.(userByIDLookup); ok {
		if rec, err := uLookup.GetUserByID(ctx, userID); err == nil && rec != nil {
			if strings.TrimSpace(rec.Email) != "" {
				em := strings.TrimSpace(rec.Email)
				return em, emailLocalPart(em)
			}
		}
	}
	if tmLookup, ok := lookup.(teamMembersLister); ok && wsID != uuid.Nil && teamID != uuid.Nil {
		if members, err := tmLookup.ListTeamMembers(ctx, wsID, teamID); err == nil {
			for _, m := range members {
				if m.UserID == userID || m.ID == userID {
					em := strings.TrimSpace(m.Email)
					return em, emailLocalPart(em)
				}
			}
		}
	}
	return "", ""
}

func actorEmailFromContext(ctx context.Context) string {
	if p, ok := auth.AccountProfileFromContext(ctx); ok && p != nil {
		return strings.TrimSpace(p.Email)
	}
	return ""
}

func sanitizeUserAgentHeader(r *http.Request) string {
	if r == nil {
		return ""
	}
	ua := strings.Map(func(c rune) rune {
		if c < 32 || c == 127 {
			return ' '
		}
		return c
	}, r.UserAgent())
	ua = strings.TrimSpace(ua)
	if len(ua) > 120 {
		ua = ua[:120]
	}
	return ua
}

func normalizeMailBaseURL(baseURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return "https://app.scandrix.dev"
	}
	return trimmed
}
