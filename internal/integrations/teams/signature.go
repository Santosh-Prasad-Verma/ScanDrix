package teams

import (
	"context"
	"crypto/hmac"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	"github.com/scandrix/backend/internal/netguard"
)

const botFrameworkOpenIDKeysURL = "https://login.botframework.com/v1/.well-known/keys"

var (
	jwksMu        sync.RWMutex
	jwksKeys      = map[string]*rsa.PublicKey{}
	jwksExpiresAt time.Time
)

// VerifyTeamsAuth checks authorization header or HMAC signature for incoming Teams bot invocations,
// supporting Bot Framework OIDC RS256 Bearer JWTs when MICROSOFT_APP_ID is configured as well as HMAC/secret auth.
func VerifyTeamsAuth(secret string, authHeader string, body []byte) error {
	appID := strings.TrimSpace(os.Getenv("MICROSOFT_APP_ID"))
	if appID == "" {
		appID = strings.TrimSpace(os.Getenv("TEAMS_APP_ID"))
	}
	return VerifyTeamsAuthWithContext(context.Background(), secret, appID, authHeader, body)
}

// VerifyTeamsAuthWithContext verifies either Azure Bot Framework OIDC JWTs or Outgoing Webhook HMAC / Bearer secret.
func VerifyTeamsAuthWithContext(ctx context.Context, secret, microsoftAppID, authHeader string, body []byte) error {
	if strings.TrimSpace(authHeader) == "" {
		return fmt.Errorf("missing authorization header")
	}

	// 1. Outgoing Webhook HMAC-SHA256 signature format: "HMAC <base64-or-hex>"
	if strings.HasPrefix(authHeader, "HMAC ") && strings.TrimSpace(secret) != "" {
		sig := strings.TrimSpace(strings.TrimPrefix(authHeader, "HMAC "))
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		sum := mac.Sum(nil)
		expectedHex := hex.EncodeToString(sum)
		expectedB64 := base64.StdEncoding.EncodeToString(sum)
		if hmac.Equal([]byte(sig), []byte(expectedHex)) || hmac.Equal([]byte(sig), []byte(expectedB64)) {
			return nil
		}
	}

	// 2. Bearer token: check static shared secret first (if configured), otherwise verify Bot Framework OIDC JWT
	if strings.HasPrefix(authHeader, "Bearer ") {
		token := strings.TrimSpace(strings.TrimPrefix(authHeader, "Bearer "))
		if strings.TrimSpace(secret) != "" && subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
			return nil
		}
		if microsoftAppID != "" && strings.Count(token, ".") == 2 {
			if err := verifyBotFrameworkJWT(ctx, microsoftAppID, token); err == nil {
				return nil
			} else {
				return err
			}
		}
	}

	if strings.TrimSpace(secret) == "" && microsoftAppID == "" {
		return fmt.Errorf("teams webhook secret or MICROSOFT_APP_ID is not configured")
	}

	// 3. Direct constant-time match
	if strings.TrimSpace(secret) != "" && subtle.ConstantTimeCompare([]byte(authHeader), []byte(secret)) == 1 {
		return nil
	}

	return fmt.Errorf("teams authorization validation failed")
}

func verifyBotFrameworkJWT(ctx context.Context, appID, rawJWT string) error {
	keys, err := loadBotFrameworkJWKS(ctx)
	if err != nil {
		return fmt.Errorf("failed loading botframework JWKS: %w", err)
	}
	parsed, err := jwt.Parse(rawJWT, func(tok *jwt.Token) (any, error) {
		if _, ok := tok.Method.(*jwt.SigningMethodRSA); !ok {
			return nil, fmt.Errorf("unexpected signing method %v", tok.Header["alg"])
		}
		kid, _ := tok.Header["kid"].(string)
		pub, ok := keys[kid]
		if !ok {
			return nil, fmt.Errorf("unknown botframework signing kid %q", kid)
		}
		return pub, nil
	}, jwt.WithAudience(appID), jwt.WithIssuer("https://api.botframework.com"), jwt.WithExpirationRequired())
	if err != nil || !parsed.Valid {
		return fmt.Errorf("invalid botframework bearer JWT: %w", err)
	}
	return nil
}

func loadBotFrameworkJWKS(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	jwksMu.RLock()
	if time.Now().Before(jwksExpiresAt) && len(jwksKeys) > 0 {
		cached := jwksKeys
		jwksMu.RUnlock()
		return cached, nil
	}
	jwksMu.RUnlock()

	if _, err := netguard.Validate(botFrameworkOpenIDKeysURL, netguard.Options{AllowHostSuffix: "botframework.com", BlockPrivateNetworks: true}); err != nil {
		return nil, err
	}
	client := netguard.NewClient(10, netguard.Options{BlockPrivateNetworks: true})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, botFrameworkOpenIDKeysURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("jwks HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	out := make(map[string]*rsa.PublicKey, len(payload.Keys))
	for _, k := range payload.Keys {
		if k.Kty != "RSA" || k.Kid == "" || k.N == "" || k.E == "" {
			continue
		}
		nb, errN := base64.RawURLEncoding.DecodeString(k.N)
		eb, errE := base64.RawURLEncoding.DecodeString(k.E)
		if errN != nil || errE != nil {
			continue
		}
		expInt := new(big.Int).SetBytes(eb).Int64()
		if expInt <= 0 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{
			N: new(big.Int).SetBytes(nb),
			E: int(expInt),
		}
	}
	jwksMu.Lock()
	jwksKeys = out
	jwksExpiresAt = time.Now().Add(1 * time.Hour)
	jwksMu.Unlock()
	return out, nil
}
