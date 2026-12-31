package database

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdmail "net/mail"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrSoleOwnerHasMembers is returned when the sole owner of a workspace with
// other active members requests GDPR account erasure without first transferring
// ownership or removing those members.
var ErrSoleOwnerHasMembers = errors.New("cannot delete account while sole owner of a workspace with active members; transfer ownership or remove members first")

// GDPRUserAccountExport holds portable account data for GDPR Article 20 export.
// Secrets such as password hashes, TOTP seeds, and backup codes are excluded.
type GDPRUserAccountExport struct {
	UUID                   uuid.UUID  `json:"uuid"`
	Email                  string     `json:"email"`
	DisplayName            string     `json:"displayName,omitempty"`
	AvatarURL              string     `json:"avatarUrl,omitempty"`
	Role                   string     `json:"role"`
	Status                 string     `json:"status"`
	OrganizationID         *uuid.UUID `json:"organizationId,omitempty"`
	MarketingOptIn         bool       `json:"marketingOptIn"`
	MarketingOptInAt       *time.Time `json:"marketingOptInAt,omitempty"`
	AnalyticsConsent       bool       `json:"analyticsConsent"`
	AnalyticsConsentAt     *time.Time `json:"analyticsConsentAt,omitempty"`
	ConsentNoticeVersion   string     `json:"consentNoticeVersion,omitempty"`
	ConsentWithdrawnAt     *time.Time `json:"consentWithdrawnAt,omitempty"`
	DPDPNomineeName        string     `json:"dpdpNomineeName,omitempty"`
	DPDPNomineeEmail       string     `json:"dpdpNomineeEmail,omitempty"`
	DPDPNomineeUpdatedAt   *time.Time `json:"dpdpNomineeUpdatedAt,omitempty"`
	UnsubscribedCategories []string   `json:"unsubscribedEmailCategories"`
	CreatedAt              time.Time  `json:"createdAt"`
	UpdatedAt              time.Time  `json:"updatedAt"`
}

// GDPRWorkspaceExport summarizes the caller's associated workspace metadata.
type GDPRWorkspaceExport struct {
	ID        uuid.UUID `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

// GDPRTeamMembershipExport represents team membership rows belonging to the user.
type GDPRTeamMembershipExport struct {
	ID        uuid.UUID `json:"id"`
	TeamID    uuid.UUID `json:"teamId"`
	Role      string    `json:"role"`
	Email     string    `json:"email"`
	Name      string    `json:"name,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// GDPROnboardingSurveyExport holds onboarding survey responses submitted by the user.
type GDPROnboardingSurveyExport struct {
	ID          uuid.UUID       `json:"id"`
	WorkspaceID uuid.UUID       `json:"workspaceId"`
	Survey      json.RawMessage `json:"survey"`
	CreatedAt   time.Time       `json:"createdAt"`
	UpdatedAt   time.Time       `json:"updatedAt"`
}

// GDPRReferralExport holds referral invitations initiated by the user.
type GDPRReferralExport struct {
	ID           uuid.UUID  `json:"id"`
	WorkspaceID  *uuid.UUID `json:"workspaceId,omitempty"`
	ReferralCode string     `json:"referralCode"`
	InviteeEmail string     `json:"inviteeEmail"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"createdAt"`
}

// GDPRAuditLogExport contains recent workspace audit trail entries performed by the user.
type GDPRAuditLogExport struct {
	ID         uuid.UUID       `json:"id"`
	Action     string          `json:"action"`
	TargetType string          `json:"targetType,omitempty"`
	TargetID   string          `json:"targetId,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
	CreatedAt  time.Time       `json:"createdAt"`
}

// GDPRPrivacyGrievanceExport summarizes DPDP/GDPR privacy grievances filed by the user.
type GDPRPrivacyGrievanceExport struct {
	ID              uuid.UUID `json:"id"`
	Category        string    `json:"category"`
	Jurisdiction    string    `json:"jurisdiction"`
	Subject         string    `json:"subject"`
	Description     string    `json:"description"`
	Status          string    `json:"status"`
	AckDueAt        time.Time `json:"ackDueAt"`
	ResolutionDueAt time.Time `json:"resolutionDueAt"`
	CreatedAt       time.Time `json:"createdAt"`
}

// GDPRUserExport is the full machine-readable personal data export payload.
type GDPRUserExport struct {
	ExportedAt        time.Time                    `json:"exportedAt"`
	User              GDPRUserAccountExport        `json:"user"`
	Workspace         *GDPRWorkspaceExport         `json:"workspace,omitempty"`
	TeamMemberships   []GDPRTeamMembershipExport   `json:"teamMemberships"`
	OnboardingSurveys []GDPROnboardingSurveyExport `json:"onboardingSurveys"`
	Referrals         []GDPRReferralExport         `json:"referrals"`
	AuditLogs         []GDPRAuditLogExport         `json:"auditLogs"`
	PrivacyGrievances []GDPRPrivacyGrievanceExport `json:"privacyGrievances"`
}

// UserPrivacyPreferences captures granular DPDP Act & GDPR consent toggles plus DPDP Section 14 nominee metadata.
type UserPrivacyPreferences struct {
	MarketingOptIn         bool       `json:"marketingOptIn"`
	MarketingOptInAt       *time.Time `json:"marketingOptInAt,omitempty"`
	AnalyticsConsent       bool       `json:"analyticsConsent"`
	AnalyticsConsentAt     *time.Time `json:"analyticsConsentAt,omitempty"`
	ConsentNoticeVersion   string     `json:"consentNoticeVersion"`
	ConsentWithdrawnAt     *time.Time `json:"consentWithdrawnAt,omitempty"`
	UnsubscribedCategories []string   `json:"unsubscribedEmailCategories"`
	DPDPNomineeName        string     `json:"dpdpNomineeName"`
	DPDPNomineeEmail       string     `json:"dpdpNomineeEmail"`
	DPDPNomineeUpdatedAt   *time.Time `json:"dpdpNomineeUpdatedAt,omitempty"`
}

// UserPrivacyPreferencesUpdate carries validated updates to itemized DPDP/GDPR consent choices.
type UserPrivacyPreferencesUpdate struct {
	MarketingOptIn       *bool   `json:"marketingOptIn"`
	AnalyticsConsent     *bool   `json:"analyticsConsent"`
	ConsentNoticeVersion string  `json:"consentNoticeVersion"`
	DPDPNomineeName      *string `json:"dpdpNomineeName"`
	DPDPNomineeEmail     *string `json:"dpdpNomineeEmail"`
	WithdrawAll          bool    `json:"withdrawAll"`
}

// PrivacyGrievance represents a persisted DPDP Section 13 / GDPR privacy grievance ticket.
type PrivacyGrievance struct {
	ID              uuid.UUID `json:"id"`
	WorkspaceID     uuid.UUID `json:"workspaceId"`
	UserID          uuid.UUID `json:"userId"`
	ReporterEmail   string    `json:"reporterEmail"`
	Category        string    `json:"category"`
	Jurisdiction    string    `json:"jurisdiction"`
	Subject         string    `json:"subject"`
	Description     string    `json:"description"`
	Status          string    `json:"status"`
	AckDueAt        time.Time `json:"ackDueAt"`
	ResolutionDueAt time.Time `json:"resolutionDueAt"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

// PrivacyGrievanceInput validates inbound DPDP/GDPR grievance submissions.
type PrivacyGrievanceInput struct {
	Category     string `json:"category"`
	Jurisdiction string `json:"jurisdiction"`
	Subject      string `json:"subject"`
	Description  string `json:"description"`
}

// SetUserMarketingPreference persists explicit GDPR marketing consent and keeps
// the "marketing" category in email_unsubscribed_categories synchronized.
func (r *Repository) SetUserMarketingPreference(ctx context.Context, userID uuid.UUID, optedIn bool) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return errors.New("user ID is required")
	}

	var err error
	if optedIn {
		_, err = r.execSystem(ctx, `
			UPDATE users
			SET marketing_opt_in = TRUE,
			    marketing_opt_in_at = COALESCE(marketing_opt_in_at, NOW()),
			    email_unsubscribed_categories = COALESCE(email_unsubscribed_categories, '[]'::jsonb) - 'marketing',
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID)
	} else {
		_, err = r.execSystem(ctx, `
			UPDATE users
			SET marketing_opt_in = FALSE,
			    marketing_opt_in_at = NULL,
			    email_unsubscribed_categories = CASE
			        WHEN COALESCE(email_unsubscribed_categories, '[]'::jsonb) ? 'marketing' THEN COALESCE(email_unsubscribed_categories, '[]'::jsonb)
			        ELSE COALESCE(email_unsubscribed_categories, '[]'::jsonb) || to_jsonb('marketing'::text)
			    END,
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID)
	}
	return err
}

// ExportUserGDPRData compiles personal account data held for userID for portability export.
func (r *Repository) ExportUserGDPRData(ctx context.Context, userID, wsID uuid.UUID) (*GDPRUserExport, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return nil, errors.New("user ID is required")
	}

	out := &GDPRUserExport{
		ExportedAt:        time.Now().UTC(),
		TeamMemberships:   []GDPRTeamMembershipExport{},
		OnboardingSurveys: []GDPROnboardingSurveyExport{},
		Referrals:         []GDPRReferralExport{},
		AuditLogs:         []GDPRAuditLogExport{},
		PrivacyGrievances: []GDPRPrivacyGrievanceExport{},
	}

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var unsubRaw []byte
		var orgIDPtr *uuid.UUID
		var displayName, avatarURL *string
		err := tx.QueryRow(ctx, `
			SELECT uuid, email, role::text, status::text, organization_id,
			       display_name, avatar_url,
			       COALESCE(marketing_opt_in, FALSE), marketing_opt_in_at,
			       COALESCE(email_unsubscribed_categories, '[]'::jsonb),
			       "createdAt", "updatedAt"
			FROM users
			WHERE uuid = $1
			LIMIT 1;
		`, userID).Scan(
			&out.User.UUID,
			&out.User.Email,
			&out.User.Role,
			&out.User.Status,
			&orgIDPtr,
			&displayName,
			&avatarURL,
			&out.User.MarketingOptIn,
			&out.User.MarketingOptInAt,
			&unsubRaw,
			&out.User.CreatedAt,
			&out.User.UpdatedAt,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUserNotFoundInWorkspace
			}
			return err
		}
		out.User.OrganizationID = orgIDPtr
		if displayName != nil {
			out.User.DisplayName = *displayName
		}
		if avatarURL != nil {
			out.User.AvatarURL = *avatarURL
		}
		if len(unsubRaw) > 0 {
			_ = json.Unmarshal(unsubRaw, &out.User.UnsubscribedCategories)
		}
		if out.User.UnsubscribedCategories == nil {
			out.User.UnsubscribedCategories = []string{}
		}

		effectiveWS := wsID
		if effectiveWS == uuid.Nil && orgIDPtr != nil {
			effectiveWS = *orgIDPtr
		}
		if effectiveWS != uuid.Nil {
			var ws GDPRWorkspaceExport
			wsErr := tx.QueryRow(ctx, `
				SELECT id, slug, name, status, created_at
				FROM workspaces
				WHERE id = $1
				LIMIT 1;
			`, effectiveWS).Scan(&ws.ID, &ws.Slug, &ws.Name, &ws.Status, &ws.CreatedAt)
			if wsErr == nil {
				out.Workspace = &ws
			} else if !errors.Is(wsErr, pgx.ErrNoRows) {
				return wsErr
			}
		}

		teamRows, err := tx.Query(ctx, `
			SELECT id, team_id, role, email, COALESCE(name, ''), created_at
			FROM team_members
			WHERE user_id = $1
			ORDER BY created_at DESC;
		`, userID)
		if err != nil {
			return err
		}
		for teamRows.Next() {
			var m GDPRTeamMembershipExport
			if scanErr := teamRows.Scan(&m.ID, &m.TeamID, &m.Role, &m.Email, &m.Name, &m.CreatedAt); scanErr != nil {
				teamRows.Close()
				return scanErr
			}
			out.TeamMemberships = append(out.TeamMemberships, m)
		}
		teamRows.Close()

		surveyRows, err := tx.Query(ctx, `
			SELECT id, workspace_id, survey_json, created_at, updated_at
			FROM onboarding_surveys
			WHERE user_id = $1
			ORDER BY updated_at DESC;
		`, userID)
		if err != nil {
			return err
		}
		for surveyRows.Next() {
			var s GDPROnboardingSurveyExport
			var raw []byte
			if scanErr := surveyRows.Scan(&s.ID, &s.WorkspaceID, &raw, &s.CreatedAt, &s.UpdatedAt); scanErr != nil {
				surveyRows.Close()
				return scanErr
			}
			s.Survey = json.RawMessage(raw)
			out.OnboardingSurveys = append(out.OnboardingSurveys, s)
		}
		surveyRows.Close()

		refRows, err := tx.Query(ctx, `
			SELECT id, workspace_id, referral_code, invitee_email, status, created_at
			FROM user_referrals
			WHERE referrer_user_id = $1
			ORDER BY created_at DESC;
		`, userID)
		if err != nil {
			return err
		}
		for refRows.Next() {
			var ref GDPRReferralExport
			if scanErr := refRows.Scan(&ref.ID, &ref.WorkspaceID, &ref.ReferralCode, &ref.InviteeEmail, &ref.Status, &ref.CreatedAt); scanErr != nil {
				refRows.Close()
				return scanErr
			}
			out.Referrals = append(out.Referrals, ref)
		}
		refRows.Close()

		auditRows, err := tx.Query(ctx, `
			SELECT id, action, target_type, target_id, metadata, created_at
			FROM audit_logs
			WHERE actor_id = $1
			ORDER BY created_at DESC
			LIMIT 250;
		`, userID.String())
		if err != nil {
			return err
		}
		for auditRows.Next() {
			var entry GDPRAuditLogExport
			var metaRaw []byte
			if scanErr := auditRows.Scan(&entry.ID, &entry.Action, &entry.TargetType, &entry.TargetID, &metaRaw, &entry.CreatedAt); scanErr != nil {
				auditRows.Close()
				return scanErr
			}
			if len(metaRaw) > 0 {
				entry.Metadata = json.RawMessage(metaRaw)
			}
			out.AuditLogs = append(out.AuditLogs, entry)
		}
		auditRows.Close()

		var hasDPDPCols bool
		if colErr := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'users' AND column_name = 'analytics_consent'
			);
		`).Scan(&hasDPDPCols); colErr == nil && hasDPDPCols {
			var noticeVer, nomName, nomEmail *string
			_ = tx.QueryRow(ctx, `
				SELECT COALESCE(analytics_consent, FALSE), analytics_consent_at,
				       consent_notice_version, consent_withdrawn_at,
				       dpdp_nominee_name, dpdp_nominee_email, dpdp_nominee_updated_at
				FROM users WHERE uuid = $1 LIMIT 1;
			`, userID).Scan(
				&out.User.AnalyticsConsent,
				&out.User.AnalyticsConsentAt,
				&noticeVer,
				&out.User.ConsentWithdrawnAt,
				&nomName,
				&nomEmail,
				&out.User.DPDPNomineeUpdatedAt,
			)
			if noticeVer != nil {
				out.User.ConsentNoticeVersion = *noticeVer
			}
			if nomName != nil {
				out.User.DPDPNomineeName = *nomName
			}
			if nomEmail != nil {
				out.User.DPDPNomineeEmail = *nomEmail
			}
		}

		var hasGrievances bool
		if gErr := tx.QueryRow(ctx, `SELECT to_regclass('public.privacy_grievances') IS NOT NULL`).Scan(&hasGrievances); gErr == nil && hasGrievances {
			gRows, qErr := tx.Query(ctx, `
				SELECT id, category, jurisdiction, subject, description, status, ack_due_at, resolution_due_at, created_at
				FROM public.privacy_grievances
				WHERE user_id = $1
				ORDER BY created_at DESC
				LIMIT 100;
			`, userID)
			if qErr != nil {
				return qErr
			}
			for gRows.Next() {
				var g GDPRPrivacyGrievanceExport
				if scanErr := gRows.Scan(&g.ID, &g.Category, &g.Jurisdiction, &g.Subject, &g.Description, &g.Status, &g.AckDueAt, &g.ResolutionDueAt, &g.CreatedAt); scanErr != nil {
					gRows.Close()
					return scanErr
				}
				out.PrivacyGrievances = append(out.PrivacyGrievances, g)
			}
			gRows.Close()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetUserPrivacyPreferences returns the caller's itemized GDPR/DPDP consent and nominee state.
func (r *Repository) GetUserPrivacyPreferences(ctx context.Context, userID uuid.UUID) (*UserPrivacyPreferences, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return nil, errors.New("user ID is required")
	}
	out := &UserPrivacyPreferences{
		ConsentNoticeVersion:   "2026-12",
		UnsubscribedCategories: []string{},
	}
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var hasDPDPCols bool
		if colErr := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'users' AND column_name = 'analytics_consent'
			);
		`).Scan(&hasDPDPCols); colErr != nil {
			return colErr
		}
		var unsubRaw []byte
		if !hasDPDPCols {
			if err := tx.QueryRow(ctx, `
				SELECT COALESCE(marketing_opt_in, FALSE), marketing_opt_in_at,
				       COALESCE(email_unsubscribed_categories, '[]'::jsonb)
				FROM users WHERE uuid = $1 LIMIT 1;
			`, userID).Scan(&out.MarketingOptIn, &out.MarketingOptInAt, &unsubRaw); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrUserNotFoundInWorkspace
				}
				return err
			}
		} else {
			var noticeVer, nomName, nomEmail *string
			if err := tx.QueryRow(ctx, `
				SELECT COALESCE(marketing_opt_in, FALSE), marketing_opt_in_at,
				       COALESCE(analytics_consent, FALSE), analytics_consent_at,
				       COALESCE(consent_notice_version, '2026-12'), consent_withdrawn_at,
				       COALESCE(dpdp_nominee_name, ''), COALESCE(dpdp_nominee_email, ''), dpdp_nominee_updated_at,
				       COALESCE(email_unsubscribed_categories, '[]'::jsonb)
				FROM users WHERE uuid = $1 LIMIT 1;
			`, userID).Scan(
				&out.MarketingOptIn, &out.MarketingOptInAt,
				&out.AnalyticsConsent, &out.AnalyticsConsentAt,
				&noticeVer, &out.ConsentWithdrawnAt,
				&nomName, &nomEmail, &out.DPDPNomineeUpdatedAt,
				&unsubRaw,
			); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrUserNotFoundInWorkspace
				}
				return err
			}
			if noticeVer != nil && strings.TrimSpace(*noticeVer) != "" {
				out.ConsentNoticeVersion = strings.TrimSpace(*noticeVer)
			}
			if nomName != nil {
				out.DPDPNomineeName = *nomName
			}
			if nomEmail != nil {
				out.DPDPNomineeEmail = *nomEmail
			}
		}
		if len(unsubRaw) > 0 {
			_ = json.Unmarshal(unsubRaw, &out.UnsubscribedCategories)
		}
		if out.UnsubscribedCategories == nil {
			out.UnsubscribedCategories = []string{}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateUserPrivacyPreferences persists granular DPDP/GDPR consent toggles & Section 14 nominee metadata.
func (r *Repository) UpdateUserPrivacyPreferences(ctx context.Context, userID, wsID uuid.UUID, upd UserPrivacyPreferencesUpdate) (*UserPrivacyPreferences, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return nil, errors.New("user ID is required")
	}

	var nomName, nomEmail string
	updateNominee := upd.DPDPNomineeName != nil || upd.DPDPNomineeEmail != nil
	if upd.DPDPNomineeName != nil {
		nomName = strings.TrimSpace(*upd.DPDPNomineeName)
		if len(nomName) > 120 {
			return nil, errors.New("nominee name exceeds 120 characters")
		}
	}
	if upd.DPDPNomineeEmail != nil {
		nomEmail = strings.TrimSpace(*upd.DPDPNomineeEmail)
		if nomEmail != "" {
			parsed, err := stdmail.ParseAddress(nomEmail)
			if err != nil || parsed == nil || !strings.Contains(parsed.Address, "@") {
				return nil, errors.New("invalid DPDP nominee email address")
			}
			nomEmail = strings.ToLower(strings.TrimSpace(parsed.Address))
		}
	}
	if nomName != "" && nomEmail == "" && upd.DPDPNomineeEmail != nil {
		return nil, errors.New("DPDP nominee email is required when designating a nominee")
	}
	noticeVersion := strings.TrimSpace(upd.ConsentNoticeVersion)
	if noticeVersion == "" {
		noticeVersion = "2026-12"
	}

	if upd.WithdrawAll {
		f := false
		upd.MarketingOptIn = &f
		upd.AnalyticsConsent = &f
	}
	if upd.MarketingOptIn != nil {
		if err := r.SetUserMarketingPreference(ctx, userID, *upd.MarketingOptIn); err != nil {
			return nil, err
		}
	}

	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var hasDPDPCols bool
		if colErr := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = current_schema() AND table_name = 'users' AND column_name = 'analytics_consent'
			);
		`).Scan(&hasDPDPCols); colErr != nil {
			return colErr
		}
		if hasDPDPCols {
			if upd.AnalyticsConsent != nil {
				if *upd.AnalyticsConsent {
					if _, err := tx.Exec(ctx, `
						UPDATE users
						SET analytics_consent = TRUE,
						    analytics_consent_at = COALESCE(analytics_consent_at, NOW()),
						    consent_notice_version = $2,
						    consent_withdrawn_at = NULL,
						    "updatedAt" = NOW()
						WHERE uuid = $1;
					`, userID, noticeVersion); err != nil {
						return err
					}
				} else {
					if _, err := tx.Exec(ctx, `
						UPDATE users
						SET analytics_consent = FALSE,
						    analytics_consent_at = NULL,
						    consent_notice_version = $2,
						    consent_withdrawn_at = NOW(),
						    "updatedAt" = NOW()
						WHERE uuid = $1;
					`, userID, noticeVersion); err != nil {
						return err
					}
				}
			} else if upd.MarketingOptIn != nil {
				if *upd.MarketingOptIn {
					_, _ = tx.Exec(ctx, `UPDATE users SET consent_notice_version = $2, consent_withdrawn_at = NULL, "updatedAt" = NOW() WHERE uuid = $1`, userID, noticeVersion)
				} else {
					_, _ = tx.Exec(ctx, `UPDATE users SET consent_notice_version = $2, consent_withdrawn_at = NOW(), "updatedAt" = NOW() WHERE uuid = $1`, userID, noticeVersion)
				}
			}
			if updateNominee {
				var namePtr, emailPtr *string
				if nomName != "" {
					namePtr = &nomName
				}
				if nomEmail != "" {
					emailPtr = &nomEmail
				}
				if _, err := tx.Exec(ctx, `
					UPDATE users
					SET dpdp_nominee_name = $2,
					    dpdp_nominee_email = $3,
					    dpdp_nominee_updated_at = CASE WHEN $2 IS NULL AND $3 IS NULL THEN NULL ELSE NOW() END,
					    "updatedAt" = NOW()
					WHERE uuid = $1;
				`, userID, namePtr, emailPtr); err != nil {
					return err
				}
			}
		}

		if wsID != uuid.Nil {
			metaJSON, _ := json.Marshal(map[string]any{
				"withdrawAll":   upd.WithdrawAll,
				"noticeVersion": noticeVersion,
				"nomineeSet":    nomEmail != "",
			})
			_, _ = tx.Exec(ctx, `
				INSERT INTO audit_logs (workspace_id, actor_id, actor_email, action, target_type, target_id, metadata)
				VALUES ($1, $2, '', 'user.privacy_consent_updated', 'user', $2, $3::jsonb);
			`, wsID, userID.String(), string(metaJSON))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	r.InvalidateUserCache(ctx, userID, "identity")
	return r.GetUserPrivacyPreferences(ctx, userID)
}

// CreatePrivacyGrievance persists an authenticated Data Principal grievance under DPDP Section 13 / GDPR.
func (r *Repository) CreatePrivacyGrievance(ctx context.Context, wsID, userID uuid.UUID, reporterEmail string, in PrivacyGrievanceInput) (*PrivacyGrievance, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || userID == uuid.Nil {
		return nil, errors.New("workspace and user context are required")
	}
	cat := strings.ToLower(strings.TrimSpace(in.Category))
	switch cat {
	case "consent_withdrawal", "access_correction", "erasure", "nomination", "breach_inquiry", "grievance", "other":
	default:
		cat = "grievance"
	}
	jurisdiction := strings.ToUpper(strings.TrimSpace(in.Jurisdiction))
	switch jurisdiction {
	case "DPDP", "GDPR", "CCPA", "GENERAL":
	default:
		jurisdiction = "DPDP"
	}
	subject := strings.TrimSpace(in.Subject)
	desc := strings.TrimSpace(in.Description)
	if subject == "" || desc == "" {
		return nil, errors.New("subject and description are required")
	}
	if len(subject) > 200 {
		return nil, errors.New("subject exceeds 200 characters")
	}
	if len(desc) > 5000 {
		return nil, errors.New("description exceeds 5000 characters")
	}

	var out PrivacyGrievance
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		qErr := tx.QueryRow(ctx, `
			INSERT INTO public.privacy_grievances (
				workspace_id, user_id, reporter_email, category, jurisdiction, subject, description
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING id, workspace_id, user_id, reporter_email, category, jurisdiction, subject, description, status, ack_due_at, resolution_due_at, created_at, updated_at;
		`, wsID, userID, strings.TrimSpace(reporterEmail), cat, jurisdiction, subject, desc).Scan(
			&out.ID, &out.WorkspaceID, &out.UserID, &out.ReporterEmail,
			&out.Category, &out.Jurisdiction, &out.Subject, &out.Description,
			&out.Status, &out.AckDueAt, &out.ResolutionDueAt, &out.CreatedAt, &out.UpdatedAt,
		)
		if qErr != nil {
			return qErr
		}
		metaJSON, _ := json.Marshal(map[string]any{
			"category":     cat,
			"jurisdiction": jurisdiction,
			"grievanceId":  out.ID.String(),
		})
		_, _ = tx.Exec(ctx, `
			INSERT INTO audit_logs (workspace_id, actor_id, actor_email, action, target_type, target_id, metadata)
			VALUES ($1, $2, $3, 'user.privacy_grievance_submitted', 'privacy_grievance', $4, $5::jsonb);
		`, wsID, userID.String(), strings.TrimSpace(reporterEmail), out.ID.String(), string(metaJSON))
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListUserPrivacyGrievances returns grievances filed by userID within their tenant workspace.
func (r *Repository) ListUserPrivacyGrievances(ctx context.Context, wsID, userID uuid.UUID) ([]PrivacyGrievance, error) {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return nil, errors.New("database repository unavailable")
	}
	if wsID == uuid.Nil || userID == uuid.Nil {
		return []PrivacyGrievance{}, nil
	}
	out := []PrivacyGrievance{}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, user_id, reporter_email, category, jurisdiction, subject, description, status, ack_due_at, resolution_due_at, created_at, updated_at
			FROM public.privacy_grievances
			WHERE workspace_id = $1 AND user_id = $2
			ORDER BY created_at DESC
			LIMIT 100;
		`, wsID, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item PrivacyGrievance
			if scanErr := rows.Scan(
				&item.ID, &item.WorkspaceID, &item.UserID, &item.ReporterEmail,
				&item.Category, &item.Jurisdiction, &item.Subject, &item.Description,
				&item.Status, &item.AckDueAt, &item.ResolutionDueAt, &item.CreatedAt, &item.UpdatedAt,
			); scanErr != nil {
				return scanErr
			}
			out = append(out, item)
		}
		return rows.Err()
	})
	return out, err
}

func resolveGDPRPseudonymKey() ([]byte, error) {
	for _, envName := range []string{"GDPR_PSEUDONYM_SECRET", "AUDIT_HMAC_SECRET", "API_JWT_SECRET", "JWT_SECRET"} {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return []byte(v), nil
		}
	}
	appEnv := strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV")))
	if appEnv == "" {
		appEnv = strings.ToLower(strings.TrimSpace(os.Getenv("ENV")))
	}
	if appEnv == "production" || appEnv == "staging" {
		return nil, errors.New("GDPR_PSEUDONYM_SECRET (or JWT_SECRET/AUDIT_HMAC_SECRET) is required in production/staging for deterministic erasure pseudonymization")
	}
	randomKey := make([]byte, 32)
	if _, err := rand.Read(randomKey); err != nil {
		return nil, fmt.Errorf("failed generating GDPR pseudonym salt: %w", err)
	}
	return randomKey, nil
}

func computeGDPRPseudonym(hmacKey []byte, userID uuid.UUID, email string) (pseudoEmail, pseudoHandle string) {
	mac := hmac.New(sha256.New, hmacKey)
	_, _ = mac.Write([]byte(userID.String() + "|" + strings.ToLower(strings.TrimSpace(email))))
	digest := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("erased-%s@redacted.invalid", digest[:24]), fmt.Sprintf("erased-%s", digest[:16])
}

type gdprSystemTxRunner interface {
	ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error
}

// DeleteUserAccountGDPR anonymizes and erases personal data for userID in place
// while preserving referential integrity and workspace audit history.
func (r *Repository) DeleteUserAccountGDPR(ctx context.Context, userID, wsID uuid.UUID) error {
	if r == nil || r.client == nil || r.client.Pool == nil {
		return errors.New("database repository unavailable")
	}
	if err := deleteUserAccountGDPRWithRunner(ctx, r.client, userID, wsID); err != nil {
		return err
	}
	_ = r.RevokeAccessTokensUpTo(ctx, userID, time.Now().Unix())
	r.InvalidateUserCache(ctx, userID, "identity")
	return nil
}

func deleteUserAccountGDPRWithRunner(ctx context.Context, runner gdprSystemTxRunner, userID, wsID uuid.UUID) error {
	if runner == nil {
		return errors.New("database repository unavailable")
	}
	if userID == uuid.Nil {
		return errors.New("user ID is required")
	}

	hmacKey, keyErr := resolveGDPRPseudonymKey()
	if keyErr != nil {
		return keyErr
	}
	unmatchablePassword := fmt.Sprintf("!erased-%s-%s", userID.String(), uuid.New().String())

	return runner.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var existingEmail, displayName, role, status string
		var orgIDPtr *uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT email, COALESCE(display_name, ''), role::text, status::text, organization_id
			FROM users
			WHERE uuid = $1
			FOR UPDATE;
		`, userID).Scan(&existingEmail, &displayName, &role, &status, &orgIDPtr)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUserNotFoundInWorkspace
			}
			return err
		}

		if strings.EqualFold(status, "removed") {
			return nil
		}

		effectiveOrg := wsID
		if effectiveOrg == uuid.Nil && orgIDPtr != nil {
			effectiveOrg = *orgIDPtr
		}

		if strings.EqualFold(role, "owner") && effectiveOrg != uuid.Nil {
			var otherActive, otherOwners int
			if err := tx.QueryRow(ctx, `
				SELECT
					COUNT(*) FILTER (WHERE uuid <> $2 AND status::text IN ('active', 'pending', 'awaiting_approval', 'pending_email')),
					COUNT(*) FILTER (WHERE uuid <> $2 AND role::text = 'owner' AND status::text IN ('active', 'pending', 'awaiting_approval', 'pending_email'))
				FROM users
				WHERE organization_id = $1;
			`, effectiveOrg, userID).Scan(&otherActive, &otherOwners); err != nil {
				return err
			}
			if otherActive > 0 && otherOwners == 0 {
				return ErrSoleOwnerHasMembers
			}
		}

		pseudoEmail, pseudoHandle := computeGDPRPseudonym(hmacKey, userID, existingEmail)

		if _, err := tx.Exec(ctx, `
			UPDATE users
			SET email = $2,
			    canonical_email = $2,
			    password = $3,
			    display_name = 'Deleted User',
			    avatar_url = NULL,
			    status = 'removed',
			    marketing_opt_in = FALSE,
			    marketing_opt_in_at = NULL,
			    email_unsubscribed_categories = '["all"]'::jsonb,
			    mfa_secret = NULL,
			    mfa_enabled = FALSE,
			    mfa_backup_codes = '[]'::jsonb,
			    mfa_enrolled_at = NULL,
			    deleted_at = NOW(),
			    "updatedAt" = NOW()
			WHERE uuid = $1;
		`, userID, pseudoEmail, unmatchablePassword); err != nil {
			return err
		}

		// Scrub historical review/slop author columns BEFORE deleting team_members/account_profiles
		// so users with NULL users.organization_id still have displayName scrubbed across prior workspaces.
		trimmedDisplayName := strings.TrimSpace(displayName)
		if existingEmail != "" || trimmedDisplayName != "" {
			if _, err := tx.Exec(ctx, `
				UPDATE pull_request_reviews
				SET author_username = $2
				WHERE ($1 <> '' AND LOWER(author_username) = LOWER($1))
				   OR (
				       $3 <> ''
				       AND LOWER(author_username) = LOWER($3)
				       AND (
				           ($4 <> '00000000-0000-0000-0000-000000000000'::uuid AND workspace_id = $4)
				           OR workspace_id IN (
				               SELECT t.workspace_id
				               FROM team_members tm
				               JOIN teams t ON t.id = tm.team_id
				               WHERE tm.user_id = $5
				           )
				           OR workspace_id IN (
				               SELECT workspace_id
				               FROM account_profiles
				               WHERE $1 <> '' AND LOWER(email) = LOWER($1)
				           )
				       )
				   );
			`, existingEmail, pseudoHandle, trimmedDisplayName, effectiveOrg, userID); err != nil {
				return err
			}

			if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_pr_slop_assessments", `
				UPDATE public.pr_slop_assessments
				SET author_username = $2
				WHERE ($1 <> '' AND LOWER(author_username) = LOWER($1))
				   OR (
				       $3 <> ''
				       AND LOWER(author_username) = LOWER($3)
				       AND (
				           ($4 <> '00000000-0000-0000-0000-000000000000'::uuid AND workspace_id = $4)
				           OR workspace_id IN (
				               SELECT t.workspace_id
				               FROM team_members tm
				               JOIN teams t ON t.id = tm.team_id
				               WHERE tm.user_id = $5
				           )
				           OR workspace_id IN (
				               SELECT workspace_id
				               FROM account_profiles
				               WHERE $1 <> '' AND LOWER(email) = LOWER($1)
				           )
				       )
				   );
			`, existingEmail, pseudoHandle, trimmedDisplayName, effectiveOrg, userID); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `DELETE FROM "auth" WHERE "userUuid" = $1;`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_referrals WHERE referrer_user_id = $1;`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM onboarding_surveys WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM team_members WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if existingEmail != "" {
			if effectiveOrg != uuid.Nil {
				if _, err := tx.Exec(ctx, `DELETE FROM account_profiles WHERE workspace_id = $1 AND LOWER(email) = LOWER($2);`, effectiveOrg, existingEmail); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `DELETE FROM account_profiles WHERE LOWER(email) = LOWER($1);`, existingEmail); err != nil {
					return err
				}
			}
		}

		// Scrub/pseudonymize residual user PII inside the same transaction so zero PII lingers across logs,
		// mail dead-letters, invitations, referral invites, or historical review author columns.
		if _, err := tx.Exec(ctx, `
			UPDATE audit_logs
			SET actor_email = $2
			WHERE actor_id = $1
			   OR ($3 <> '' AND LOWER(actor_email) = LOWER($3));
		`, userID.String(), pseudoEmail, existingEmail); err != nil {
			return err
		}

		if existingEmail != "" {
			if _, err := tx.Exec(ctx, `
				UPDATE email_dead_letters
				SET recipient = $2,
				    status = 'cancelled',
				    updated_at = NOW()
				WHERE LOWER(recipient) = LOWER($1);
			`, existingEmail, pseudoEmail); err != nil {
				return err
			}

			if _, err := tx.Exec(ctx, `
				UPDATE team_invitations
				SET email = CASE WHEN LOWER(email) = LOWER($1) THEN $2 ELSE email END,
				    inviter_email = CASE WHEN LOWER(inviter_email) = LOWER($1) THEN $2 ELSE inviter_email END,
				    updated_at = NOW()
				WHERE LOWER(email) = LOWER($1) OR LOWER(inviter_email) = LOWER($1);
			`, existingEmail, pseudoEmail); err != nil {
				return err
			}

			if _, err := tx.Exec(ctx, `
				UPDATE user_referrals
				SET invitee_email = $2
				WHERE LOWER(invitee_email) = LOWER($1);
			`, existingEmail, pseudoEmail); err != nil {
				return err
			}
		}

		if effectiveOrg != uuid.Nil {
			metaJSON, _ := json.Marshal(map[string]any{
				"gdprArticle": "Article 17 Erasure",
				"redactedTo":  pseudoEmail,
			})
			if _, err := tx.Exec(ctx, `
				INSERT INTO audit_logs (workspace_id, actor_id, actor_email, action, target_type, target_id, metadata)
				VALUES ($1, $2, $3, 'user.account_deleted_gdpr', 'user', $2, $4::jsonb);
			`, effectiveOrg, userID.String(), pseudoEmail, string(metaJSON)); err != nil {
				return err
			}
		}

		// Clear DPDP nominee/analytics fields & redact Wave-4/6/IDE personal tables
		// in savepoints so pre-migration test schemas lacking optional tables/columns degrade
		// safely while real database failures abort the outer transaction.
		if err := execOptionalGDPRErasure(ctx, tx, "sp_dpdp_user_fields", `
			UPDATE users
			SET analytics_consent = FALSE,
			    analytics_consent_at = NULL,
			    consent_withdrawn_at = NOW(),
			    dpdp_nominee_name = NULL,
			    dpdp_nominee_email = NULL,
			    dpdp_nominee_updated_at = NULL
			WHERE uuid = $1;
		`, userID); err != nil {
			return err
		}

		if err := execOptionalGDPRErasure(ctx, tx, "sp_dpdp_grievances", `
			UPDATE public.privacy_grievances
			SET reporter_email = $2,
			    description = '[REDACTED_BY_USER_ERASURE]',
			    updated_at = NOW()
			WHERE user_id = $1 OR ($3 <> '' AND LOWER(reporter_email) = LOWER($3));
		`, userID, pseudoEmail, existingEmail); err != nil {
			return err
		}

		if existingEmail != "" {
			emailHash := HashConsentIdentifier(existingEmail)
			if emailHash != "" {
				if err := execOptionalGDPRErasure(ctx, tx, "sp_public_consent_purge", `
					DELETE FROM public.public_consent_records
					WHERE email_sha256 = $1;
				`, emailHash); err != nil {
					return err
				}
			}
		}

		// DB-007: Remove/pseudonymize personal OAuth tokens, Slack links, verification/change tokens,
		// IDE review emails/codes, in-app notifications, and partitioned PR event emails.
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_scm_oauth",
			`DELETE FROM public.user_scm_oauth_tokens WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_slack_links",
			`DELETE FROM public.user_slack_links WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_email_verif",
			`DELETE FROM public.email_verification_tokens WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_email_change",
			`DELETE FROM public.email_change_tokens WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_ide_oauth",
			`DELETE FROM public.ide_oauth_codes WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_notifications",
			`DELETE FROM public.in_app_notifications WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_ide_finding_feedback", `
			DELETE FROM public.ide_finding_feedback
			WHERE user_id = $1
			   OR finding_id IN (
			       SELECT f.id FROM public.ide_findings f
			       JOIN public.ide_reviews r ON r.id = f.review_id
			       WHERE r.user_id = $1
			   );
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_ide_findings", `
			UPDATE public.ide_findings
			SET before_text = '',
			    after_text = '',
			    body_markdown = '[REDACTED_GDPR_ERASURE]',
			    fix_prompt = '',
			    suggested_diff = ''
			WHERE review_id IN (SELECT id FROM public.ide_reviews WHERE user_id = $1);
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_ide_reviews", `
			UPDATE public.ide_reviews
			SET user_email = $2,
			    repo_remote = '',
			    branch = '',
			    base_ref = '',
			    error_message = ''
			WHERE user_id = $1 OR ($3 <> '' AND LOWER(user_email) = LOWER($3));
		`, userID, pseudoEmail, existingEmail); err != nil {
			return err
		}
		if existingEmail != "" {
			if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_pr_events", `
				UPDATE public.analytics_pull_request_events
				SET author_email = $2
				WHERE LOWER(author_email) = LOWER($1);
			`, existingEmail, pseudoEmail); err != nil {
				return err
			}
		}

		// Additional user-scoped tables (sessions, OAuth codes, ChatOps, preferences, triage, Explain, Verify, reports).
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_cli_auth_sessions", `
			DELETE FROM public.cli_auth_sessions
			WHERE user_id = $1 OR ($2 <> '' AND LOWER(user_email) = LOWER($2));
		`, userID, existingEmail); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_mcp_oauth_codes",
			`DELETE FROM public.mcp_oauth_codes WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_tunnel_agents", `
			UPDATE public.tunnel_agents
			SET created_by = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE created_by = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_revoked_access_tokens",
			`DELETE FROM public.revoked_access_tokens WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if existingEmail != "" {
			if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_cli_review_runs", `
				UPDATE public.cli_review_runs
				SET user_email = $2,
				    branch = ''
				WHERE LOWER(user_email) = LOWER($1);
			`, existingEmail, pseudoEmail); err != nil {
				return err
			}
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_chat_conversation_refs", `
			UPDATE public.chat_conversation_refs
			SET linked_user_id = NULL,
			    external_user_id = ''
			WHERE linked_user_id = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_chat_command_audit", `
			UPDATE public.chat_command_audit
			SET linked_user_id = NULL,
			    external_user_id = $2
			WHERE linked_user_id = $1;
		`, userID, pseudoHandle); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_chat_workspace_bindings", `
			UPDATE public.chat_workspace_bindings
			SET linked_by_user_id = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE linked_by_user_id = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_user_notifications",
			`DELETE FROM public.user_notifications WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_user_repo_assignments",
			`DELETE FROM public.user_repository_assignments WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_drixy_rule_likes",
			`DELETE FROM public.drixy_rule_likes WHERE user_id = $1;`, userID.String()); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_explain_draft_reviews",
			`DELETE FROM public.explain_draft_reviews WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_explain_user_preferences",
			`DELETE FROM public.explain_user_preferences WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_explain_viewed_files",
			`DELETE FROM public.explain_viewed_files WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_close_ignores",
			`DELETE FROM public.triage_user_close_ignores WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_saved_views",
			`DELETE FROM public.triage_saved_views WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_user_capacity",
			`DELETE FROM public.triage_user_capacity WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_slack_subs",
			`DELETE FROM public.triage_slack_subscriptions WHERE user_id = $1;`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_automation_rules", `
			UPDATE public.triage_automation_rules
			SET created_by = CASE WHEN created_by = $1 THEN '00000000-0000-0000-0000-000000000000'::uuid ELSE created_by END,
			    approved_by_admin = CASE WHEN approved_by_admin = $1 THEN NULL ELSE approved_by_admin END
			WHERE created_by = $1 OR approved_by_admin = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_triage_priority_guidance", `
			UPDATE public.triage_priority_guidance
			SET updated_by = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE updated_by = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_pr_review_preferences", `
			UPDATE public.pr_review_preferences
			SET updated_by = $2
			WHERE updated_by = $1 OR ($3 <> '' AND LOWER(updated_by) = LOWER($3));
		`, userID.String(), pseudoHandle, existingEmail); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_auto_planning_rulesets", `
			UPDATE public.auto_planning_rulesets
			SET updated_by = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE updated_by = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_workspace_config_policies", `
			UPDATE public.workspace_config_policies
			SET updated_by = NULL
			WHERE updated_by = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_verify_user_journeys", `
			UPDATE public.verify_user_journeys
			SET created_by = NULL
			WHERE created_by = $1;
		`, userID); err != nil {
			return err
		}
		if err := execOptionalGDPRErasure(ctx, tx, "sp_gdpr_scheduled_reports", `
			UPDATE public.scheduled_reports
			SET created_by = '00000000-0000-0000-0000-000000000000'::uuid
			WHERE created_by = $1;
		`, userID); err != nil {
			return err
		}

		return nil
	})
}

func execOptionalGDPRErasure(ctx context.Context, tx pgx.Tx, savepoint, query string, args ...any) error {
	if _, err := tx.Exec(ctx, "SAVEPOINT "+savepoint); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		if _, rbErr := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT "+savepoint); rbErr != nil {
			return fmt.Errorf("rollback savepoint %s after %w: %v", savepoint, err, rbErr)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42703") {
			if _, relErr := tx.Exec(ctx, "RELEASE SAVEPOINT "+savepoint); relErr != nil {
				return relErr
			}
			return nil
		}
		return err
	}
	if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT "+savepoint); err != nil {
		return err
	}
	return nil
}
