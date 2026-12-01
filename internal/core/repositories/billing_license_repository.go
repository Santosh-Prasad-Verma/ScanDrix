package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/scandrix/backend/internal/core/domain"
	"github.com/scandrix/backend/internal/database"
)

// BillingTransaction models an enterprise billing charge or credit.
type BillingTransaction struct {
	domain.TenantScopedEntity
	AmountCents     int64   `json:"amount_cents" db:"amount_cents"`
	Currency        string  `json:"currency" db:"currency"`
	Provider        string  `json:"provider" db:"provider"`
	TransactionType string  `json:"transaction_type" db:"transaction_type"`
	Status          string  `json:"status" db:"status"`
	InvoiceID       *string `json:"invoice_id,omitempty" db:"invoice_id"`
	PaymentMethodID *string `json:"payment_method_id,omitempty" db:"payment_method_id"`
}

// PlanConfiguration holds enterprise subscription plan limits and feature bundles.
type PlanConfiguration struct {
	domain.BaseEntity
	Tier                    string `json:"tier" db:"tier"`
	Name                    string `json:"name" db:"name"`
	SeatPriceCents          int64  `json:"seat_price_cents" db:"seat_price_cents"`
	IncludedSeats           int    `json:"included_seats" db:"included_seats"`
	IncludedReviewsPerMonth int    `json:"included_reviews_per_month" db:"included_reviews_per_month"`
	MaxRepos                int    `json:"max_repos" db:"max_repos"`
	SAMLIncluded            bool   `json:"saml_included" db:"saml_included"`
	CustomRulesIncluded     bool   `json:"custom_rules_included" db:"custom_rules_included"`
	BYOKIncluded            bool   `json:"byok_included" db:"byok_included"`
	IsActive                bool   `json:"is_active" db:"is_active"`
}

// OrganizationLicense manages cryptographically signed enterprise license keys.
type OrganizationLicense struct {
	domain.TenantScopedEntity
	LicenseKey     string    `json:"license_key" db:"license_key"`
	Tier           string    `json:"tier" db:"tier"`
	SeatsAllocated int       `json:"seats_allocated" db:"seats_allocated"`
	SeatsUsed      int       `json:"seats_used" db:"seats_used"`
	ValidFrom      time.Time `json:"valid_from" db:"valid_from"`
	ValidUntil     time.Time `json:"valid_until" db:"valid_until"`
	IsActive       bool      `json:"is_active" db:"is_active"`
}

// PgBillingRepository manages billing transactions and plan configurations.
type PgBillingRepository struct {
	client *database.Client
}

// NewBillingRepository instantiates a new PgBillingRepository.
func NewBillingRepository(pool *pgxpool.Pool) *PgBillingRepository {
	return &PgBillingRepository{client: database.NewClientWithPool(pool)}
}

// RecordTransaction persists a new billing transaction.
func (r *PgBillingRepository) RecordTransaction(ctx context.Context, txRecord *BillingTransaction) error {
	query := `
		INSERT INTO billing_transactions (
			id, created_at, updated_at, workspace_id, amount_cents, currency,
			provider, transaction_type, status, invoice_id, payment_method_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`
	now := time.Now().UTC()
	if txRecord.ID == uuid.Nil {
		txRecord.ID = uuid.New()
	}
	txRecord.CreatedAt = now
	txRecord.UpdatedAt = now

	err := r.client.ExecWithTenant(ctx, txRecord.WorkspaceID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, query,
			txRecord.ID, txRecord.CreatedAt, txRecord.UpdatedAt, txRecord.WorkspaceID, txRecord.AmountCents, txRecord.Currency,
			txRecord.Provider, txRecord.TransactionType, txRecord.Status, txRecord.InvoiceID, txRecord.PaymentMethodID,
		)
		return err
	})
	if err != nil {
		return fmt.Errorf("failed recording billing transaction: %w", err)
	}
	return nil
}

// ListTransactionsByWorkspace retrieves billing history for an enterprise tenant.
func (r *PgBillingRepository) ListTransactionsByWorkspace(ctx context.Context, wsID uuid.UUID, limit int) ([]*BillingTransaction, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `
		SELECT id, created_at, updated_at, workspace_id, amount_cents, currency,
		       provider, transaction_type, status, invoice_id, payment_method_id
		FROM billing_transactions
		WHERE workspace_id = $1
		ORDER BY created_at DESC
		LIMIT $2
	`
	items := make([]*BillingTransaction, 0, limit)
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, wsID, limit)
		if err != nil {
			return fmt.Errorf("failed querying billing transactions: %w", err)
		}
		defer rows.Close()

		for rows.Next() {
			rec := &BillingTransaction{}
			if err := rows.Scan(
				&rec.ID, &rec.CreatedAt, &rec.UpdatedAt, &rec.WorkspaceID, &rec.AmountCents, &rec.Currency,
				&rec.Provider, &rec.TransactionType, &rec.Status, &rec.InvoiceID, &rec.PaymentMethodID,
			); err != nil {
				return fmt.Errorf("failed scanning billing transaction: %w", err)
			}
			items = append(items, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// GetPlanConfig retrieves plan quotas and features by tier.
func (r *PgBillingRepository) GetPlanConfig(ctx context.Context, tier string) (*PlanConfiguration, error) {
	query := `
		SELECT id, created_at, updated_at, tier, name, seat_price_cents, included_seats,
		       included_reviews_per_month, max_repos, saml_included, custom_rules_included,
		       byok_included, is_active
		FROM plan_configurations
		WHERE tier = $1
		LIMIT 1
	`
	plan := &PlanConfiguration{}
	err := r.client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, tier).Scan(
			&plan.ID, &plan.CreatedAt, &plan.UpdatedAt, &plan.Tier, &plan.Name,
			&plan.SeatPriceCents, &plan.IncludedSeats, &plan.IncludedReviewsPerMonth,
			&plan.MaxRepos, &plan.SAMLIncluded, &plan.CustomRulesIncluded,
			&plan.BYOKIncluded, &plan.IsActive,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed querying plan configuration: %w", err)
	}
	return plan, nil
}

// PgLicenseRepository manages enterprise license keys.
type PgLicenseRepository struct {
	client *database.Client
}

// NewLicenseRepository instantiates a new PgLicenseRepository.
func NewLicenseRepository(pool *pgxpool.Pool) *PgLicenseRepository {
	return &PgLicenseRepository{client: database.NewClientWithPool(pool)}
}

// FindByWorkspace retrieves active license data for a workspace.
func (r *PgLicenseRepository) FindByWorkspace(ctx context.Context, wsID uuid.UUID) (*OrganizationLicense, error) {
	query := `
		SELECT id, created_at, updated_at, workspace_id, license_key, tier,
		       seats_allocated, seats_used, valid_from, valid_until, is_active
		FROM organization_licenses
		WHERE workspace_id = $1 AND is_active = true
		LIMIT 1
	`
	lic := &OrganizationLicense{}
	err := r.client.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, query, wsID).Scan(
			&lic.ID, &lic.CreatedAt, &lic.UpdatedAt, &lic.WorkspaceID, &lic.LicenseKey, &lic.Tier,
			&lic.SeatsAllocated, &lic.SeatsUsed, &lic.ValidFrom, &lic.ValidUntil, &lic.IsActive,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed querying license: %w", err)
	}
	return lic, nil
}
