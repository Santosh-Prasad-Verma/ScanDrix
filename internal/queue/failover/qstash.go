package failover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const defaultQStashURL = "https://qstash.upstash.io"

// QStashConfig configures Upstash QStash HTTP publishing and callback signature verification.
type QStashConfig struct {
	URL               string
	Token             string
	CallbackURL       string
	CurrentSigningKey string
	NextSigningKey    string
	HTTPClient        *http.Client
}

// QStashClient publishes delayed/retried HTTP jobs to Upstash QStash v2.
type QStashClient struct {
	baseURL     string
	token       string
	callbackURL string
	httpClient  *http.Client
}

// NewQStashClient constructs a QStash v2 HTTP publisher.
func NewQStashClient(cfg QStashConfig) *QStashClient {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
	if baseURL == "" {
		baseURL = defaultQStashURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &QStashClient{
		baseURL:     baseURL,
		token:       strings.TrimSpace(cfg.Token),
		callbackURL: strings.TrimSpace(cfg.CallbackURL),
		httpClient:  client,
	}
}

// Publish sends an Envelope to QStash /v2/publish/{callbackURL}.
func (c *QStashClient) Publish(ctx context.Context, env Envelope) error {
	if c.token == "" || c.callbackURL == "" {
		return fmt.Errorf("qstash token or callback URL not configured")
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal qstash envelope: %w", err)
	}

	target := c.baseURL + "/v2/publish/" + c.callbackURL
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("create qstash request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Upstash-Retries", "3")
	if env.ID != "" {
		req.Header.Set("Upstash-Deduplication-Id", env.ID)
	}
	if env.DelayMs > 0 {
		delaySec := env.DelayMs / 1000
		if delaySec <= 0 {
			delaySec = 1
		}
		req.Header.Set("Upstash-Delay", fmt.Sprintf("%ds", delaySec))
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("qstash publish rejected (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// QStashProvider implements Fallback #4 using Upstash QStash.
type QStashProvider struct {
	client *QStashClient
}

// NewQStashProvider returns nil unless QSTASH_TOKEN and QSTASH_CALLBACK_URL are set.
func NewQStashProvider(cfg QStashConfig) *QStashProvider {
	if strings.TrimSpace(cfg.Token) == "" || strings.TrimSpace(cfg.CallbackURL) == "" {
		return nil
	}
	return &QStashProvider{
		client: NewQStashClient(cfg),
	}
}

func (p *QStashProvider) Name() string {
	return "upstash_qstash"
}

func (p *QStashProvider) Publish(ctx context.Context, env Envelope) error {
	return p.client.Publish(ctx, env)
}

// qstashClaims captures standard JWT fields plus QStash's SHA-256 base64url body claim.
type qstashClaims struct {
	Body string `json:"body"`
	jwt.RegisteredClaims
}

// QStashVerifier verifies incoming Upstash-Signature JWTs + SHA-256 body hashes.
// It fails closed when neither signing key is configured.
type QStashVerifier struct {
	currentKey          string
	nextKey             string
	expectedCallbackURL string
}

// NewQStashVerifier creates a verifier using QSTASH_CURRENT_SIGNING_KEY and QSTASH_NEXT_SIGNING_KEY.
func NewQStashVerifier(currentKey, nextKey, expectedCallbackURL string) *QStashVerifier {
	return &QStashVerifier{
		currentKey:          strings.TrimSpace(currentKey),
		nextKey:             strings.TrimSpace(nextKey),
		expectedCallbackURL: strings.TrimSpace(expectedCallbackURL),
	}
}

// Configured reports whether at least one QStash signing key is present.
func (v *QStashVerifier) Configured() bool {
	return v != nil && (v.currentKey != "" || v.nextKey != "")
}

// Verify checks signature (current key, rotating to next key), issuer=="Upstash",
// expiry/nbf, optional destination subject match, and SHA-256 base64url body digest.
func (v *QStashVerifier) Verify(signatureHeader string, rawBody []byte) error {
	if !v.Configured() {
		return fmt.Errorf("qstash signing keys not configured (fail closed)")
	}
	sig := strings.TrimSpace(signatureHeader)
	if sig == "" {
		return fmt.Errorf("missing Upstash-Signature header")
	}

	keys := make([]string, 0, 2)
	if v.currentKey != "" {
		keys = append(keys, v.currentKey)
	}
	if v.nextKey != "" && v.nextKey != v.currentKey {
		keys = append(keys, v.nextKey)
	}

	var parsedToken *jwt.Token
	var claims qstashClaims
	var lastErr error
	for _, key := range keys {
		var c qstashClaims
		tok, err := jwt.ParseWithClaims(
			sig,
			&c,
			func(t *jwt.Token) (any, error) {
				if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok || t.Method.Alg() != jwt.SigningMethodHS256.Alg() {
					return nil, fmt.Errorf("unexpected signing method: %s", t.Method.Alg())
				}
				return []byte(key), nil
			},
			jwt.WithIssuer("Upstash"),
			jwt.WithLeeway(5*time.Second),
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		)
		if err == nil && tok != nil && tok.Valid {
			parsedToken = tok
			claims = c
			break
		}
		lastErr = err
	}
	if parsedToken == nil {
		if lastErr != nil {
			return fmt.Errorf("invalid Upstash-Signature: %w", lastErr)
		}
		return fmt.Errorf("invalid Upstash-Signature")
	}

	if v.expectedCallbackURL != "" && claims.Subject != "" && claims.Subject != v.expectedCallbackURL {
		return fmt.Errorf("qstash signature subject mismatch: got %q", claims.Subject)
	}

	sum := sha256.Sum256(rawBody)
	expectedBodyHash := base64.RawURLEncoding.EncodeToString(sum[:])
	// Compare both unpadded (RFC 4648 base64url per Upstash spec) and padded defensively.
	actualHash := strings.TrimRight(claims.Body, "=")
	if subtle.ConstantTimeCompare([]byte(expectedBodyHash), []byte(actualHash)) != 1 {
		return fmt.Errorf("qstash request body SHA-256 mismatch")
	}
	return nil
}

// NewQStashHTTPHandler returns an authenticated HTTP handler for QStash push callbacks.
func NewQStashHTTPHandler(verifier *QStashVerifier, handler EnvelopeHandler, logger *slog.Logger) http.HandlerFunc {
	if logger == nil {
		logger = slog.Default()
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		if verifier == nil || !verifier.Configured() {
			http.Error(w, `{"error":"qstash receiver not configured"}`, http.StatusServiceUnavailable)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, `{"error":"failed reading request body"}`, http.StatusBadRequest)
			return
		}

		if err := verifier.Verify(r.Header.Get("Upstash-Signature"), rawBody); err != nil {
			logger.Warn("Rejected QStash callback with invalid signature", "error", err)
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		env, ok := UnwrapEnvelope(rawBody, "")
		if !ok || (env.Topic == "" && env.Exchange == "") {
			http.Error(w, `{"error":"invalid queue envelope"}`, http.StatusBadRequest)
			return
		}
		if handler == nil {
			http.Error(w, `{"error":"no dispatcher configured"}`, http.StatusServiceUnavailable)
			return
		}
		if err := handler(r.Context(), env); err != nil {
			logger.Error("Failed dispatching QStash envelope", "topic", env.Topic, "envelope_id", env.ID, "error", err)
			http.Error(w, `{"error":"dispatch failed"}`, http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
}
