// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/database"
	memberdomain "github.com/scandrix/backend/internal/organization/domain/teammembers"
)

func hashMemberEmail(email string) string {
	sum := sha256.Sum256([]byte(auth.CanonicalizeEmail(email)))
	return hex.EncodeToString(sum[:])
}

// UserOrganizationChecker checks whether a user with given email belongs to a different organization.
type UserOrganizationChecker interface {
	CheckUserInOtherOrganization(ctx context.Context, email string, wsID uuid.UUID) (bool, *uuid.UUID, error)
}

// WorkspaceNameLookup resolves a workspace display name for email templates.
type WorkspaceNameLookup func(ctx context.Context, wsID uuid.UUID) string

// TeamMembersService implements memberdomain.ITeamMembersService for enterprise team member management.
type TeamMembersService struct {
	repo            memberdomain.ITeamMembersRepository
	userChecker     UserOrganizationChecker
	emailSender     mailer.EmailSender
	appBaseURL      string
	workspaceLookup WorkspaceNameLookup
}

// NewTeamMembersService creates a new TeamMembersService.
func NewTeamMembersService(repo memberdomain.ITeamMembersRepository) *TeamMembersService {
	return &TeamMembersService{repo: repo}
}

// WithUserChecker attaches cross-organization conflict validation.
func (s *TeamMembersService) WithUserChecker(checker UserOrganizationChecker) *TeamMembersService {
	s.userChecker = checker
	return s
}

// WithMailer configures invitation email delivery when adding new team members.
func (s *TeamMembersService) WithMailer(sender mailer.EmailSender, appBaseURL string, wsLookup WorkspaceNameLookup) *TeamMembersService {
	s.emailSender = sender
	s.appBaseURL = strings.TrimRight(strings.TrimSpace(appBaseURL), "/")
	s.workspaceLookup = wsLookup
	return s
}

func (s *TeamMembersService) Find(ctx context.Context, filter memberdomain.TeamMemberFilter) ([]*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.Find(ctx, filter)
}

func (s *TeamMembersService) FindOne(ctx context.Context, filter memberdomain.TeamMemberFilter) (*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindOne(ctx, filter)
}

func (s *TeamMembersService) FindByID(ctx context.Context, wsID, id uuid.UUID) (*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindByID(ctx, wsID, id)
}

func (s *TeamMembersService) FindManyByWorkspaceID(ctx context.Context, wsID uuid.UUID) ([]*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindManyByWorkspaceID(ctx, wsID)
}

func (s *TeamMembersService) FindManyByUserID(ctx context.Context, wsID, userID uuid.UUID) ([]*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindManyByUserID(ctx, wsID, userID)
}

func (s *TeamMembersService) FindMembersByCommunicationID(ctx context.Context, wsID uuid.UUID, communicationID string) ([]*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindMembersByCommunicationID(ctx, wsID, communicationID)
}

func (s *TeamMembersService) CountByUser(ctx context.Context, wsID, userID uuid.UUID, teamMemberStatus *bool) (int, error) {
	if s.repo == nil {
		return 0, errors.New("repository uninitialized")
	}
	return s.repo.CountByUser(ctx, wsID, userID, teamMemberStatus)
}

func (s *TeamMembersService) CountTeamMembers(ctx context.Context, wsID, teamID uuid.UUID) (int, error) {
	if s.repo == nil {
		return 0, errors.New("repository uninitialized")
	}
	return s.repo.CountTeamMembers(ctx, wsID, teamID)
}

func (s *TeamMembersService) FindManyByOrganizationID(ctx context.Context, wsID uuid.UUID, teamStatus []string) ([]*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.FindManyByOrganizationID(ctx, wsID, teamStatus)
}

func (s *TeamMembersService) Create(ctx context.Context, entity *memberdomain.TeamMemberEntity) (*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.Create(ctx, entity)
}

func (s *TeamMembersService) Update(ctx context.Context, filter memberdomain.TeamMemberFilter, data *memberdomain.TeamMemberEntity) (*memberdomain.TeamMemberEntity, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}
	return s.repo.Update(ctx, filter, data)
}

func (s *TeamMembersService) Delete(ctx context.Context, wsID, teamID, userID uuid.UUID) error {
	if s.repo == nil {
		return errors.New("repository uninitialized")
	}
	return s.repo.Delete(ctx, wsID, teamID, userID)
}

func (s *TeamMembersService) DeleteMembers(ctx context.Context, wsID uuid.UUID, memberUUIDs []uuid.UUID) error {
	if s.repo == nil {
		return errors.New("repository uninitialized")
	}
	return s.repo.DeleteMembers(ctx, wsID, memberUUIDs)
}

// FindTeamMembersFormatted produces formatted MemberItem list.
func (s *TeamMembersService) FindTeamMembersFormatted(ctx context.Context, wsID, teamID uuid.UUID, teamMembersStatus *bool) ([]memberdomain.MemberItem, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}

	filter := memberdomain.TeamMemberFilter{
		WorkspaceID: &wsID,
		Status:      teamMembersStatus,
	}
	if teamID != uuid.Nil {
		filter.TeamID = &teamID
	}

	entities, err := s.repo.Find(ctx, filter)
	if err != nil {
		return nil, err
	}

	formatted := make([]memberdomain.MemberItem, 0, len(entities))
	for _, m := range entities {
		item := memberdomain.MemberItem{
			UUID:              &m.UUID,
			Active:            m.Status,
			CommunicationID:   m.CommunicationID,
			TeamRole:          m.Role,
			Role:              string(m.Role),
			Avatar:            m.Avatar,
			Name:              m.Name,
			Communication:     m.Communication,
			CodeManagement:    m.CodeManagement,
			ProjectManagement: m.ProjectManagement,
			Email:             m.Email,
			UserID:            &m.UserID,
			UserExists:        m.UserID != uuid.Nil,
			UserStatus:        "ACTIVE",
		}
		formatted = append(formatted, item)
	}

	return formatted, nil
}

// UpdateOrCreateMembers implements bulk upsert and onboarding.
func (s *TeamMembersService) UpdateOrCreateMembers(ctx context.Context, wsID, teamID uuid.UUID, members []memberdomain.MemberItem, inviterEmail string) (*memberdomain.UpdateOrCreateMembersResponse, error) {
	if s.repo == nil {
		return nil, errors.New("repository uninitialized")
	}

	results := make([]memberdomain.InviteResult, 0, len(members))

	// Fetch existing members in this workspace to resolve user IDs and prevent duplicates
	orgMembers, _ := s.repo.FindManyByWorkspaceID(ctx, wsID)
	orgMemberEmailMap := make(map[string]*memberdomain.TeamMemberEntity)
	for _, om := range orgMembers {
		emailKey := auth.CanonicalizeEmail(om.Email)
		if emailKey != "" {
			orgMemberEmailMap[emailKey] = om
		}
	}

	seatQuotaHit := false
	for _, member := range members {
		trimmedRaw := strings.TrimSpace(member.Email)
		if trimmedRaw == "" {
			continue
		}
		email := trimmedRaw
		if _, cleanEmail, err := auth.ValidateEmailSyntax(trimmedRaw); err == nil {
			email = cleanEmail
		}
		emailKey := auth.CanonicalizeEmail(email)

		// Check if user is already registered in another organization
		if s.userChecker != nil {
			inOther, otherUserID, _ := s.userChecker.CheckUserInOtherOrganization(ctx, email, wsID)
			if inOther {
				results = append(results, memberdomain.InviteResult{
					Email:   email,
					Status:  memberdomain.StatusUserAlreadyRegisteredInOtherOrg,
					UUID:    otherUserID,
					Message: "User already registered in another organization",
				})
				continue
			}
		}

		// Check if user already exists in this team
		existingTeamMember, _ := s.repo.FindOne(ctx, memberdomain.TeamMemberFilter{
			WorkspaceID: &wsID,
			TeamID:      &teamID,
			Email:       &email,
		})

		var userID uuid.UUID
		if member.UserID != nil && *member.UserID != uuid.Nil {
			userID = *member.UserID
		} else if existingTeamMember != nil && existingTeamMember.UserID != uuid.Nil {
			userID = existingTeamMember.UserID
		} else if orgMatch, exists := orgMemberEmailMap[emailKey]; exists && orgMatch.UserID != uuid.Nil {
			userID = orgMatch.UserID
		} else {
			userID = uuid.New()
		}

		name := member.Name
		if name == "" {
			name = strings.Split(email, "@")[0]
		}

		teamRole := member.TeamRole
		if teamRole == "" {
			teamRole = memberdomain.RoleMember
		}

		if existingTeamMember != nil {
			wasInactive := !existingTeamMember.Status
			// Update existing membership
			existingTeamMember.Name = name
			existingTeamMember.Status = member.Active
			existingTeamMember.Role = teamRole
			if member.Avatar != "" {
				existingTeamMember.Avatar = member.Avatar
			}
			if member.CommunicationID != "" {
				existingTeamMember.CommunicationID = member.CommunicationID
			}
			if member.Communication != nil {
				existingTeamMember.Communication = member.Communication
			}
			if member.CodeManagement != nil {
				existingTeamMember.CodeManagement = member.CodeManagement
			}
			if member.ProjectManagement != nil {
				existingTeamMember.ProjectManagement = member.ProjectManagement
			}

			updated, err := s.repo.Create(ctx, existingTeamMember)
			if err != nil {
				if errors.Is(err, database.ErrSeatQuotaExceeded) {
					seatQuotaHit = true
				}
				slog.Error("TeamMembersService: failed updating team member", "workspace_id", wsID, "team_id", teamID, "email_hash", hashMemberEmail(email), "error", err)
				results = append(results, memberdomain.InviteResult{
					Email:   email,
					Status:  memberdomain.StatusError,
					Message: err.Error(),
				})
			} else {
				msg := "Team member updated successfully"
				if wasInactive {
					if mailMsg, sent := s.dispatchInviteEmail(ctx, wsID, updated.UUID, email, teamRole, inviterEmail); !sent && mailMsg != "" {
						msg = mailMsg
					}
				}
				results = append(results, memberdomain.InviteResult{
					Email:   email,
					Status:  memberdomain.StatusAlreadyMember,
					UUID:    &existingTeamMember.UUID,
					Message: msg,
				})
			}
		} else {
			// Create new membership
			newMember := memberdomain.NewTeamMemberEntity(wsID, teamID, userID, email, name, teamRole)
			newMember.Status = member.Active
			newMember.Avatar = member.Avatar
			newMember.CommunicationID = member.CommunicationID
			newMember.Communication = member.Communication
			newMember.CodeManagement = member.CodeManagement
			newMember.ProjectManagement = member.ProjectManagement

			created, err := s.repo.Create(ctx, newMember)
			if err != nil {
				if errors.Is(err, database.ErrSeatQuotaExceeded) {
					seatQuotaHit = true
				}
				slog.Error("TeamMembersService: failed creating team member", "workspace_id", wsID, "team_id", teamID, "email_hash", hashMemberEmail(email), "error", err)
				results = append(results, memberdomain.InviteResult{
					Email:   email,
					Status:  memberdomain.StatusError,
					Message: err.Error(),
				})
			} else {
				msg := "Invite sent successfully"
				if mailMsg, sent := s.dispatchInviteEmail(ctx, wsID, created.UUID, email, teamRole, inviterEmail); !sent && mailMsg != "" {
					msg = mailMsg
				}
				results = append(results, memberdomain.InviteResult{
					Email:   email,
					Status:  memberdomain.StatusInviteSent,
					UUID:    &created.UUID,
					Message: msg,
				})
			}
		}
	}

	if seatQuotaHit {
		anyOK := false
		for _, r := range results {
			if r.Status != memberdomain.StatusError {
				anyOK = true
				break
			}
		}
		if !anyOK {
			return &memberdomain.UpdateOrCreateMembersResponse{
				Success: false,
				Results: results,
			}, database.ErrSeatQuotaExceeded
		}
	}

	return &memberdomain.UpdateOrCreateMembersResponse{
		Success: true,
		Results: results,
	}, nil
}

func (s *TeamMembersService) dispatchInviteEmail(ctx context.Context, wsID, memberID uuid.UUID, email string, teamRole memberdomain.TeamMemberRole, inviterEmail string) (string, bool) {
	if s.emailSender == nil {
		slog.Warn("Team member added without emailSender configured; skipping invitation email", "recipient", email, "workspace_id", wsID)
		return "", false
	}
	orgName := "your ScanDrix workspace"
	if s.workspaceLookup != nil {
		if looked := strings.TrimSpace(s.workspaceLookup(ctx, wsID)); looked != "" {
			orgName = looked
		}
	}
	inviter := strings.TrimSpace(inviterEmail)
	if inviter == "" {
		inviter = "A workspace administrator"
	}
	baseURL := s.appBaseURL
	if baseURL == "" {
		baseURL = "https://app.scandrix.dev"
	}
	inviteURL := baseURL + "/invite/" + memberID.String()
	if mailErr := s.emailSender.SendTeamInviteEmail(ctx, email, inviter, orgName, string(teamRole), inviteURL); mailErr != nil {
		slog.Warn("Team member added but invitation email delivery failed", "recipient", email, "workspace_id", wsID, "error", mailErr)
		return "Member added to team, but invitation email failed to send — check mailer configuration", false
	}
	return "", true
}

// InviteMembers processes invitations, creating or updating membership profiles.
func (s *TeamMembersService) InviteMembers(ctx context.Context, wsID, teamID uuid.UUID, invites []memberdomain.MemberInvitation, inviterEmail string) ([]memberdomain.InviteResult, error) {
	members := make([]memberdomain.MemberItem, 0, len(invites))
	for _, inv := range invites {
		members = append(members, memberdomain.MemberItem{
			Email:    inv.Email,
			TeamRole: inv.Role,
			Active:   true,
		})
	}

	resp, err := s.UpdateOrCreateMembers(ctx, wsID, teamID, members, inviterEmail)
	if err != nil {
		return nil, err
	}
	return resp.Results, nil
}
