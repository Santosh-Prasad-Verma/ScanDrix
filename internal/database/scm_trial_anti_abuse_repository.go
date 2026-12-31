package database

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrSCMAlreadyConnectedOtherWorkspace indicates that a GitHub App installation or
	// immutable SCM account identity is currently active on another ScanDrix workspace.
	ErrSCMAlreadyConnectedOtherWorkspace = errors.New("SCM account or installation is already connected to another workspace")

	// ErrRepositoryTrackedOtherWorkspace indicates that a repository external_id is
	// currently active on another ScanDrix workspace.
	ErrRepositoryTrackedOtherWorkspace = errors.New("repository is already tracked in another workspace")
)

// SCMConflictError preserves structured context when an SCM integration or repository
// cannot be bound because another active workspace currently owns it.
type SCMConflictError struct {
	BaseErr       error
	Provider      string
	ResourceType  string // "installation", "account", "repository"
	WorkspaceID   uuid.UUID
	WorkspaceName string
}

func (e *SCMConflictError) Error() string {
	if e == nil {
		return ""
	}
	target := e.ResourceType
	if target == "" {
		target = "SCM resource"
	}
	if strings.TrimSpace(e.WorkspaceName) != "" {
		return fmt.Sprintf("this %s %s is already connected to workspace %q; disconnect it from that workspace first", e.Provider, target, e.WorkspaceName)
	}
	return fmt.Sprintf("this %s %s is already connected to another workspace; disconnect it there first", e.Provider, target)
}

func (e *SCMConflictError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.BaseErr
}

// SCMIdentityClaim identifies an immutable external SCM or user identity used for
// cross-workspace trial deduplication.
type SCMIdentityClaim struct {
	Provider     string
	IdentityType string // "oauth_user", "account", "installation", "repository", "user_uuid"
	ExternalID   string
}

// NormalizeTrialEmail canonicalizes an email address for anti-abuse trial checks
// (lowercasing, removing Gmail dots, and stripping +subaddress tags).
func NormalizeTrialEmail(email string) string {
	norm := strings.ToLower(strings.TrimSpace(email))
	at := strings.IndexByte(norm, '@')
	if at <= 0 || at >= len(norm)-1 {
		return norm
	}
	local := norm[:at]
	domain := norm[at+1:]
	if plus := strings.IndexByte(local, '+'); plus >= 0 {
		local = local[:plus]
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		domain = "gmail.com"
		local = strings.ReplaceAll(local, ".", "")
	}
	return local + "@" + domain
}

// HashSCMIdentity derives a deterministic lowercase SHA-256 digest for an SCM claim.
func HashSCMIdentity(provider, identityType, externalID string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	t := strings.ToLower(strings.TrimSpace(identityType))
	id := strings.ToLower(strings.TrimSpace(externalID))
	sum := sha256.Sum256([]byte(p + ":" + t + ":" + id))
	return hex.EncodeToString(sum[:])
}

func isIgnorableSCMExternalID(externalID string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(externalID))
	return trimmed == "" || trimmed == "manual-scan"
}

// ClaimTrialSCMIdentities atomically binds one or more immutable SCM/user identifiers
// to wsID in trial_scm_identities.
//
// If every non-empty claim is newly claimed by wsID (or already belongs to wsID), it
// returns eligible=true. If any claim already belongs to a different workspace
// (even if that workspace disconnected or was deleted), it records wsID as seen,
// marks wsID's un-converted trial as 'ineligible' (0 complimentary reviews), and
// returns eligible=false along with the first prior owner workspace ID.
func (r *Repository) ClaimTrialSCMIdentities(
	ctx context.Context,
	wsID uuid.UUID,
	claims []SCMIdentityClaim,
) (eligible bool, priorOwnerWS uuid.UUID, err error) {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return true, uuid.Nil, nil
	}

	normalized := make([]SCMIdentityClaim, 0, len(claims))
	seen := make(map[string]struct{}, len(claims))
	for _, c := range claims {
		p := strings.ToLower(strings.TrimSpace(c.Provider))
		t := strings.ToLower(strings.TrimSpace(c.IdentityType))
		id := strings.TrimSpace(c.ExternalID)
		if p == "" || t == "" || isIgnorableSCMExternalID(id) {
			continue
		}
		key := p + "|" + t + "|" + strings.ToLower(id)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, SCMIdentityClaim{
			Provider:     p,
			IdentityType: t,
			ExternalID:   id,
		})
	}
	if len(normalized) == 0 {
		return true, uuid.Nil, nil
	}

	eligible = true
	err = r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		var txErr error
		eligible, priorOwnerWS, txErr = claimTrialSCMIdentitiesTx(ctx, tx, wsID, normalized)
		return txErr
	})
	if err != nil {
		return false, uuid.Nil, err
	}
	if !eligible {
		r.InvalidateWorkspaceCache(ctx, wsID, "trial_status", "plan_details", "license", "capabilities")
	}
	return eligible, priorOwnerWS, nil
}

func claimTrialSCMIdentitiesTx(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	normalized []SCMIdentityClaim,
) (eligible bool, priorOwnerWS uuid.UUID, err error) {
	eligible = true
	var hasLedger bool
	if tblErr := tx.QueryRow(ctx, `SELECT to_regclass('public.trial_scm_identities') IS NOT NULL`).Scan(&hasLedger); tblErr != nil || !hasLedger {
		return true, uuid.Nil, nil
	}

	for _, c := range normalized {
		hash := HashSCMIdentity(c.Provider, c.IdentityType, c.ExternalID)
		var ownerWS uuid.UUID
		insErr := tx.QueryRow(ctx, `
			INSERT INTO public.trial_scm_identities (
				provider, identity_type, identity_hash,
				first_workspace_id, first_claimed_at,
				last_seen_workspace_id, last_seen_at
			)
			VALUES ($1, $2, $3, $4, NOW(), $4, NOW())
			ON CONFLICT (provider, identity_type, identity_hash) DO NOTHING
			RETURNING first_workspace_id
		`, c.Provider, c.IdentityType, hash, wsID).Scan(&ownerWS)

		if insErr == nil {
			if ownerWS != uuid.Nil && ownerWS != wsID {
				eligible = false
				if priorOwnerWS == uuid.Nil {
					priorOwnerWS = ownerWS
				}
			}
			continue
		}
		if !errors.Is(insErr, pgx.ErrNoRows) {
			return false, uuid.Nil, insErr
		}

		var existingOwner *uuid.UUID
		selErr := tx.QueryRow(ctx, `
			SELECT first_workspace_id
			FROM public.trial_scm_identities
			WHERE provider = $1 AND identity_type = $2 AND identity_hash = $3
			LIMIT 1
		`, c.Provider, c.IdentityType, hash).Scan(&existingOwner)
		if selErr != nil {
			return false, uuid.Nil, selErr
		}
		_, _ = tx.Exec(ctx, `
			UPDATE public.trial_scm_identities
			SET last_seen_workspace_id = $4, last_seen_at = NOW()
			WHERE provider = $1 AND identity_type = $2 AND identity_hash = $3
		`, c.Provider, c.IdentityType, hash, wsID)

		if existingOwner == nil || *existingOwner != wsID {
			eligible = false
			if existingOwner != nil && priorOwnerWS == uuid.Nil {
				priorOwnerWS = *existingOwner
			}
		}
	}

	if !eligible {
		if mErr := markWorkspaceTrialIneligibleTx(ctx, tx, wsID); mErr != nil {
			return false, uuid.Nil, mErr
		}
	}
	return eligible, priorOwnerWS, nil
}

// MarkWorkspaceTrialIneligible revokes complimentary un-converted trial credits on wsID.
func (r *Repository) MarkWorkspaceTrialIneligible(ctx context.Context, wsID uuid.UUID) error {
	if r == nil || r.client == nil || wsID == uuid.Nil {
		return nil
	}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return markWorkspaceTrialIneligibleTx(ctx, tx, wsID)
	})
	if err == nil {
		r.InvalidateWorkspaceCache(ctx, wsID, "trial_status", "plan_details", "license", "capabilities")
	}
	return err
}

func markWorkspaceTrialIneligibleTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) error {
	var hasTrialsTable bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.workspace_trials') IS NOT NULL`).Scan(&hasTrialsTable); err != nil || !hasTrialsTable {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO public.workspace_trials (
			workspace_id, plan_tier, started_at, ends_at,
			trial_review_credits_total, trial_review_credits_used,
			trial_credit_tier, unlocks, byok, status, updated_at
		) VALUES ($1, 'TEAM', NOW(), NOW(), 0, 0, 'ineligible', '[]'::jsonb, false, 'ineligible', NOW())
		ON CONFLICT (workspace_id) DO UPDATE
		SET status = CASE WHEN workspace_trials.status = 'converted' THEN 'converted' ELSE 'ineligible' END,
		    trial_review_credits_total = CASE WHEN workspace_trials.status = 'converted' THEN workspace_trials.trial_review_credits_total ELSE 0 END,
		    ends_at = CASE WHEN workspace_trials.status = 'converted' THEN workspace_trials.ends_at ELSE LEAST(workspace_trials.ends_at, NOW()) END,
		    trial_credit_tier = CASE WHEN workspace_trials.status = 'converted' THEN workspace_trials.trial_credit_tier ELSE 'ineligible' END,
		    updated_at = NOW()
	`, wsID)
	return err
}

// hasWorkspaceConflictInClaimLedgerTx verifies whether wsID's owner or connected SCM
// assets already hold a claim belonging to another workspace in trial_scm_identities.
func hasWorkspaceConflictInClaimLedgerTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (bool, error) {
	var hasLedger bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.trial_scm_identities') IS NOT NULL`).Scan(&hasLedger); err != nil || !hasLedger {
		return false, nil
	}

	var hashes []string
	var types []string
	var providers []string

	// Check existing workspace owner user UUIDs and canonicalized emails
	userRows, err := tx.Query(ctx, `SELECT uuid::text, COALESCE(email, '') FROM public.users WHERE organization_id = $1`, wsID)
	if err == nil {
		for userRows.Next() {
			var uid, email string
			if scanErr := userRows.Scan(&uid, &email); scanErr == nil {
				if strings.TrimSpace(uid) != "" {
					providers = append(providers, "scandrix")
					types = append(types, "user_uuid")
					hashes = append(hashes, HashSCMIdentity("scandrix", "user_uuid", uid))
				}
				if normEmail := NormalizeTrialEmail(email); normEmail != "" {
					providers = append(providers, "scandrix")
					types = append(types, "normalized_email")
					hashes = append(hashes, HashSCMIdentity("scandrix", "normalized_email", normEmail))
				}
			}
		}
		userRows.Close()
	}

	// Check connected integrations on wsID
	connRows, err := tx.Query(ctx, `
		SELECT provider, installation_id, external_account_id
		FROM public.integration_connections
		WHERE workspace_id = $1 AND is_connected = true
	`, wsID)
	if err == nil {
		for connRows.Next() {
			var prov, extAcct string
			var instID int64
			if scanErr := connRows.Scan(&prov, &instID, &extAcct); scanErr == nil {
				if instID > 0 {
					providers = append(providers, strings.ToLower(prov))
					types = append(types, "installation")
					hashes = append(hashes, HashSCMIdentity(prov, "installation", fmt.Sprintf("%d", instID)))
				}
				if strings.TrimSpace(extAcct) != "" {
					providers = append(providers, strings.ToLower(prov))
					types = append(types, "account")
					hashes = append(hashes, HashSCMIdentity(prov, "account", extAcct))
				}
			}
		}
		connRows.Close()
	}

	// Check tracked repositories on wsID
	repoRows, err := tx.Query(ctx, `
		SELECT provider, external_id
		FROM public.tracked_repositories
		WHERE workspace_id = $1 AND is_active = true
	`, wsID)
	if err == nil {
		for repoRows.Next() {
			var prov, extID string
			if scanErr := repoRows.Scan(&prov, &extID); scanErr == nil && !isIgnorableSCMExternalID(extID) {
				providers = append(providers, strings.ToLower(prov))
				types = append(types, "repository")
				hashes = append(hashes, HashSCMIdentity(prov, "repository", extID))
			}
		}
		repoRows.Close()
	}

	for i := range hashes {
		var firstWS *uuid.UUID
		qErr := tx.QueryRow(ctx, `
			SELECT first_workspace_id
			FROM public.trial_scm_identities
			WHERE provider = $1 AND identity_type = $2 AND identity_hash = $3
			LIMIT 1
		`, providers[i], types[i], hashes[i]).Scan(&firstWS)
		if qErr == nil && (firstWS == nil || *firstWS != wsID) {
			return true, nil
		}
	}
	return false, nil
}

// workspaceConflictInfoTx looks up conflicting owner workspace details for error messages.
func workspaceConflictInfoTx(ctx context.Context, tx pgx.Tx, conflictWS uuid.UUID) string {
	if conflictWS == uuid.Nil {
		return ""
	}
	var name string
	_ = tx.QueryRow(ctx, `SELECT COALESCE(name, '') FROM public.workspaces WHERE id = $1 LIMIT 1`, conflictWS).Scan(&name)
	return name
}
