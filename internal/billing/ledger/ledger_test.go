package ledger

import (
	"context"
	"math"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/analytics/spendlimit"
)

type memLedgerStore struct {
	mu           sync.Mutex
	balances     map[uuid.UUID]BalanceSnapshot
	idempotency  map[string]int64
	reservations map[uuid.UUID]int64
	ops          map[uuid.UUID]OperationType
	settled      map[uuid.UUID]bool
}

func newMemLedgerStore() *memLedgerStore {
	return &memLedgerStore{
		balances:     make(map[uuid.UUID]BalanceSnapshot),
		idempotency:  make(map[string]int64),
		reservations: make(map[uuid.UUID]int64),
		ops:          make(map[uuid.UUID]OperationType),
		settled:      make(map[uuid.UUID]bool),
	}
}

func (m *memLedgerStore) Grant(ctx context.Context, req GrantRequest) (BalanceSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := req.WorkspaceID.String() + ":" + req.IdempotencyKey
	if _, seen := m.idempotency[k]; seen {
		return m.balances[req.WorkspaceID], true, nil
	}
	b := m.balances[req.WorkspaceID]
	b.WorkspaceID = req.WorkspaceID
	b.AvailableCredits += req.Credits
	if req.MonthlyAllowance > b.MonthlyAllowance {
		b.MonthlyAllowance = req.MonthlyAllowance
	}
	m.balances[req.WorkspaceID] = b
	m.idempotency[k] = req.Credits
	return b, false, nil
}

func (m *memLedgerStore) Reserve(ctx context.Context, req ReserveRequest, credits int64, weight float64) (BalanceSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := req.WorkspaceID.String() + ":" + req.IdempotencyKey
	if _, seen := m.idempotency[k]; seen {
		return m.balances[req.WorkspaceID], true, nil
	}
	b := m.balances[req.WorkspaceID]
	if b.AvailableCredits < credits {
		return b, false, ErrInsufficientCredits
	}
	b.AvailableCredits -= credits
	b.ReservedCredits += credits
	m.balances[req.WorkspaceID] = b
	m.reservations[req.ReservationID] += credits
	m.ops[req.ReservationID] = req.Operation
	m.idempotency[k] = credits
	return b, false, nil
}

func (m *memLedgerStore) Settle(ctx context.Context, req SettleRequest, actualCredits int64, weight float64) (BalanceSnapshot, int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := req.WorkspaceID.String() + ":" + req.IdempotencyKey
	if prev, seen := m.idempotency[k]; seen {
		return m.balances[req.WorkspaceID], prev, true, nil
	}
	if m.settled[req.ReservationID] {
		return BalanceSnapshot{}, 0, false, ErrReservationAlreadySettled
	}
	origOp, hasOp := m.ops[req.ReservationID]
	resCredits := m.reservations[req.ReservationID]
	if resCredits <= 0 || !hasOp {
		return BalanceSnapshot{}, 0, false, ErrReservationNotFound
	}
	if origOp != req.Operation {
		return BalanceSnapshot{}, 0, false, ErrOperationMismatch
	}
	b := m.balances[req.WorkspaceID]
	refund := resCredits - actualCredits
	if refund < 0 && b.AvailableCredits < -refund {
		return b, 0, false, ErrInsufficientCredits
	}
	b.AvailableCredits += refund
	b.ReservedCredits -= resCredits
	m.balances[req.WorkspaceID] = b
	delete(m.reservations, req.ReservationID)
	m.settled[req.ReservationID] = true
	m.idempotency[k] = actualCredits
	return b, actualCredits, false, nil
}

func (m *memLedgerStore) MarkAlertPeriod(ctx context.Context, wsID uuid.UUID, threshold int, periodKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.balances[wsID]
	if threshold == 75 {
		b.Alert75SentPeriod = periodKey
	} else if threshold == 90 {
		b.Alert90SentPeriod = periodKey
	}
	m.balances[wsID] = b
	return nil
}

type captureNotifier struct {
	events []spendlimit.NotificationPayload
}

func (c *captureNotifier) Emit(ctx context.Context, event spendlimit.NotificationEvent, orgID string, payload spendlimit.NotificationPayload) error {
	c.events = append(c.events, payload)
	return nil
}

func TestCreditLedger_WeightedUnitsIdempotentSettleAndAlerts(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	store := newMemLedgerStore()
	notifier := &captureNotifier{}
	svc := NewService(store, notifier)

	_, err := svc.GrantCredits(ctx, GrantRequest{
		WorkspaceID:      wsID,
		IdempotencyKey:   "grant-monthly-1",
		Credits:          100,
		MonthlyAllowance: 100,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reserve 10 Deep Scan units (weight 4.0 => 40 credits) + Verify Run 15 units (weight 3.0 => 45 credits) = 85% consumed!
	resID1 := uuid.New()
	bal, reserved1, err := svc.Reserve(ctx, ReserveRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID1,
		IdempotencyKey: "res-deep-1",
		Operation:      OpDeepScan,
		EstimatedUnits: 10,
		PeriodKey:      "2026-12",
	})
	if err != nil || reserved1 != 40 || bal.AvailableCredits != 60 || bal.ReservedCredits != 40 {
		t.Fatalf("unexpected reserve 1 state: bal=%+v reserved=%d err=%v", bal, reserved1, err)
	}

	// Replay same idempotency key does NOT double-reserve
	balReplay, _, err := svc.Reserve(ctx, ReserveRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID1,
		IdempotencyKey: "res-deep-1",
		Operation:      OpDeepScan,
		EstimatedUnits: 10,
		PeriodKey:      "2026-12",
	})
	if err != nil || balReplay.AvailableCredits != 60 {
		t.Fatalf("expected idempotent reserve replay, got bal=%+v err=%v", balReplay, err)
	}

	// Settle with lower actual consumption (5 units = 20 credits -> 20 credits refunded to available)
	balSettled, settled, err := svc.Settle(ctx, SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID1,
		IdempotencyKey: "settle-deep-1",
		Operation:      OpDeepScan,
		ActualUnits:    5,
		PeriodKey:      "2026-12",
	})
	if err != nil || settled != 20 || balSettled.AvailableCredits != 80 || balSettled.ReservedCredits != 0 {
		t.Fatalf("unexpected settle state: bal=%+v settled=%d err=%v", balSettled, settled, err)
	}

	// Reserve VerifyRun (25 units * 3.0 = 75 credits -> available becomes 5/100 => crosses BOTH 75% and 90%!)
	_, reserved2, err := svc.Reserve(ctx, ReserveRequest{
		WorkspaceID:    wsID,
		IdempotencyKey: "res-verify-1",
		Operation:      OpVerifyRun,
		EstimatedUnits: 25,
		PeriodKey:      "2026-12",
	})
	if err != nil || reserved2 != 75 {
		t.Fatalf("expected verify reserve 75 credits, got %d err=%v", reserved2, err)
	}
	if len(notifier.events) != 2 || notifier.events[0].Percentage != 75 || notifier.events[1].Percentage != 90 {
		t.Fatalf("expected 75%% and 90%% alerts fired once, got %+v", notifier.events)
	}

	// Exceeding remaining 5 available credits returns ErrInsufficientCredits cleanly
	if _, _, err := svc.Reserve(ctx, ReserveRequest{
		WorkspaceID:    wsID,
		IdempotencyKey: "res-agent-over-limit",
		Operation:      OpCodingAgentTurn,
		EstimatedUnits: 4, // 4 * 2.5 = 10 > 5
		PeriodKey:      "2026-12",
	}); err != ErrInsufficientCredits {
		t.Fatalf("expected ErrInsufficientCredits, got %v", err)
	}
}

func TestCreditLedger_RejectsMismatchedOperationAndDoubleSettle(t *testing.T) {
	ctx := context.Background()
	wsID := uuid.New()
	store := newMemLedgerStore()
	svc := NewService(store, NewOutboxNotifier(nil))

	if NewOutboxNotifier(nil) != nil {
		t.Fatal("expected NewOutboxNotifier(nil) to return nil interface")
	}

	_, err := svc.GrantCredits(ctx, GrantRequest{
		WorkspaceID:    wsID,
		IdempotencyKey: "grant-sec",
		Credits:        100,
	})
	if err != nil {
		t.Fatal(err)
	}

	resID := uuid.New()
	if _, _, err := svc.Reserve(ctx, ReserveRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "res-1",
		Operation:      OpDeepScan,
		EstimatedUnits: 5,
		PeriodKey:      "2026-12",
	}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := svc.Settle(ctx, SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "settle-mismatch",
		Operation:      OpVerifyRun,
		ActualUnits:    1,
		PeriodKey:      "2026-12",
	}); err != ErrOperationMismatch {
		t.Fatalf("expected ErrOperationMismatch, got %v", err)
	}

	if _, _, err := svc.Settle(ctx, SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "settle-ok",
		Operation:      OpDeepScan,
		ActualUnits:    2,
		PeriodKey:      "2026-12",
	}); err != nil {
		t.Fatalf("unexpected settle error: %v", err)
	}

	if _, _, err := svc.Settle(ctx, SettleRequest{
		WorkspaceID:    wsID,
		ReservationID:  resID,
		IdempotencyKey: "settle-second-key",
		Operation:      OpDeepScan,
		ActualUnits:    1,
		PeriodKey:      "2026-12",
	}); err != ErrReservationAlreadySettled {
		t.Fatalf("expected ErrReservationAlreadySettled, got %v", err)
	}
}

func TestCalculateWeightedCredits_OverflowRejected(t *testing.T) {
	if _, _, err := CalculateWeightedCredits(OpDeepScan, math.MaxInt64); err == nil {
		t.Fatal("expected overflow error for MaxInt64 * 4.0")
	}
	if _, _, err := CalculateWeightedCredits(OpPRReview, math.MaxInt64); err == nil {
		t.Fatal("expected overflow error for MaxInt64 * 1.0 float64 rounding to 2^63")
	}
}
