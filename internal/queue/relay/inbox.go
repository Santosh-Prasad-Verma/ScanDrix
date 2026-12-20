package relay

import (
	"context"
	"fmt"
	"sync"
	"time"
)

const defaultInboxLeaseTTL = 5 * time.Minute

// InboxStore persists inbox records across distributed worker instances.
type InboxStore interface {
	ClaimInboxMessage(ctx context.Context, messageID, consumerID string) (bool, error)
	GetInboxAttemptCount(ctx context.Context, messageID, consumerID string) int
	MarkInboxCompleted(ctx context.Context, messageID, consumerID string) error
	MarkInboxFailed(ctx context.Context, messageID, consumerID string, err error) error
	ReleaseInboxMessage(ctx context.Context, messageID, consumerID string, attemptCount int) error
}

// LeaseAwareInboxStore is optionally implemented by InboxStore backends that enforce
// lease expiry so crashed PROCESSING workers can be reclaimed automatically.
type LeaseAwareInboxStore interface {
	ClaimInboxMessageWithLease(ctx context.Context, messageID, consumerID string, leaseTTL time.Duration) (bool, error)
}

// ErrorRecordingInboxStore is optionally implemented by InboxStore backends that persist
// the sanitized retry error on RETRYING inbox_records rows for operator diagnostics.
type ErrorRecordingInboxStore interface {
	ReleaseInboxMessageWithError(ctx context.Context, messageID, consumerID string, attemptCount int, errMsg string) error
}

// InboxDeduplicator enforces idempotent execution for incoming asynchronous consumers.
type InboxDeduplicator struct {
	store    InboxStore
	leaseTTL time.Duration
	mu       sync.Mutex
	records  map[string]*InboxRecord // key: messageID:consumerID
}

// NewInboxDeduplicator initializes the inbox idempotency engine with optional persistent backend.
func NewInboxDeduplicator(store ...InboxStore) *InboxDeduplicator {
	var s InboxStore
	if len(store) > 0 {
		s = store[0]
	}
	return &InboxDeduplicator{
		store:    s,
		leaseTTL: defaultInboxLeaseTTL,
		records:  make(map[string]*InboxRecord),
	}
}

// SetLeaseTTL configures the in-flight processing lease duration before a stalled claim becomes reclaimable.
func (d *InboxDeduplicator) SetLeaseTTL(ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	d.mu.Lock()
	d.leaseTTL = ttl
	d.mu.Unlock()
}

// ClaimMessage attempts to atomically claim a message using the deduplicator's default lease TTL.
func (d *InboxDeduplicator) ClaimMessage(ctx context.Context, messageID, consumerID string) (bool, error) {
	return d.ClaimMessageWithLease(ctx, messageID, consumerID, 0)
}

// ClaimMessageWithLease attempts to atomically claim a message for processing with an explicit processing lease.
// Returns (true, nil) if the claim succeeded, (false, nil) if already completed or held under an active lease.
func (d *InboxDeduplicator) ClaimMessageWithLease(ctx context.Context, messageID, consumerID string, leaseTTL time.Duration) (bool, error) {
	if leaseTTL <= 0 {
		d.mu.Lock()
		leaseTTL = d.leaseTTL
		d.mu.Unlock()
		if leaseTTL <= 0 {
			leaseTTL = defaultInboxLeaseTTL
		}
	}

	if d.store != nil {
		if leaseStore, ok := d.store.(LeaseAwareInboxStore); ok {
			return leaseStore.ClaimInboxMessageWithLease(ctx, messageID, consumerID, leaseTTL)
		}
		return d.store.ClaimInboxMessage(ctx, messageID, consumerID)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now().UTC()
	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	rec, exists := d.records[key]

	if exists {
		if rec.Status == InboxCompleted {
			return false, nil
		}
		if rec.Status == InboxProcessing && (rec.LeaseExpiresAt.IsZero() || rec.LeaseExpiresAt.After(now)) {
			return false, nil // Duplicate or active non-expired lease
		}
		if rec.Status == InboxProcessing {
			rec.AttemptCount++
		}
		// Message was released for retry, failed, or its processing lease expired; reclaim atomically.
		rec.Status = InboxProcessing
		rec.ProcessedAt = now
		rec.LeaseExpiresAt = now.Add(leaseTTL)
		return true, nil
	}

	d.records[key] = &InboxRecord{
		MessageID:      messageID,
		ConsumerID:     consumerID,
		Status:         InboxProcessing,
		AttemptCount:   0,
		ProcessedAt:    now,
		LeaseExpiresAt: now.Add(leaseTTL),
	}
	return true, nil
}

// GetAttemptCount returns the recorded attempt count for a message.
func (d *InboxDeduplicator) GetAttemptCount(messageID, consumerID string) int {
	if d.store != nil {
		return d.store.GetInboxAttemptCount(context.Background(), messageID, consumerID)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	if rec, exists := d.records[key]; exists {
		return rec.AttemptCount
	}
	return 0
}

// MarkCompleted transitions an inbox record to COMPLETED.
func (d *InboxDeduplicator) MarkCompleted(ctx context.Context, messageID, consumerID string) error {
	if d.store != nil {
		return d.store.MarkInboxCompleted(ctx, messageID, consumerID)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	rec, exists := d.records[key]
	if !exists {
		return fmt.Errorf("inbox record %s not found", key)
	}

	rec.Status = InboxCompleted
	rec.ProcessedAt = time.Now().UTC()
	return nil
}

// MarkFailed transitions an inbox record to FAILED with error context.
func (d *InboxDeduplicator) MarkFailed(ctx context.Context, messageID, consumerID string, err error) error {
	if d.store != nil {
		return d.store.MarkInboxFailed(ctx, messageID, consumerID, err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	rec, exists := d.records[key]
	if !exists {
		return fmt.Errorf("inbox record %s not found", key)
	}

	rec.Status = InboxFailed
	if err != nil {
		rec.LastError = err.Error()
	}
	return nil
}

// ReleaseMessage marks a message for retry while preserving its attempt history.
func (d *InboxDeduplicator) ReleaseMessage(ctx context.Context, messageID, consumerID string, attemptCount ...int) error {
	return d.ReleaseMessageWithError(ctx, messageID, consumerID, firstOrZero(attemptCount), "")
}

// ReleaseMessageWithError marks a message for retry and records a sanitized last_error when supported.
func (d *InboxDeduplicator) ReleaseMessageWithError(ctx context.Context, messageID, consumerID string, attemptCount int, errMsg string) error {
	if d.store != nil {
		if recStore, ok := d.store.(ErrorRecordingInboxStore); ok {
			return recStore.ReleaseInboxMessageWithError(ctx, messageID, consumerID, attemptCount, errMsg)
		}
		return d.store.ReleaseInboxMessage(ctx, messageID, consumerID, attemptCount)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	key := fmt.Sprintf("%s:%s", messageID, consumerID)
	if rec, exists := d.records[key]; exists {
		rec.Status = InboxRetry
		rec.AttemptCount = attemptCount
		rec.LastError = errMsg
	}
	return nil
}

func firstOrZero(vals []int) int {
	if len(vals) > 0 {
		return vals[0]
	}
	return 0
}
