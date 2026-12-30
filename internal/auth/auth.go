package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

// ═══════════════════════════════════════════════════════════════
// 1. CONTEXT KEYS & CLAIMS MODEL (Tenancy context & JWT claims)
// ═══════════════════════════════════════════════════════════════

type ContextKey string

const (
	WorkspaceContextKey ContextKey = "scandrix.workspace_id"
	AccountContextKey   ContextKey = "scandrix.account_profile"
	ClaimsContextKey    ContextKey = "scandrix.token_claims"
	APIKeyContextKey    ContextKey = "scandrix.is_api_key"
)

var (
	ErrInvalidToken = errors.New("invalid token format or signature")
	ErrTokenExpired = errors.New("token has expired")
)

const (
	// DefaultAccessTokenTTL defines the recommended 15-minute lifetime for JWT access tokens (OWASP ASVS V3.2.1).
	DefaultAccessTokenTTL = 15 * time.Minute
	// DefaultJWTIssuer identifies tokens minted by the ScanDrix authentication service (SEC-014).
	DefaultJWTIssuer = "scandrix"
	// DefaultJWTAudience restricts session JWT acceptance strictly to the ScanDrix API audience (SEC-014).
	DefaultJWTAudience = "scandrix-api"
)

// TokenClaims represents decoded claims from a verified JWT.
type TokenClaims struct {
	UserID      uuid.UUID       `json:"sub"`
	WorkspaceID uuid.UUID       `json:"ws"`
	Role        models.UserRole `json:"role"`
	Issuer      string          `json:"iss,omitempty"`
	Audience    string          `json:"aud,omitempty"`
	Email       string          `json:"email,omitempty"`
	Scopes      []string        `json:"scp,omitempty"`
	JTI         string          `json:"jti,omitempty"`
	IssuedAt    int64           `json:"iat"`
	ExpiresAt   int64           `json:"exp"`
	NotBefore   int64           `json:"nbf,omitempty"`
}

// WithAccountContext stores the account profile in request context.
func WithAccountContext(ctx context.Context, profile *models.AccountProfile) context.Context {
	return context.WithValue(ctx, AccountContextKey, profile)
}

// AccountProfileFromContext extracts the account profile from request context.
func AccountProfileFromContext(ctx context.Context) (*models.AccountProfile, bool) {
	val, ok := ctx.Value(AccountContextKey).(*models.AccountProfile)
	return val, ok
}

// WithClaimsContext stores verified JWT TokenClaims in request context.
func WithClaimsContext(ctx context.Context, claims *TokenClaims) context.Context {
	return context.WithValue(ctx, ClaimsContextKey, claims)
}

// ClaimsFromContext retrieves verified JWT TokenClaims from request context.
func ClaimsFromContext(ctx context.Context) (*TokenClaims, bool) {
	val, ok := ctx.Value(ClaimsContextKey).(*TokenClaims)
	return val, ok
}

// CallerEmail returns the authenticated caller's email address.
//
// Use this to scope a lookup to the calling principal. Anything that picks a
// tenant on a caller's behalf must be scoped this way: an unscoped
// "list everything" query hands one user another tenant's workspace.
func CallerEmail(ctx context.Context) (string, error) {
	profile, ok := AccountProfileFromContext(ctx)
	if !ok || profile == nil {
		return "", errors.New("no authenticated caller in context")
	}
	email := strings.TrimSpace(profile.Email)
	if email == "" {
		return "", errors.New("authenticated caller has no email")
	}
	return email, nil
}

// ═══════════════════════════════════════════════════════════════
// 2. AUTHENTICATOR INITIALIZATION & CONFIGURATION (JWT lifetime & verifiers)
// ═══════════════════════════════════════════════════════════════

// AuthenticatorConfig configures Ed25519 (EdDSA) signing, rotated verification
// public keys, and optional HS256 rollout compatibility.
type AuthenticatorConfig struct {
	JWTSecret          string
	PrivateKeyPEMOrRaw string
	KeyID              string
	PublicKeysRaw      string
	AllowLegacyHS256   bool
}

// Authenticator verifies API tokens, CLI keys, and JWT sessions.
type Authenticator struct {
	jwtSecret         []byte
	signingKey        ed25519.PrivateKey
	signingKID        string
	publicKeys        map[string]ed25519.PublicKey
	allowLegacyHS256  bool
	revocationChecker RevocationChecker
	identityValidator IdentityValidator
	apiKeyValidator   APIKeyValidator
	accessTokenTTL    time.Duration
}

// RevocationChecker verifies whether an access token has been revoked before expiration.
// Returns true if the token is revoked, false if valid.
type RevocationChecker func(ctx context.Context, userID uuid.UUID, issuedAt int64) bool

// IdentityValidator verifies and refreshes identity context against durable store,
// preventing stale privilege or deactivation bypass (AUDIT-ACCEPTANCE F02).
type IdentityValidator func(ctx context.Context, userID, workspaceID uuid.UUID) (*models.AccountProfile, error)

// APIKeyIdentity represents a verified workspace CLI/API key credential (`scandrix_...`).
type APIKeyIdentity struct {
	KeyID       uuid.UUID
	WorkspaceID uuid.UUID
	Name        string
	KeyPrefix   string
	Scopes      []string
}

// APIKeyValidator validates a SHA-256 hashed workspace API key against persistent storage.
type APIKeyValidator func(ctx context.Context, hashedKey string) (*APIKeyIdentity, error)

// NewAuthenticatorWithConfig initializes an Authenticator with Ed25519 (EdDSA)
// asymmetric signing and optional rotated verification keys / HS256 rollout compatibility.
func NewAuthenticatorWithConfig(cfg AuthenticatorConfig) (*Authenticator, error) {
	var signingKey ed25519.PrivateKey
	secretBytes := []byte(cfg.JWTSecret)

	if strings.TrimSpace(cfg.PrivateKeyPEMOrRaw) != "" {
		parsed, err := ParseEd25519PrivateKey(cfg.PrivateKeyPEMOrRaw)
		if err != nil {
			return nil, fmt.Errorf("auth: invalid JWT_PRIVATE_KEY: %w", err)
		}
		signingKey = parsed
	} else if len(secretBytes) > 0 {
		signingKey = DeriveEd25519KeyFromSecret(secretBytes, "scandrix:jwt:ed25519:v1")
	} else {
		ephemeral := make([]byte, 32)
		if _, err := rand.Read(ephemeral); err != nil {
			return nil, fmt.Errorf("auth: failed to generate secure ephemeral secret: %w", err)
		}
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("auth: failed to generate ephemeral Ed25519 keypair: %w", err)
		}
		secretBytes = ephemeral
		signingKey = priv
		slog.Warn("Authenticator initialized without JWT_PRIVATE_KEY or JWT_SECRET: generated ephemeral Ed25519 keypair (sessions invalidate on restart).")
	}

	signingPub, ok := signingKey.Public().(ed25519.PublicKey)
	if !ok || len(signingPub) != ed25519.PublicKeySize {
		return nil, errors.New("auth: invalid derived Ed25519 public key")
	}

	signingKID := strings.TrimSpace(cfg.KeyID)
	if signingKID == "" {
		signingKID = ComputeEd25519KID(signingPub)
	}

	pubKeys := make(map[string]ed25519.PublicKey)
	if strings.TrimSpace(cfg.PublicKeysRaw) != "" {
		parsedPubs, err := ParseEd25519PublicKeys(cfg.PublicKeysRaw)
		if err != nil {
			return nil, fmt.Errorf("auth: invalid JWT_PUBLIC_KEYS: %w", err)
		}
		for kid, pub := range parsedPubs {
			if kid == signingKID && !signingPub.Equal(pub) {
				return nil, fmt.Errorf("auth: JWT_PUBLIC_KEYS collides with active signing kid %q", signingKID)
			}
			pubKeys[kid] = pub
		}
	}
	pubKeys[signingKID] = signingPub

	return &Authenticator{
		jwtSecret:        secretBytes,
		signingKey:       signingKey,
		signingKID:       signingKID,
		publicKeys:       pubKeys,
		allowLegacyHS256: cfg.AllowLegacyHS256,
		accessTokenTTL:   DefaultAccessTokenTTL,
	}, nil
}

// NewAuthenticator initializes the auth service with default 15-minute access token TTL
// and Ed25519 (EdDSA) signing derived from jwtSecret (or an ephemeral Ed25519 keypair if empty).
func NewAuthenticator(jwtSecret string) *Authenticator {
	a, err := NewAuthenticatorWithConfig(AuthenticatorConfig{
		JWTSecret: jwtSecret,
	})
	if err != nil {
		panic(err)
	}
	return a
}

// SetAllowLegacyHS256 toggles acceptance of legacy HS256 tokens during migration.
func (a *Authenticator) SetAllowLegacyHS256(allow bool) {
	if a != nil {
		a.allowLegacyHS256 = allow
	}
}

// PublicJWKS returns the active and rotated Ed25519 public verification keys as a JWK Set.
func (a *Authenticator) PublicJWKS() JWKSet {
	if a == nil || len(a.publicKeys) == 0 {
		return JWKSet{Keys: []JWK{}}
	}
	kids := make([]string, 0, len(a.publicKeys))
	for kid := range a.publicKeys {
		if kid == a.signingKID {
			continue
		}
		kids = append(kids, kid)
	}
	sort.Strings(kids)

	keys := make([]JWK, 0, len(a.publicKeys))
	if pub, ok := a.publicKeys[a.signingKID]; ok {
		keys = append(keys, PublicKeyToJWK(a.signingKID, pub))
	}
	for _, kid := range kids {
		keys = append(keys, PublicKeyToJWK(kid, a.publicKeys[kid]))
	}
	return JWKSet{Keys: keys}
}

// SigningKeyID returns the active Ed25519 key identifier embedded in issued JWT headers.
func (a *Authenticator) SigningKeyID() string {
	if a == nil {
		return ""
	}
	return a.signingKID
}

// Keyfunc returns a golang-jwt/jwt Keyfunc enforcing EdDSA public-key lookup
// (plus optional legacy HS256 fallback when enabled) for sibling Go services.
func (a *Authenticator) Keyfunc() jwt.Keyfunc {
	return func(t *jwt.Token) (any, error) {
		if a == nil {
			return nil, ErrInvalidToken
		}
		switch t.Method.Alg() {
		case "EdDSA":
			kid, _ := t.Header["kid"].(string)
			pub, ok := a.resolvePublicKey(kid)
			if !ok {
				return nil, fmt.Errorf("%w: unknown key id", ErrInvalidToken)
			}
			return pub, nil
		case "HS256":
			if a.allowLegacyHS256 && len(a.jwtSecret) > 0 {
				return a.jwtSecret, nil
			}
			return nil, fmt.Errorf("%w: legacy HS256 disabled", ErrInvalidToken)
		default:
			return nil, fmt.Errorf("%w: unsupported signing algorithm %q", ErrInvalidToken, t.Method.Alg())
		}
	}
}

func (a *Authenticator) resolvePublicKey(kid string) (ed25519.PublicKey, bool) {
	if a == nil || len(a.publicKeys) == 0 {
		return nil, false
	}
	k := strings.TrimSpace(kid)
	if k != "" {
		pub, ok := a.publicKeys[k]
		return pub, ok
	}
	if a.signingKID != "" && len(a.publicKeys) == 1 {
		pub, ok := a.publicKeys[a.signingKID]
		return pub, ok
	}
	return nil, false
}

// SetAccessTokenTTL configures the access token lifetime.
func (a *Authenticator) SetAccessTokenTTL(ttl time.Duration) {
	if ttl > 0 {
		a.accessTokenTTL = ttl
	}
}

// AccessTokenTTL returns the configured access token lifetime.
func (a *Authenticator) AccessTokenTTL() time.Duration {
	if a == nil || a.accessTokenTTL <= 0 {
		return DefaultAccessTokenTTL
	}
	return a.accessTokenTTL
}

// AccessTokenExpiresIn returns the expiration in seconds (e.g. 900 for 15m).
func (a *Authenticator) AccessTokenExpiresIn() int64 {
	return int64(a.AccessTokenTTL().Seconds())
}

// DerivePurposeSecret derives a domain-separated signing secret via HMAC-SHA256
// so callers never reuse raw JWT signing keys directly for secondary tokens.
func DerivePurposeSecret(baseSecret, purpose string) string {
	if strings.TrimSpace(baseSecret) == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(baseSecret))
	mac.Write([]byte(purpose))
	return hex.EncodeToString(mac.Sum(nil))
}

// EmailChangeSecret returns a domain-separated signing secret derived from the
// authenticator's signing material without exposing raw key material.
func (a *Authenticator) EmailChangeSecret() string {
	if a == nil {
		return ""
	}
	if len(a.jwtSecret) > 0 {
		return DerivePurposeSecret(string(a.jwtSecret), "scandrix:email-change:v1")
	}
	if len(a.signingKey) >= ed25519.SeedSize {
		return DerivePurposeSecret(hex.EncodeToString(a.signingKey.Seed()), "scandrix:email-change:v1")
	}
	return ""
}

// PurposeSecret returns a domain-separated HMAC secret for internal secondary tokens
// (password reset, OAuth state binding, email verification) derived cleanly whether
// JWT_SECRET or JWT_PRIVATE_KEY was configured.
func (a *Authenticator) PurposeSecret(purpose string) string {
	if a == nil {
		return ""
	}
	if len(a.jwtSecret) > 0 {
		return DerivePurposeSecret(string(a.jwtSecret), purpose)
	}
	if len(a.signingKey) >= ed25519.SeedSize {
		return DerivePurposeSecret(hex.EncodeToString(a.signingKey.Seed()), purpose)
	}
	return ""
}

// SetRevocationChecker injects a revocation verification hook.
func (a *Authenticator) SetRevocationChecker(checker RevocationChecker) {
	a.revocationChecker = checker
}

// SetIdentityValidator injects a validator to recheck persisted user/workspace status and role.
func (a *Authenticator) SetIdentityValidator(validator IdentityValidator) {
	a.identityValidator = validator
}

// SetAPIKeyValidator injects a validator for workspace-scoped CLI/API keys (`scandrix_...`).
func (a *Authenticator) SetAPIKeyValidator(validator APIKeyValidator) {
	a.apiKeyValidator = validator
}

// IsAPIKeyToken reports whether token uses the opaque ScanDrix API key format (`scandrix_...`).
func IsAPIKeyToken(token string) bool {
	trimmed := strings.TrimSpace(token)
	return trimmed != "" && !strings.Contains(trimmed, ".") && strings.HasPrefix(trimmed, "scandrix_")
}

// ═══════════════════════════════════════════════════════════════
// 3. MULTI-TENANCY CONTEXT HELPERS (Tenant isolation & context propagation)
// ═══════════════════════════════════════════════════════════════

// WithWorkspaceContext stores the active workspace ID into the request context.
func WithWorkspaceContext(ctx context.Context, workspaceID uuid.UUID) context.Context {
	return context.WithValue(ctx, WorkspaceContextKey, workspaceID)
}

// WorkspaceFromContext retrieves the tenant ID, strictly enforcing tenancy isolation (Master Rule 4.3).
func WorkspaceFromContext(ctx context.Context) (uuid.UUID, error) {
	val := ctx.Value(WorkspaceContextKey)
	if val == nil {
		return uuid.Nil, errors.New("unauthenticated: no workspace context present")
	}
	id, ok := val.(uuid.UUID)
	if !ok || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid workspace context")
	}
	return id, nil
}

// ═══════════════════════════════════════════════════════════════
// 4. CRYPTOGRAPHIC TOKEN VERIFICATION (HS256 validation & replay checks)
// ═══════════════════════════════════════════════════════════════

// VerifyToken decodes and validates an Ed25519 (EdDSA) JWT (or legacy HS256 when enabled),
// verifying cryptographic signature, header algorithm pinning, kid lookup, and expiration.
func (a *Authenticator) VerifyToken(tokenString string) (*TokenClaims, error) {
	parts := strings.Split(tokenString, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidToken
	}

	headerB64 := parts[0]
	payloadB64 := parts[1]
	providedSigB64 := parts[2]

	// 1. Decode and pin JWT header algorithm to prevent algorithm confusion attacks (Master Rule 5.1)
	headerBytes, err := base64.RawURLEncoding.DecodeString(headerB64)
	if err != nil {
		return nil, ErrInvalidToken
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid,omitempty"`
	}
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return nil, ErrInvalidToken
	}

	signingInput := []byte(headerB64 + "." + payloadB64)
	switch header.Alg {
	case "EdDSA":
		pub, ok := a.resolvePublicKey(header.Kid)
		if !ok {
			return nil, ErrInvalidToken
		}
		sig, decErr := base64.RawURLEncoding.DecodeString(providedSigB64)
		if decErr != nil || len(sig) != ed25519.SignatureSize {
			return nil, ErrInvalidToken
		}
		if !ed25519.Verify(pub, signingInput, sig) {
			return nil, ErrInvalidToken
		}
	case "HS256":
		if !a.allowLegacyHS256 || len(a.jwtSecret) == 0 {
			return nil, fmt.Errorf("%w: unsupported signing algorithm '%s'", ErrInvalidToken, header.Alg)
		}
		mac := hmac.New(sha256.New, a.jwtSecret)
		mac.Write(signingInput)
		expectedSigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
		if subtle.ConstantTimeCompare([]byte(providedSigB64), []byte(expectedSigB64)) != 1 {
			return nil, ErrInvalidToken
		}
	default:
		return nil, fmt.Errorf("%w: unsupported signing algorithm '%s'", ErrInvalidToken, header.Alg)
	}

	// 4. Decode claims payload
	payloadBytes, err := base64.RawURLEncoding.DecodeString(payloadB64)
	if err != nil {
		return nil, ErrInvalidToken
	}

	var decodedPayload struct {
		TokenClaims
		TokenType string `json:"token_type,omitempty"`
	}
	if err := json.Unmarshal(payloadBytes, &decodedPayload); err != nil {
		return nil, ErrInvalidToken
	}
	if strings.TrimSpace(decodedPayload.TokenType) != "" {
		return nil, ErrInvalidToken
	}
	claims := decodedPayload.TokenClaims

	// 5. Enforce claims validation (Master Rule 5.1 & Token Security Audits)
	now := time.Now().Unix()

	// Expiration claim is strictly mandatory
	if claims.ExpiresAt <= 0 || now >= claims.ExpiresAt {
		return nil, ErrTokenExpired
	}

	// IssuedAt claim is strictly mandatory and cannot be in future
	if claims.IssuedAt <= 0 || claims.IssuedAt > now {
		return nil, ErrInvalidToken
	}

	// NotBefore claim if present cannot be in the future
	if claims.NotBefore > 0 && claims.NotBefore > now {
		return nil, ErrInvalidToken
	}

	// Issuer and Audience must match ScanDrix API expectations (SEC-014).
	if claims.Issuer != DefaultJWTIssuer {
		return nil, ErrInvalidToken
	}
	if claims.Audience != DefaultJWTAudience {
		return nil, ErrInvalidToken
	}

	// Subject (user ID) cannot be nil
	if claims.UserID == uuid.Nil {
		return nil, ErrInvalidToken
	}

	// Workspace ID cannot be nil
	if claims.WorkspaceID == uuid.Nil {
		return nil, ErrInvalidToken
	}

	// Role must be an authorized enum value
	switch strings.ToUpper(string(claims.Role)) {
	case string(models.RoleOwner), string(models.RoleAdmin), string(models.RoleMember), string(models.RoleViewer):
		// valid
	default:
		return nil, ErrInvalidToken
	}

	return &claims, nil
}

// ═══════════════════════════════════════════════════════════════
// 5. AUTHENTICATION MIDDLEWARE & EXTRACTION (Bearer, CLI keys & query tokens)
// ═══════════════════════════════════════════════════════════════

// Middleware creates an HTTP handler that enforces valid token or API key credentials.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := extractAuthToken(r)

		if token == "" {
			http.Error(w, `{"error":"unauthorized: missing authorization header"}`, http.StatusUnauthorized)
			return
		}

		// Workspace API keys (`scandrix_...`) resolve to least-privilege Member context
		// after verifying active hash + expiry against team_cli_key.
		if IsAPIKeyToken(token) {
			if a.apiKeyValidator == nil {
				http.Error(w, `{"error":"unauthorized: invalid or expired token"}`, http.StatusUnauthorized)
				return
			}
			ident, kErr := a.apiKeyValidator(r.Context(), HashAPIKey(token))
			if kErr != nil || ident == nil || ident.KeyID == uuid.Nil || ident.WorkspaceID == uuid.Nil {
				slog.Debug("API key verification failed", "error", kErr)
				http.Error(w, `{"error":"unauthorized: invalid or expired API key"}`, http.StatusUnauthorized)
				return
			}
			profile := &models.AccountProfile{
				ID:          ident.KeyID,
				WorkspaceID: ident.WorkspaceID,
				DisplayName: ident.Name,
				Role:        models.RoleMember,
			}
			claims := &TokenClaims{
				UserID:      ident.KeyID,
				WorkspaceID: ident.WorkspaceID,
				Role:        models.RoleMember,
				Scopes:      ident.Scopes,
				Issuer:      DefaultJWTIssuer,
				Audience:    DefaultJWTAudience,
			}
			ctx := WithWorkspaceContext(r.Context(), profile.WorkspaceID)
			ctx = WithAccountContext(ctx, profile)
			ctx = WithClaimsContext(ctx, claims)
			ctx = context.WithValue(ctx, APIKeyContextKey, true)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		// Cryptographic JWT signature and expiration verification (Master Rule 5.1)
		claims, err := a.VerifyToken(token)
		if err != nil {
			slog.Debug("JWT verification failed", "error", err)
			http.Error(w, `{"error":"unauthorized: invalid or expired token"}`, http.StatusUnauthorized)
			return
		}

		// Verify against revocation store (RFC 6749 / ASVS V3.5.3)
		if a.revocationChecker != nil && a.revocationChecker(r.Context(), claims.UserID, claims.IssuedAt) {
			slog.Warn("Rejected revoked token", "user_id", claims.UserID)
			http.Error(w, `{"error":"unauthorized: session has been revoked"}`, http.StatusUnauthorized)
			return
		}

		profile := &models.AccountProfile{
			ID:          claims.UserID,
			WorkspaceID: claims.WorkspaceID,
			Email:       claims.Email,
			Role:        claims.Role,
		}
		if a.identityValidator != nil {
			liveProfile, err := a.identityValidator(r.Context(), claims.UserID, claims.WorkspaceID)
			if err != nil {
				slog.Warn("Rejected inactive or modified identity", "user_id", claims.UserID, "error", err)
				http.Error(w, `{"error":"unauthorized: account or workspace is inactive or suspended"}`, http.StatusUnauthorized)
				return
			}
			if liveProfile != nil {
				profile = liveProfile
			}
		}

		ctx := WithWorkspaceContext(r.Context(), profile.WorkspaceID)
		ctx = WithAccountContext(ctx, profile)
		ctx = WithClaimsContext(ctx, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func extractAuthToken(r *http.Request) string {
	// 1. Authorization: Bearer <token>
	if authHeader := r.Header.Get("Authorization"); strings.HasPrefix(authHeader, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
	} else if strings.HasPrefix(authHeader, "Bearer") {
		return strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer"))
	}

	// 2. X-Team-Key header (ScanDrix CLI standard)
	if k := r.Header.Get("X-Team-Key"); k != "" {
		return strings.TrimSpace(k)
	}

	// 3. X-API-Key header
	if k := r.Header.Get("X-API-Key"); k != "" {
		return strings.TrimSpace(k)
	}

	// 4. X-Workspace-Key header
	if k := r.Header.Get("X-Workspace-Key"); k != "" {
		return strings.TrimSpace(k)
	}

	// 5. Query parameter token: strictly restricted to SSE streams and WebSocket handshakes
	// where browser-native APIs (EventSource/WebSocket) cannot attach custom Authorization headers.
	if q := r.URL.Query().Get("token"); q != "" {
		p := strings.ToLower(strings.TrimRight(r.URL.Path, "/"))
		if strings.HasSuffix(p, "/events") || strings.HasSuffix(p, "/stream") || strings.HasSuffix(p, "/sse") || strings.HasSuffix(p, "/ws") {
			return strings.TrimSpace(q)
		}
	}

	return ""
}

// HashAPIKey generates a SHA-256 hash of an API key for safe database storage.
func HashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// ConstantTimeCompare prevents timing attacks when checking tokens.
func ConstantTimeCompare(provided, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

// ═══════════════════════════════════════════════════════════════
// 6. ROLE ACCESS CONTROL & POLICY GUARDS (Least privilege enforcement)
// ═══════════════════════════════════════════════════════════════

// roleLevel returns numeric rank for hierarchical RBAC comparison.
func roleLevel(r models.UserRole) int {
	switch strings.ToUpper(strings.TrimSpace(string(r))) {
	case string(models.RoleOwner):
		return 4
	case string(models.RoleAdmin):
		return 3
	case string(models.RoleMember):
		return 2
	case string(models.RoleViewer):
		return 1
	default:
		return 0
	}
}

// IsAPIKeyRequest reports whether the current request authenticated with an opaque scandrix_ API key.
func IsAPIKeyRequest(ctx context.Context) bool {
	v, ok := ctx.Value(APIKeyContextKey).(bool)
	return ok && v
}

// EnforceTokenScopes restricts scoped tokens and API keys to the resource/action scopes they carry.
// Unscoped human JWTs pass through untouched; API keys are always barred from managing /api-keys.
func EnforceTokenScopes(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seg := firstAPIRouteSegment(r.URL.Path)
		isAPIKey := IsAPIKeyRequest(r.Context())
		if isAPIKey && seg == "api-keys" {
			http.Error(w, `{"error":"forbidden: API keys cannot manage API keys"}`, http.StatusForbidden)
			return
		}
		claims, ok := ClaimsFromContext(r.Context())
		if !ok || claims == nil || len(claims.Scopes) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		if !tokenScopesAllowRequest(claims.Scopes, seg, r.Method) {
			http.Error(w, `{"error":"forbidden: token scope does not permit this operation"}`, http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func firstAPIRouteSegment(rawPath string) string {
	p := strings.ToLower(strings.TrimSpace(rawPath))
	for _, prefix := range []string{"/api/v1/", "/v1/", "/api/"} {
		if strings.HasPrefix(p, prefix) {
			p = strings.TrimPrefix(p, prefix)
			break
		}
	}
	p = strings.TrimLeft(p, "/")
	if idx := strings.IndexByte(p, '/'); idx >= 0 {
		return p[:idx]
	}
	return p
}

func tokenScopesAllowRequest(scopes []string, seg, method string) bool {
	switch seg {
	case "", "api-keys", "billing", "credits", "sso-config", "scim-config",
		"workspaces", "organization-parameters", "teams", "team", "license", "invitations":
		return false
	}

	requiredRes := ""
	altRes := ""
	switch seg {
	case "reviews", "pull-requests", "code-review", "business-logic",
		"reports", "analytics", "usage", "plans", "capabilities", "cockpit", "executions", "dora":
		requiredRes = "review"
	case "ide":
		requiredRes = "ide"
		altRes = "review"
	case "triage":
		requiredRes = "triage"
	case "verify":
		requiredRes = "verify"
	case "security":
		requiredRes = "security"
	case "rules", "drixy-rules", "kody-rules", "automations", "skills":
		requiredRes = "rules"
	case "mcp":
		requiredRes = "mcp"
	default:
		return false
	}

	needWrite := method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
	for _, raw := range scopes {
		s := strings.ToLower(strings.TrimSpace(raw))
		res, action, ok := strings.Cut(s, ":")
		if !ok || res == "" || action == "" {
			continue
		}
		res = normalizeScopeResource(res)
		if res != requiredRes && (altRes == "" || res != altRes) {
			continue
		}
		if action == "write" || (!needWrite && action == "read") {
			return true
		}
	}
	return false
}

func normalizeScopeResource(res string) string {
	switch res {
	case "reviews":
		return "review"
	default:
		return res
	}
}

// RoleGuard ensures the authenticated user possesses at least the required authorization level.
func RoleGuard(requiredRole models.UserRole, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		profile, ok := r.Context().Value(AccountContextKey).(*models.AccountProfile)
		if !ok || profile == nil {
			// Always deny when no profile is present — a workspace-only
			// context without a profile has no role to check against.
			http.Error(w, `{"error":"forbidden: insufficient access"}`, http.StatusForbidden)
			return
		}

		if roleLevel(profile.Role) < roleLevel(requiredRole) {
			http.Error(w, `{"error":"forbidden: role does not satisfy policy"}`, http.StatusForbidden)
			return
		}

		next(w, r)
	}
}

// ═══════════════════════════════════════════════════════════════
// 7. SECURE TOKEN ISSUANCE & KEY GENERATION (Access/refresh tokens & API keys)
// ═══════════════════════════════════════════════════════════════

// GenerateToken issues a signed access token containing tenant and user claims (expires in 24h).
func (a *Authenticator) GenerateToken(userID, wsID uuid.UUID, role models.UserRole) (string, error) {
	return a.GenerateTokenWithEmail(userID, wsID, role, "")
}

// GenerateTokenWithEmail issues an Ed25519 (EdDSA) signed access token embedding the user's verified email.
func (a *Authenticator) GenerateTokenWithEmail(userID, wsID uuid.UUID, role models.UserRole, email string) (string, error) {
	return a.GenerateTokenWithScopes(userID, wsID, role, email, nil)
}

// GenerateTokenWithScopes issues an Ed25519 (EdDSA) signed access token embedding optional OAuth scopes (`scp`).
func (a *Authenticator) GenerateTokenWithScopes(userID, wsID uuid.UUID, role models.UserRole, email string, scopes []string) (string, error) {
	if a == nil || len(a.signingKey) != ed25519.PrivateKeySize {
		return "", errors.New("auth: signing key not initialized")
	}
	headerObj := struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid,omitempty"`
	}{
		Alg: "EdDSA",
		Typ: "JWT",
		Kid: a.signingKID,
	}
	headerBytes, err := json.Marshal(headerObj)
	if err != nil {
		return "", fmt.Errorf("failed marshaling jwt header: %w", err)
	}
	header := base64.RawURLEncoding.EncodeToString(headerBytes)
	ttl := a.AccessTokenTTL()
	now := time.Now().UTC()

	var scp []string
	if len(scopes) > 0 {
		scp = make([]string, len(scopes))
		copy(scp, scopes)
	}
	claims := TokenClaims{
		UserID:      userID,
		WorkspaceID: wsID,
		Role:        role,
		Issuer:      DefaultJWTIssuer,
		Audience:    DefaultJWTAudience,
		Email:       email,
		Scopes:      scp,
		IssuedAt:    now.Unix(),
		ExpiresAt:   now.Add(ttl).Unix(),
	}

	payloadBytes, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("failed marshaling jwt claims: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)

	sig := ed25519.Sign(a.signingKey, []byte(header+"."+payload))
	sigB64 := base64.RawURLEncoding.EncodeToString(sig)

	return header + "." + payload + "." + sigB64, nil
}

// GenerateTokenPair issues a short-lived access token along with a cryptographically secure random refresh token.
func (a *Authenticator) GenerateTokenPair(userID, wsID uuid.UUID, role models.UserRole) (accessToken, refreshToken string, err error) {
	return a.GenerateTokenPairWithEmail(userID, wsID, role, "")
}

// GenerateTokenPairWithEmail issues an access token with email claim and a refresh token.
func (a *Authenticator) GenerateTokenPairWithEmail(userID, wsID uuid.UUID, role models.UserRole, email string) (accessToken, refreshToken string, err error) {
	accessToken, err = a.GenerateTokenWithEmail(userID, wsID, role, email)
	if err != nil {
		return "", "", err
	}

	randomBytes := make([]byte, 32)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", "", fmt.Errorf("failed generating refresh token: %w", err)
	}
	refreshToken = hex.EncodeToString(randomBytes)

	return accessToken, refreshToken, nil
}

// GenerateAPIKey creates a cryptographically secure random CLI API key with the scandrix_ prefix.
func GenerateAPIKey() (plainKey, hashedKey string, err error) {
	bytes := make([]byte, 24)
	if _, err := rand.Read(bytes); err != nil {
		return "", "", err
	}
	plainKey = "scandrix_" + hex.EncodeToString(bytes)
	hashedKey = HashAPIKey(plainKey)
	return plainKey, hashedKey, nil
}
