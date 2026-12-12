package realtime

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
)

const (
	defaultMirrorQueueSize = 512
	defaultWriteTimeout    = 3 * time.Second
	neonSecretPrefix       = "nrt_live_1"
	neonSecretKeyBytes     = 32
	sealedQueryTTL         = 60 * time.Second
	fingerprintDomain      = "neon-live-query-fingerprint-v1\x00"
)

// ReviewEventRecord represents a durable row written into Postgres so Neon Realtime
// can push live SQL updates over WebSockets to serverless/edge clients.
type ReviewEventRecord struct {
	ReviewID       uuid.UUID
	OrganizationID uuid.UUID
	IsPublic       bool
	EventType      string
	Stage          string
	Payload        []byte
	CreatedAt      time.Time
}

// ReviewEventWriter abstracts persisting mirrored review stream events.
type ReviewEventWriter interface {
	WriteReviewEvent(ctx context.Context, rec ReviewEventRecord) error
}

// PgReviewEventWriter persists mirrored review stream events using ExecAsSystem
// so FORCE ROW LEVEL SECURITY policies accept system-worker writes cleanly.
type PgReviewEventWriter struct {
	db *database.Client
}

// NewPgReviewEventWriter constructs a Postgres writer for review_stream_events.
func NewPgReviewEventWriter(db *database.Client) *PgReviewEventWriter {
	if db == nil {
		return nil
	}
	return &PgReviewEventWriter{db: db}
}

// WriteReviewEvent inserts a review stream row inside a system transaction.
// Fails closed if neither organization_id (for private tenant reviews) nor is_public=true
// (for unauthenticated public try previews) is explicitly specified.
func (w *PgReviewEventWriter) WriteReviewEvent(ctx context.Context, rec ReviewEventRecord) error {
	if w == nil || w.db == nil {
		return fmt.Errorf("database client unavailable")
	}
	if rec.ReviewID == uuid.Nil {
		return fmt.Errorf("review stream event requires non-nil review_id")
	}
	if !rec.IsPublic && rec.OrganizationID == uuid.Nil {
		return fmt.Errorf("private review stream event requires organization_id")
	}
	if rec.IsPublic && rec.OrganizationID != uuid.Nil {
		return fmt.Errorf("public review stream event must not include organization_id")
	}

	var orgIDPtr *uuid.UUID
	if rec.OrganizationID != uuid.Nil {
		id := rec.OrganizationID
		orgIDPtr = &id
	}

	payload := rec.Payload
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	return w.db.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(
			ctx,
			`INSERT INTO review_stream_events (review_id, organization_id, is_public, event_type, stage, payload, created_at) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)`,
			rec.ReviewID,
			orgIDPtr,
			rec.IsPublic,
			rec.EventType,
			rec.Stage,
			string(payload),
			rec.CreatedAt,
		)
		return err
	})
}

type reviewMirrorScope struct {
	orgID    uuid.UUID
	isPublic bool
}

// NeonReviewMirror asynchronously buffers and writes StreamHub review events
// into Postgres (when Neon Realtime is enabled) without blocking Redis/SSE delivery.
type NeonReviewMirror struct {
	writer    ReviewEventWriter
	ch        chan ReviewEventRecord
	stopOnce  sync.Once
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	dropped   atomic.Uint64
	written   atomic.Uint64
	closed    atomic.Bool
	realtimeU string

	scopeMu sync.RWMutex
	scopes  map[uuid.UUID]reviewMirrorScope
}

// NewNeonReviewMirror starts a background mirror worker if writer and neonRealtimeURL are configured.
// Returns nil when either is absent so StreamHub incurs zero overhead when Neon Realtime is off.
func NewNeonReviewMirror(neonRealtimeURL string, writer ReviewEventWriter) *NeonReviewMirror {
	if writer == nil || !IsValidRealtimeURL(neonRealtimeURL) {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &NeonReviewMirror{
		writer:    writer,
		ch:        make(chan ReviewEventRecord, defaultMirrorQueueSize),
		cancel:    cancel,
		realtimeU: strings.TrimSpace(neonRealtimeURL),
		scopes:    make(map[uuid.UUID]reviewMirrorScope),
	}
	m.wg.Add(1)
	go m.worker(ctx)
	return m
}

// IsValidRealtimeURL returns true when NEON_REALTIME_URL is a valid wss:// (or ws:// local) endpoint.
func IsValidRealtimeURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return u.Scheme == "wss" || (u.Scheme == "ws" && (host == "127.0.0.1" || host == "localhost" || host == "::1"))
}

// RegisterReviewScope binds reviewID to either a tenant organization or explicit public preview scope.
func (m *NeonReviewMirror) RegisterReviewScope(reviewID, organizationID uuid.UUID, isPublic bool) {
	if m == nil || reviewID == uuid.Nil {
		return
	}
	m.scopeMu.Lock()
	defer m.scopeMu.Unlock()
	if m.scopes == nil {
		m.scopes = make(map[uuid.UUID]reviewMirrorScope)
	}
	m.scopes[reviewID] = reviewMirrorScope{orgID: organizationID, isPublic: isPublic}
}

// ClearReviewScope removes a finished reviewID scope entry cleanly.
func (m *NeonReviewMirror) ClearReviewScope(reviewID uuid.UUID) {
	if m == nil || reviewID == uuid.Nil {
		return
	}
	m.scopeMu.Lock()
	defer m.scopeMu.Unlock()
	delete(m.scopes, reviewID)
}

// MirrorScopedReviewEvent enqueues a tenant- or public-scoped event non-blockingly for Postgres persistence.
func (m *NeonReviewMirror) MirrorScopedReviewEvent(reviewID, organizationID uuid.UUID, isPublic bool, eventType, stage string, data any, createdAt time.Time) {
	if m == nil || m.closed.Load() || reviewID == uuid.Nil {
		return
	}
	if isPublic && organizationID != uuid.Nil {
		return
	}
	if !isPublic && organizationID == uuid.Nil {
		return
	}
	m.enqueueRecord(reviewID, organizationID, isPublic, eventType, stage, data, createdAt)
}

// MirrorReviewEvent enqueues an event non-blockingly for asynchronous Postgres persistence.
func (m *NeonReviewMirror) MirrorReviewEvent(reviewID uuid.UUID, eventType, stage string, data any, createdAt time.Time) {
	if m == nil || m.closed.Load() || reviewID == uuid.Nil {
		return
	}
	m.scopeMu.RLock()
	sc, ok := m.scopes[reviewID]
	m.scopeMu.RUnlock()
	var orgID uuid.UUID
	var isPublic bool
	if ok {
		orgID = sc.orgID
		isPublic = sc.isPublic
	}
	m.enqueueRecord(reviewID, orgID, isPublic, eventType, stage, data, createdAt)
}

func (m *NeonReviewMirror) enqueueRecord(reviewID, organizationID uuid.UUID, isPublic bool, eventType, stage string, data any, createdAt time.Time) {
	var rawPayload []byte
	if data != nil {
		if encoded, err := json.Marshal(data); err == nil {
			rawPayload = encoded
		}
	}
	if len(rawPayload) == 0 {
		rawPayload = []byte("{}")
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	rec := ReviewEventRecord{
		ReviewID:       reviewID,
		OrganizationID: organizationID,
		IsPublic:       isPublic,
		EventType:      eventType,
		Stage:          stage,
		Payload:        rawPayload,
		CreatedAt:      createdAt,
	}
	select {
	case m.ch <- rec:
	default:
		m.dropped.Add(1)
	}
}

func (m *NeonReviewMirror) worker(ctx context.Context) {
	defer m.wg.Done()
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case rec := <-m.ch:
					m.flushRecord(rec)
				default:
					return
				}
			}
		case rec := <-m.ch:
			m.flushRecord(rec)
		}
	}
}

func (m *NeonReviewMirror) flushRecord(rec ReviewEventRecord) {
	writeCtx, cancel := context.WithTimeout(context.Background(), defaultWriteTimeout)
	defer cancel()
	if err := m.writer.WriteReviewEvent(writeCtx, rec); err != nil {
		slog.Debug("Neon Realtime event mirror write warning", "review_id", rec.ReviewID, "error", err)
		return
	}
	m.written.Add(1)
}

// WrittenCount returns total mirrored events written so far.
func (m *NeonReviewMirror) WrittenCount() uint64 {
	if m == nil {
		return 0
	}
	return m.written.Load()
}

// DroppedCount returns total events dropped due to full backpressure buffer.
func (m *NeonReviewMirror) DroppedCount() uint64 {
	if m == nil {
		return 0
	}
	return m.dropped.Load()
}

// Close flushes queued events and stops the worker goroutine cleanly.
func (m *NeonReviewMirror) Close() {
	if m == nil {
		return
	}
	m.stopOnce.Do(func() {
		m.closed.Store(true)
		m.cancel()
		m.wg.Wait()
	})
}

// SealedQueryParam matches @neon/realtime parameter wire encoding.
type SealedQueryParam struct {
	TypeOID uint32
	Value   *string
}

// SealedCapability holds an AES-256-GCM Direct Compact JWE capability token compatible with @neon/realtime v0.2+.
type SealedCapability struct {
	Capability       string `json:"capability"`
	QueryFingerprint string `json:"queryFingerprint"`
	ExpiresAt        int64  `json:"expiresAt"` // Unix ms
}

// ParseRealtimeSecret decodes NEON_REALTIME_SECRET (`nrt_live_1` + base64url 32-byte key).
func ParseRealtimeSecret(secret string) ([]byte, error) {
	s := strings.TrimSpace(secret)
	if !strings.HasPrefix(s, neonSecretPrefix) {
		return nil, fmt.Errorf("invalid neon realtime secret prefix")
	}
	encoded := strings.TrimPrefix(s, neonSecretPrefix)
	key, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(key) != neonSecretKeyBytes {
		return nil, fmt.Errorf("invalid neon realtime secret key encoding")
	}
	return key, nil
}

// SealQueryToken mints a short-lived @neon/realtime v2 Compact-JWE capability token using AES-256-GCM.
func SealQueryToken(secret, databaseName, sqlQuery string, params ...SealedQueryParam) (*SealedCapability, error) {
	keyBytes, err := ParseRealtimeSecret(secret)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(databaseName) == "" {
		databaseName = "neondb"
	}

	type wireParam struct {
		TypeOID uint32  `json:"type_oid"`
		Value   *string `json:"value"`
	}
	wireParams := make([]wireParam, 0, len(params))
	for _, p := range params {
		if p.Value == nil {
			wireParams = append(wireParams, wireParam{TypeOID: p.TypeOID, Value: nil})
		} else {
			enc := base64.StdEncoding.EncodeToString([]byte(*p.Value))
			wireParams = append(wireParams, wireParam{TypeOID: p.TypeOID, Value: &enc})
		}
	}

	canonicalBytes, err := json.Marshal(struct {
		SQL        string      `json:"sql"`
		Parameters []wireParam `json:"parameters"`
	}{
		SQL:        sqlQuery,
		Parameters: wireParams,
	})
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte(fingerprintDomain))
	h.Write(canonicalBytes)
	fingerprint := hex.EncodeToString(h.Sum(nil))

	now := time.Now().UTC()
	iat := now.Unix()
	exp := now.Add(sealedQueryTTL).Unix()

	claims := map[string]any{
		"v":             2,
		"aud":           "realtime-proxy",
		"database":      databaseName,
		"error_details": "safe",
		"issuer": map[string]any{
			"sdk":          "@neon/realtime",
			"release_line": "0.2",
			"query_source": "custom",
		},
		"query_fingerprint": fingerprint,
		"sql":               sqlQuery,
		"parameters":        wireParams,
		"iat":               iat,
		"exp":               exp,
	}
	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		return nil, err
	}

	headerBytes, err := json.Marshal(map[string]any{
		"alg": "dir",
		"enc": "A256GCM",
		"v":   2,
	})
	if err != nil {
		return nil, err
	}
	encodedHeader := base64.RawURLEncoding.EncodeToString(headerBytes)

	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	iv := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, err
	}

	sealed := gcm.Seal(nil, iv, claimsBytes, []byte(encodedHeader))
	tagStart := len(sealed) - gcm.Overhead()
	ciphertext := sealed[:tagStart]
	tag := sealed[tagStart:]

	token := strings.Join([]string{
		encodedHeader,
		"",
		base64.RawURLEncoding.EncodeToString(iv),
		base64.RawURLEncoding.EncodeToString(ciphertext),
		base64.RawURLEncoding.EncodeToString(tag),
	}, ".")

	return &SealedCapability{
		Capability:       token,
		QueryFingerprint: fingerprint,
		ExpiresAt:        exp * 1000,
	}, nil
}
