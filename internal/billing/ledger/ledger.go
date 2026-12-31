package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/scandrix/backend/internal/analytics/spendlimit"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/pkg/models"
)

var (
	ErrInsufficientCredits       = errors.New("insufficient workspace credits for reservation")
	ErrUnknownOperation          = errors.New("unknown billable operation type")
	ErrReservationNotFound       = errors.New("credit reservation not found")
	ErrReservationAlreadySettled = errors.New("credit reservation already settled")
	ErrOperationMismatch         = errors.New("settlement operation does not match reservation")
)

// OperationType enumerates every metered ScanDrix workload billed through the unified ledger.
type OperationType string

const (
	OpPRReview        OperationType = "pr_review"
	OpIDECLIReview    OperationType = "ide_cli_review"
	OpDeepScan        OperationType = "deep_scan"
	OpCodingAgentTurn OperationType = "coding_agent_turn"
	OpVerifyRun       OperationType = "verify_run"
	OpBillingGrant    OperationType = "billing_grant"
)

// EntryKind distinguishes double-entry state transitions.
type EntryKind string

const (
	KindGrant   EntryKind = "grant"
	KindReserve EntryKind = "reserve"
	KindSettle  EntryKind = "settle"
	KindRelease EntryKind = "release"
)

var operationWeights = map[OperationType]float64{
	OpPRReview:        1.0,
	OpIDECLIReview:    0.5,
	OpDeepScan:        4.0,
	OpCodingAgentTurn: 2.5,
	OpVerifyRun:       3.0,
}

// CalculateWeightedCredits converts raw workload units into integer credits and effective weight.
func CalculateWeightedCredits(op OperationType, rawUnits int64) (int64, float64, error) {
	weight, ok := operationWeights[op]
	if !ok {
		return 0, 0, ErrUnknownOperation
	}
	if rawUnits <= 0 {
		rawUnits = 1
	}
	// Guard float64 -> int64 conversion against overflow (math.MaxInt64 rounds up to 2^63 in float64).
	const maxSafeCredits = 9000000000000000000.0
	product := float64(rawUnits) * weight
	if math.IsNaN(product) || math.IsInf(product, 0) || product > maxSafeCredits {
		return 0, 0, errors.New("weighted credit calculation overflow")
	}
	weighted := int64(math.Ceil(product))
	if weighted < 1 {
		return 0, 0, errors.New("weighted credit calculation overflow")
	}
	return weighted, weight, nil
}

// BalanceSnapshot reports live workspace credit availability and alert threshold status.
type BalanceSnapshot struct {
	WorkspaceID       uuid.UUID `json:"workspace_id"`
	AvailableCredits  int64     `json:"available_credits"`
	ReservedCredits   int64     `json:"reserved_credits"`
	MonthlyAllowance  int64     `json:"monthly_allowance"`
	Alert75SentPeriod string    `json:"alert_75_sent_period,omitempty"`
	Alert90SentPeriod string    `json:"alert_90_sent_period,omitempty"`
}

// ReserveRequest reserves estimated weighted credits before executing a review, scan, or agent turn.
type ReserveRequest struct {
	WorkspaceID    uuid.UUID
	ReservationID  uuid.UUID
	IdempotencyKey string
	Operation      OperationType
	EstimatedUnits int64
	PeriodKey      string
	Metadata       map[string]any
}

// SettleRequest settles an active reservation using actual consumed units, refunding any unused balance.
type SettleRequest struct {
	WorkspaceID    uuid.UUID
	ReservationID  uuid.UUID
	IdempotencyKey string
	Operation      OperationType
	ActualUnits    int64
	PeriodKey      string
	Metadata       map[string]any
}

// GrantRequest adds credits from a subscription renewal, Stripe/Razorpay top-up, or annual PO invoice.
type GrantRequest struct {
	WorkspaceID      uuid.UUID
	IdempotencyKey   string
	Credits          int64
	MonthlyAllowance int64
	Metadata         map[string]any
}

// LedgerStore abstracts transactional double-entry credit persistence.
type LedgerStore interface {
	Grant(ctx context.Context, req GrantRequest) (BalanceSnapshot, bool, error)
	Reserve(ctx context.Context, req ReserveRequest, credits int64, weight float64) (BalanceSnapshot, bool, error)
	Settle(ctx context.Context, req SettleRequest, actualCredits int64, weight float64) (BalanceSnapshot, int64, bool, error)
	MarkAlertPeriod(ctx context.Context, wsID uuid.UUID, threshold int, periodKey string) error
}

// Service coordinates pre-run reservations, idempotent settlement, and 75%/90% credit threshold alerts.
type Service struct {
	store    LedgerStore
	notifier spendlimit.INotificationService
}

// NewService constructs a double-entry credit ledger service.
func NewService(store LedgerStore, notifier spendlimit.INotificationService) *Service {
	return &Service{store: store, notifier: notifier}
}

// GrantCredits credits a workspace balance idempotently.
func (s *Service) GrantCredits(ctx context.Context, req GrantRequest) (BalanceSnapshot, error) {
	if req.WorkspaceID == uuid.Nil || req.Credits <= 0 {
		return BalanceSnapshot{}, errors.New("workspace_id and positive credits are required")
	}
	bal, _, err := s.store.Grant(ctx, req)
	return bal, err
}

// Reserve allocates estimated weighted credits before execution and checks 75%/90% thresholds.
func (s *Service) Reserve(ctx context.Context, req ReserveRequest) (BalanceSnapshot, int64, error) {
	credits, weight, err := CalculateWeightedCredits(req.Operation, req.EstimatedUnits)
	if err != nil {
		return BalanceSnapshot{}, 0, err
	}
	if req.ReservationID == uuid.Nil {
		req.ReservationID = uuid.New()
	}
	if req.PeriodKey == "" {
		req.PeriodKey = time.Now().UTC().Format("2006-01")
	}
	bal, replayed, err := s.store.Reserve(ctx, req, credits, weight)
	if err != nil {
		return bal, 0, err
	}
	if !replayed {
		s.maybeEmitAlerts(ctx, bal, req.PeriodKey)
	}
	return bal, credits, nil
}

// Settle finalizes a reservation with actual consumed units, releasing excess held credits back to available balance.
func (s *Service) Settle(ctx context.Context, req SettleRequest) (BalanceSnapshot, int64, error) {
	actualCredits, weight, err := CalculateWeightedCredits(req.Operation, req.ActualUnits)
	if err != nil {
		return BalanceSnapshot{}, 0, err
	}
	if req.PeriodKey == "" {
		req.PeriodKey = time.Now().UTC().Format("2006-01")
	}
	bal, settledCredits, replayed, err := s.store.Settle(ctx, req, actualCredits, weight)
	if err != nil {
		return bal, 0, err
	}
	if !replayed {
		s.maybeEmitAlerts(ctx, bal, req.PeriodKey)
	}
	return bal, settledCredits, nil
}

func (s *Service) maybeEmitAlerts(ctx context.Context, bal BalanceSnapshot, periodKey string) {
	if bal.MonthlyAllowance <= 0 {
		return
	}
	remaining := bal.AvailableCredits
	consumed := bal.MonthlyAllowance - remaining
	if consumed < 0 {
		consumed = 0
	}
	pct := float64(consumed) / float64(bal.MonthlyAllowance) * 100.0
	for _, threshold := range []int{75, 90} {
		alreadySent := (threshold == 75 && bal.Alert75SentPeriod == periodKey) ||
			(threshold == 90 && bal.Alert90SentPeriod == periodKey)
		if pct >= float64(threshold) && !alreadySent {
			if err := s.store.MarkAlertPeriod(ctx, bal.WorkspaceID, threshold, periodKey); err == nil && s.notifier != nil {
				_ = s.notifier.Emit(ctx, spendlimit.EventSpendLimitThresholdReached, bal.WorkspaceID.String(), spendlimit.NotificationPayload{
					Percentage:      threshold,
					MonthlyLimitUSD: float64(bal.MonthlyAllowance),
					SpentUSD:        float64(consumed),
					PeriodKey:       periodKey,
				})
			}
		}
	}
}

// PostgresLedgerStore persists double-entry credit balance mutations inside serializable tenant transactions.
type PostgresLedgerStore struct {
	db *database.Client
}

// NewPostgresLedgerStore constructs a PostgreSQL-backed LedgerStore.
func NewPostgresLedgerStore(db *database.Client) *PostgresLedgerStore {
	return &PostgresLedgerStore{db: db}
}

// DB returns the underlying database client (used by transactional webhook handlers).
func (p *PostgresLedgerStore) DB() *database.Client {
	if p == nil {
		return nil
	}
	return p.db
}

// ServiceStore returns the underlying LedgerStore configured on the service.
func (s *Service) Store() LedgerStore {
	if s == nil {
		return nil
	}
	return s.store
}

// OutboxNotifier persists 75%/90% credit threshold alerts as idempotent outbox_events rows.
type OutboxNotifier struct {
	db *database.Client
}

// NewOutboxNotifier constructs a real outbox-backed spendlimit.INotificationService.
func NewOutboxNotifier(db *database.Client) spendlimit.INotificationService {
	if db == nil {
		return nil
	}
	return &OutboxNotifier{db: db}
}

// Emit writes a deterministic threshold alert event to outbox_events inside the tenant's RLS boundary.
func (n *OutboxNotifier) Emit(ctx context.Context, event spendlimit.NotificationEvent, orgID string, payload spendlimit.NotificationPayload) error {
	if n == nil || n.db == nil {
		return nil
	}
	wsID, err := uuid.Parse(orgID)
	if err != nil || wsID == uuid.Nil {
		return errors.New("valid workspace UUID is required for ledger alert notification")
	}
	alertLevel := "WARNING_75_PERCENT"
	if payload.Percentage >= 90 {
		alertLevel = "CRITICAL_90_PERCENT"
	}
	usagePct := float64(payload.Percentage)
	if payload.MonthlyLimitUSD > 0 {
		usagePct = payload.SpentUSD / payload.MonthlyLimitUSD * 100.0
	}
	rawPayload, err := json.Marshal(map[string]any{
		"workspace_id":      wsID.String(),
		"alert_level":       alertLevel,
		"spend_limit_usd":   payload.MonthlyLimitUSD,
		"current_spend_usd": payload.SpentUSD,
		"usage_percentage":  usagePct,
		"period_key":        payload.PeriodKey,
		"source_event":      string(event),
	})
	if err != nil {
		return err
	}
	dedupeKey := fmt.Sprintf("credit_ledger_alert:%s:%s:%d", wsID.String(), payload.PeriodKey, payload.Percentage)
	eventID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(dedupeKey))
	return n.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, execErr := tx.Exec(ctx, `
			INSERT INTO public.outbox_events (id, workspace_id, event_type, payload, status, retry_count, created_at)
			VALUES ($1, $2, $3, $4, $5, 0, now())
			ON CONFLICT (id) DO NOTHING
		`, eventID, wsID, "spend_limit.alert."+alertLevel, rawPayload, models.OutboxPending)
		return execErr
	})
}

// Grant idempotently credits workspace available balance.
func (p *PostgresLedgerStore) Grant(ctx context.Context, req GrantRequest) (BalanceSnapshot, bool, error) {
	var snap BalanceSnapshot
	var replayed bool
	err := p.db.ExecWithTenant(ctx, req.WorkspaceID, func(tx pgx.Tx) error {
		var txErr error
		snap, replayed, txErr = GrantInTx(ctx, tx, req)
		return txErr
	})
	return snap, replayed, err
}

// GrantInTx executes an idempotent credit grant within an already-open tenant/system-worker transaction.
func GrantInTx(ctx context.Context, tx pgx.Tx, req GrantRequest) (BalanceSnapshot, bool, error) {
	if req.WorkspaceID == uuid.Nil || req.Credits <= 0 {
		return BalanceSnapshot{}, false, errors.New("workspace_id and positive credits are required")
	}
	var snap BalanceSnapshot
	var existing int
	if err := tx.QueryRow(ctx, `
		SELECT 1 FROM public.credit_ledger_entries WHERE workspace_id = $1 AND idempotency_key = $2
	`, req.WorkspaceID, req.IdempotencyKey).Scan(&existing); err == nil {
		if scanErr := scanBalance(ctx, tx, req.WorkspaceID, &snap); scanErr != nil {
			return snap, true, scanErr
		}
		return snap, true, nil
	}

	metaJSON, _ := json.Marshal(req.Metadata)
	allowance := req.MonthlyAllowance
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.workspace_credit_balances (workspace_id, available_credits, reserved_credits, monthly_allowance, updated_at)
		VALUES ($1, $2, 0, $3, now())
		ON CONFLICT (workspace_id) DO UPDATE
		SET available_credits = public.workspace_credit_balances.available_credits + EXCLUDED.available_credits,
		    monthly_allowance = GREATEST(public.workspace_credit_balances.monthly_allowance, EXCLUDED.monthly_allowance),
		    updated_at = now()
	`, req.WorkspaceID, req.Credits, allowance); err != nil {
		return snap, false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.credit_ledger_entries (
			workspace_id, idempotency_key, reservation_id, operation_type, entry_kind,
			credits_delta, reserved_delta, weighted_units, unit_weight, metadata
		) VALUES ($1, $2, $3, 'billing_grant', 'grant', $4, 0, $4, 1, $5::jsonb)
	`, req.WorkspaceID, req.IdempotencyKey, uuid.New(), req.Credits, string(metaJSON)); err != nil {
		return snap, false, err
	}
	if err := scanBalance(ctx, tx, req.WorkspaceID, &snap); err != nil {
		return snap, false, err
	}
	return snap, false, nil
}

// Reserve locks workspace balance and transfers credits from available to reserved atomically.
func (p *PostgresLedgerStore) Reserve(ctx context.Context, req ReserveRequest, credits int64, weight float64) (BalanceSnapshot, bool, error) {
	var snap BalanceSnapshot
	var replayed bool
	metaJSON, _ := json.Marshal(req.Metadata)

	err := p.db.ExecWithTenant(ctx, req.WorkspaceID, func(tx pgx.Tx) error {
		var existing int
		if err := tx.QueryRow(ctx, `
			SELECT 1 FROM public.credit_ledger_entries WHERE workspace_id = $1 AND idempotency_key = $2
		`, req.WorkspaceID, req.IdempotencyKey).Scan(&existing); err == nil {
			replayed = true
			return scanBalance(ctx, tx, req.WorkspaceID, &snap)
		}

		if err := tx.QueryRow(ctx, `
			SELECT workspace_id, available_credits, reserved_credits, monthly_allowance, alert_75_sent_period, alert_90_sent_period
			FROM public.workspace_credit_balances
			WHERE workspace_id = $1
			FOR UPDATE
		`, req.WorkspaceID).Scan(
			&snap.WorkspaceID, &snap.AvailableCredits, &snap.ReservedCredits,
			&snap.MonthlyAllowance, &snap.Alert75SentPeriod, &snap.Alert90SentPeriod,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrInsufficientCredits
			}
			return err
		}
		if snap.AvailableCredits < credits {
			return ErrInsufficientCredits
		}

		if _, err := tx.Exec(ctx, `
			UPDATE public.workspace_credit_balances
			SET available_credits = available_credits - $2,
			    reserved_credits = reserved_credits + $2,
			    updated_at = now()
			WHERE workspace_id = $1
		`, req.WorkspaceID, credits); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO public.credit_ledger_entries (
				workspace_id, idempotency_key, reservation_id, operation_type, entry_kind,
				credits_delta, reserved_delta, weighted_units, unit_weight, metadata
			) VALUES ($1, $2, $3, $4, 'reserve', $5, $6, $7, $8, $9::jsonb)
		`, req.WorkspaceID, req.IdempotencyKey, req.ReservationID, string(req.Operation),
			-credits, credits, float64(req.EstimatedUnits)*weight, weight, string(metaJSON)); err != nil {
			return err
		}
		return scanBalance(ctx, tx, req.WorkspaceID, &snap)
	})
	return snap, replayed, err
}

// Settle commits actual weighted consumption against a reservation and refunds unused reserved credits.
func (p *PostgresLedgerStore) Settle(ctx context.Context, req SettleRequest, actualCredits int64, weight float64) (BalanceSnapshot, int64, bool, error) {
	var snap BalanceSnapshot
	var replayed bool
	metaJSON, _ := json.Marshal(req.Metadata)

	err := p.db.ExecWithTenant(ctx, req.WorkspaceID, func(tx pgx.Tx) error {
		// Lock the workspace balance row BEFORE checking idempotency/settledCount so concurrent
		// settlements for the same reservation serialize strictly and cannot double-settle.
		if err := tx.QueryRow(ctx, `
			SELECT workspace_id, available_credits, reserved_credits, monthly_allowance, alert_75_sent_period, alert_90_sent_period
			FROM public.workspace_credit_balances
			WHERE workspace_id = $1
			FOR UPDATE
		`, req.WorkspaceID).Scan(
			&snap.WorkspaceID, &snap.AvailableCredits, &snap.ReservedCredits,
			&snap.MonthlyAllowance, &snap.Alert75SentPeriod, &snap.Alert90SentPeriod,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrReservationNotFound
			}
			return err
		}

		var prevDelta int64
		if err := tx.QueryRow(ctx, `
			SELECT credits_delta FROM public.credit_ledger_entries WHERE workspace_id = $1 AND idempotency_key = $2
		`, req.WorkspaceID, req.IdempotencyKey).Scan(&prevDelta); err == nil {
			replayed = true
			return scanBalance(ctx, tx, req.WorkspaceID, &snap)
		}

		var originalOp string
		var reservedAmount int64
		if err := tx.QueryRow(ctx, `
			SELECT operation_type, reserved_delta
			FROM public.credit_ledger_entries
			WHERE workspace_id = $1 AND reservation_id = $2 AND entry_kind = 'reserve'
			ORDER BY created_at ASC
			LIMIT 1
		`, req.WorkspaceID, req.ReservationID).Scan(&originalOp, &reservedAmount); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrReservationNotFound
			}
			return err
		}
		if originalOp != string(req.Operation) {
			return ErrOperationMismatch
		}

		var settledCount int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM public.credit_ledger_entries
			WHERE workspace_id = $1 AND reservation_id = $2 AND entry_kind IN ('settle', 'release')
		`, req.WorkspaceID, req.ReservationID).Scan(&settledCount); err != nil {
			return err
		}
		if settledCount > 0 {
			return ErrReservationAlreadySettled
		}

		var reservedForRun int64
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(reserved_delta), 0)
			FROM public.credit_ledger_entries
			WHERE workspace_id = $1 AND reservation_id = $2
		`, req.WorkspaceID, req.ReservationID).Scan(&reservedForRun); err != nil {
			return err
		}
		if reservedForRun <= 0 {
			return ErrReservationNotFound
		}

		refund := reservedForRun - actualCredits
		if refund < 0 && snap.AvailableCredits < -refund {
			return ErrInsufficientCredits
		}
		if _, err := tx.Exec(ctx, `
			UPDATE public.workspace_credit_balances
			SET available_credits = available_credits + $2,
			    reserved_credits = reserved_credits - $3,
			    updated_at = now()
			WHERE workspace_id = $1
		`, req.WorkspaceID, refund, reservedForRun); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO public.credit_ledger_entries (
				workspace_id, idempotency_key, reservation_id, operation_type, entry_kind,
				credits_delta, reserved_delta, weighted_units, unit_weight, metadata
			) VALUES ($1, $2, $3, $4, 'settle', $5, $6, $7, $8, $9::jsonb)
		`, req.WorkspaceID, req.IdempotencyKey, req.ReservationID, string(req.Operation),
			refund, -reservedForRun, float64(req.ActualUnits)*weight, weight, string(metaJSON)); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.ConstraintName, "uq_credit_ledger_single_settle") {
				return ErrReservationAlreadySettled
			}
			return err
		}
		return scanBalance(ctx, tx, req.WorkspaceID, &snap)
	})
	return snap, actualCredits, replayed, err
}

// MarkAlertPeriod persists that the 75% or 90% threshold alert has fired for periodKey.
func (p *PostgresLedgerStore) MarkAlertPeriod(ctx context.Context, wsID uuid.UUID, threshold int, periodKey string) error {
	col := "alert_75_sent_period"
	if threshold == 90 {
		col = "alert_90_sent_period"
	}
	return p.db.ExecWithTenant(ctx, wsID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE public.workspace_credit_balances SET `+col+` = $2 WHERE workspace_id = $1`, wsID, periodKey)
		return err
	})
}

func scanBalance(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, dst *BalanceSnapshot) error {
	return tx.QueryRow(ctx, `
		SELECT workspace_id, available_credits, reserved_credits, monthly_allowance, alert_75_sent_period, alert_90_sent_period
		FROM public.workspace_credit_balances
		WHERE workspace_id = $1
	`, wsID).Scan(
		&dst.WorkspaceID, &dst.AvailableCredits, &dst.ReservedCredits,
		&dst.MonthlyAllowance, &dst.Alert75SentPeriod, &dst.Alert90SentPeriod,
	)
}
