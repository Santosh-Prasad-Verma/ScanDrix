package auth

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// JWK represents a public RFC 7517 / RFC 8037 Ed25519 JSON Web Key.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Alg string `json:"alg"`
	Use string `json:"use,omitempty"`
	Kid string `json:"kid"`
	X   string `json:"x"`
}

// JWKSet represents a public JSON Web Key Set exposed at /.well-known/jwks.json.
type JWKSet struct {
	Keys []JWK `json:"keys"`
}

// ComputeEd25519KID computes a deterministic URL-safe RFC 7638 thumbprint Key ID
// for an Ed25519 public key.
func ComputeEd25519KID(pub ed25519.PublicKey) string {
	if len(pub) != ed25519.PublicKeySize {
		return ""
	}
	x := base64.RawURLEncoding.EncodeToString(pub)
	// Canonical RFC 7638 JSON object with lexicographically sorted members.
	canonical := fmt.Sprintf(`{"crv":"Ed25519","kty":"OKP","x":"%s"}`, x)
	sum := sha256.Sum256([]byte(canonical))
	return base64.RawURLEncoding.EncodeToString(sum[:16])
}

// PublicKeyToJWK serializes an Ed25519 public key into a public RFC 8037 JWK.
func PublicKeyToJWK(kid string, pub ed25519.PublicKey) JWK {
	k := strings.TrimSpace(kid)
	if k == "" {
		k = ComputeEd25519KID(pub)
	}
	return JWK{
		Kty: "OKP",
		Crv: "Ed25519",
		Alg: "EdDSA",
		Use: "sig",
		Kid: k,
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

// DeriveEd25519KeyFromSecret deterministically derives a domain-separated Ed25519
// signing keypair from secret bytes using HMAC-SHA256.
func DeriveEd25519KeyFromSecret(secret []byte, domain string) ed25519.PrivateKey {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(domain))
	seed := mac.Sum(nil)
	return ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize])
}

// ParseEd25519PrivateKey parses an Ed25519 private key from PKCS#8 PEM,
// base64/base64url PKCS#8/raw bytes (32-byte seed or 64-byte key), or hex seed/key.
func ParseEd25519PrivateKey(raw string) (ed25519.PrivateKey, error) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\n`, "\n"))
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 private key")
	}

	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 private key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKCS8 Ed25519 private key: %w", err)
		}
		switch k := parsed.(type) {
		case ed25519.PrivateKey:
			out := make(ed25519.PrivateKey, len(k))
			copy(out, k)
			return out, nil
		case *ed25519.PrivateKey:
			if k == nil {
				return nil, errors.New("nil Ed25519 private key")
			}
			out := make(ed25519.PrivateKey, len(*k))
			copy(out, *k)
			return out, nil
		default:
			return nil, fmt.Errorf("expected Ed25519 private key in PEM, got %T", parsed)
		}
	}

	if hexBytes, err := hex.DecodeString(trimmed); err == nil {
		return ed25519PrivateFromBytes(hexBytes)
	}

	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		if b, err := enc.DecodeString(trimmed); err == nil {
			return ed25519PrivateFromBytes(b)
		}
	}

	return nil, errors.New("unsupported Ed25519 private key encoding (expected PKCS8 PEM, base64, or hex)")
}

func ed25519PrivateFromBytes(b []byte) (ed25519.PrivateKey, error) {
	switch len(b) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(b), nil
	case ed25519.PrivateKeySize:
		derived := ed25519.NewKeyFromSeed(b[:ed25519.SeedSize])
		if string(derived) != string(b) {
			return nil, errors.New("corrupted 64-byte Ed25519 private key")
		}
		out := make(ed25519.PrivateKey, ed25519.PrivateKeySize)
		copy(out, b)
		return out, nil
	default:
		if parsed, err := x509.ParsePKCS8PrivateKey(b); err == nil {
			if k, ok := parsed.(ed25519.PrivateKey); ok {
				return k, nil
			}
		}
		return nil, fmt.Errorf("invalid Ed25519 private key byte length: %d", len(b))
	}
}

// ParseEd25519PublicKey parses an Ed25519 public key from SPKI PEM,
// raw 32-byte base64/base64url, or 64-character hex.
func ParseEd25519PublicKey(raw string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\n`, "\n"))
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 public key")
	}

	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 public key")
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PKIX Ed25519 public key: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok || len(pub) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("expected Ed25519 public key in PEM, got %T", parsed)
		}
		return pub, nil
	}

	if hexBytes, err := hex.DecodeString(trimmed); err == nil && len(hexBytes) == ed25519.PublicKeySize {
		return ed25519.PublicKey(hexBytes), nil
	}

	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		if b, err := enc.DecodeString(trimmed); err == nil {
			if len(b) == ed25519.PublicKeySize {
				return ed25519.PublicKey(b), nil
			}
			if parsed, pErr := x509.ParsePKIXPublicKey(b); pErr == nil {
				if pub, ok := parsed.(ed25519.PublicKey); ok && len(pub) == ed25519.PublicKeySize {
					return pub, nil
				}
			}
		}
	}

	return nil, errors.New("unsupported Ed25519 public key encoding")
}

// ParseEd25519PublicKeys parses one or more rotated verification keys from:
//   - RFC 7517 JWKSet JSON: {"keys":[...]}
//   - JSON array of JWKs: [{"kty":"OKP","crv":"Ed25519","kid":"...","x":"..."}]
//   - Single JWK JSON object: {"kty":"OKP","crv":"Ed25519","x":"..."}
//   - Comma-separated "kid=key" or "kid:key" or bare key/PEM entries
func ParseEd25519PublicKeys(raw string) (map[string]ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(raw)
	result := make(map[string]ed25519.PublicKey)
	if trimmed == "" {
		return result, nil
	}

	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var set JWKSet
		if strings.HasPrefix(trimmed, "{") {
			if err := json.Unmarshal([]byte(trimmed), &set); err == nil && len(set.Keys) > 0 {
				return jwksListToMap(set.Keys)
			}
			var single JWK
			if err := json.Unmarshal([]byte(trimmed), &single); err == nil && single.X != "" {
				return jwksListToMap([]JWK{single})
			}
		} else {
			var arr []JWK
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return jwksListToMap(arr)
			}
		}
		return nil, errors.New("invalid JSON JWKS payload in JWT_PUBLIC_KEYS")
	}

	// Non-JSON formats: if it contains PEM headers split cleanly across END markers or commas outside PEM
	normalized := strings.ReplaceAll(trimmed, `\n`, "\n")
	if strings.Contains(normalized, "-----BEGIN") {
		var rest = []byte(normalized)
		for len(bytesTrimSpace(rest)) > 0 {
			block, next := pem.Decode(rest)
			if block == nil {
				return nil, errors.New("invalid PEM key entry in JWT_PUBLIC_KEYS")
			}
			parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("parse public key in JWT_PUBLIC_KEYS: %w", err)
			}
			pub, ok := parsed.(ed25519.PublicKey)
			if !ok || len(pub) != ed25519.PublicKeySize {
				return nil, errors.New("non-Ed25519 key in JWT_PUBLIC_KEYS")
			}
			kid := strings.TrimSpace(block.Headers["Key-ID"])
			if kid == "" {
				kid = ComputeEd25519KID(pub)
			}
			result[kid] = pub
			rest = next
		}
		return result, nil
	}

	for _, item := range strings.Split(normalized, ",") {
		entry := strings.TrimSpace(item)
		if entry == "" {
			continue
		}
		var kid, val string
		if idx := strings.IndexAny(entry, "=:"); idx > 0 {
			kid = strings.TrimSpace(entry[:idx])
			val = strings.TrimSpace(entry[idx+1:])
		} else {
			val = entry
		}
		pub, err := ParseEd25519PublicKey(val)
		if err != nil {
			return nil, err
		}
		if kid == "" {
			kid = ComputeEd25519KID(pub)
		}
		result[kid] = pub
	}
	return result, nil
}

func jwksListToMap(keys []JWK) (map[string]ed25519.PublicKey, error) {
	out := make(map[string]ed25519.PublicKey, len(keys))
	for _, k := range keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported JWK kty=%q crv=%q (expected OKP/Ed25519)", k.Kty, k.Crv)
		}
		if k.Alg != "" && k.Alg != "EdDSA" {
			return nil, fmt.Errorf("unsupported JWK alg=%q (expected EdDSA)", k.Alg)
		}
		pubBytes, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(k.X))
		if err != nil || len(pubBytes) != ed25519.PublicKeySize {
			return nil, errors.New("invalid Ed25519 JWK x coordinate")
		}
		pub := ed25519.PublicKey(pubBytes)
		kid := strings.TrimSpace(k.Kid)
		if kid == "" {
			kid = ComputeEd25519KID(pub)
		}
		out[kid] = pub
	}
	return out, nil
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

// HandleJWKS serves the public Ed25519 JSON Web Key Set for edge and service verification.
func (a *Authenticator) HandleJWKS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300, stale-while-revalidate=60")
	if a == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(JWKSet{Keys: []JWK{}})
		return
	}
	_ = json.NewEncoder(w).Encode(a.PublicJWKS())
}
