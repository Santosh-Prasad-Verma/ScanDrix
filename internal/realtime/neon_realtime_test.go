package realtime

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type mockReviewWriter struct {
	mu      sync.Mutex
	records []ReviewEventRecord
}

func (m *mockReviewWriter) WriteReviewEvent(_ context.Context, rec ReviewEventRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, rec)
	return nil
}

func TestNeonReviewMirror_AsyncNonBlockingAndFlush(t *testing.T) {
	writer := &mockReviewWriter{}
	mirror := NewNeonReviewMirror("wss://ep-demo.rt.c-5.ap-southeast-1.aws.neon.tech/", writer)
	if mirror == nil {
		t.Fatalf("expected non-nil mirror for valid wss:// url")
	}

	rid := uuid.New()
	mirror.MirrorReviewEvent(rid, "stage_started", "AI_SYNTHESIS", map[string]string{"title": "PR #1"}, time.Now())
	mirror.MirrorReviewEvent(rid, "stage_completed", "AI_SYNTHESIS", map[string]int{"findings": 2}, time.Now())
	mirror.Close()

	if writer.records == nil || len(writer.records) != 2 {
		t.Fatalf("expected 2 flushed records, got %d", len(writer.records))
	}
	if mirror.WrittenCount() != 2 || mirror.DroppedCount() != 0 {
		t.Fatalf("unexpected mirror stats: written=%d dropped=%d", mirror.WrittenCount(), mirror.DroppedCount())
	}
}

func TestNeonReviewMirror_FailOpenWhenUnconfiguredOrInvalidURL(t *testing.T) {
	if m := NewNeonReviewMirror("", &mockReviewWriter{}); m != nil {
		t.Fatalf("expected nil mirror when url empty")
	}
	if m := NewNeonReviewMirror("ws://remote.attacker.test/", &mockReviewWriter{}); m != nil {
		t.Fatalf("expected nil mirror for non-TLS remote ws:// url")
	}
}

func TestSealQueryToken_AES256GCMDirectJWE(t *testing.T) {
	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		t.Fatal(err)
	}
	secret := "nrt_live_1" + base64.RawURLEncoding.EncodeToString(rawKey)
	paramVal := "11111111-1111-1111-1111-111111111111"

	capTok, err := SealQueryToken(secret, "neondb", "SELECT id FROM review_stream_events WHERE review_id = $1", SealedQueryParam{
		TypeOID: 2950,
		Value:   &paramVal,
	})
	if err != nil {
		t.Fatalf("SealQueryToken failed: %v", err)
	}
	parts := strings.Split(capTok.Capability, ".")
	if len(parts) != 5 || parts[1] != "" {
		t.Fatalf("expected 5-part Direct Compact JWE, got %d parts", len(parts))
	}

	// Decrypt and verify claims match @neon/realtime v2 schema
	block, err := aes.NewCipher(rawKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	iv, _ := base64.RawURLEncoding.DecodeString(parts[2])
	ct, _ := base64.RawURLEncoding.DecodeString(parts[3])
	tag, _ := base64.RawURLEncoding.DecodeString(parts[4])
	sealed := append(ct, tag...)
	plain, err := gcm.Open(nil, iv, sealed, []byte(parts[0]))
	if err != nil {
		t.Fatalf("failed decrypting JWE token: %v", err)
	}

	var claims map[string]any
	if err := json.Unmarshal(plain, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["aud"] != "realtime-proxy" || claims["query_fingerprint"] != capTok.QueryFingerprint {
		t.Fatalf("unexpected decrypted claims: %+v", claims)
	}
}
