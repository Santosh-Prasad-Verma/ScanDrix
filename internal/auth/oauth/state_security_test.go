package oauth

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"
)

func TestPKCEStateRejectsExpiry(t *testing.T) {
	store := NewStateStore(time.Nanosecond)
	state, _, _, err := store.GeneratePKCE(ProviderGitHub)
	if err != nil {
		t.Fatal("could not create test state")
	}
	if _, _, accepted := store.Consume(state, ProviderGitHub); accepted {
		t.Fatal("expired PKCE state accepted")
	}
}

func TestOAuthStateTransportRetainsBindingMetadata(t *testing.T) {
	entry := stateEntry{Provider: ProviderGitLab, CreatedAt: time.Now().UTC(), CodeVerifier: "test-verifier", Nonce: "test-nonce"}
	encoded, err := json.Marshal(entry)
	if err != nil {
		t.Fatal("could not encode state")
	}
	var restored stateEntry
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal("could not decode state")
	}
	if restored.Provider != entry.Provider || !restored.CreatedAt.Equal(entry.CreatedAt) {
		t.Fatal("distributed state lost provider or expiry metadata")
	}
}

func TestOAuthHandoffBindVerification(t *testing.T) {
	sum := sha256.Sum256([]byte("browser-nonce-abc"))
	bindHash := hex.EncodeToString(sum[:])

	if !VerifyHandoffBind(bindHash, "browser-nonce-abc") {
		t.Fatal("expected matching browser binding nonce to pass")
	}
	if VerifyHandoffBind(bindHash, "wrong-nonce") {
		t.Fatal("expected mismatched browser binding nonce to fail")
	}
	if VerifyHandoffBind(bindHash, "") {
		t.Fatal("expected empty browser binding nonce to fail when hash is set")
	}
	if !VerifyHandoffBind("", "") {
		t.Fatal("expected legacy empty hash to allow callers without binding cookie")
	}
}
