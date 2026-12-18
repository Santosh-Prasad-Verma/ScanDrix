package discord

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestVerifyDiscordSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubHex := hex.EncodeToString(pub)
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	body := []byte(`{"type":1}`)
	sig := ed25519.Sign(priv, append([]byte(ts), body...))

	hdr := http.Header{}
	hdr.Set(HeaderDiscordTimestamp, ts)
	hdr.Set(HeaderDiscordSignature, hex.EncodeToString(sig))

	if err := VerifyDiscordSignature(pubHex, hdr, body); err != nil {
		t.Fatalf("expected valid Ed25519 signature, got %v", err)
	}
	if err := VerifyDiscordSignature(pubHex, hdr, []byte(`{"type":2}`)); err == nil {
		t.Fatalf("expected tampered payload rejection")
	}
	if err := VerifyDiscordSignature("", hdr, body); err == nil {
		t.Fatalf("expected fail-closed error when public key empty")
	}

	// Non-numeric timestamp must be rejected even with matching Ed25519 signature (SEC-017)
	badTS := "not-a-unix-timestamp"
	badSig := ed25519.Sign(priv, append([]byte(badTS), body...))
	badHdr := http.Header{}
	badHdr.Set(HeaderDiscordTimestamp, badTS)
	badHdr.Set(HeaderDiscordSignature, hex.EncodeToString(badSig))
	if err := VerifyDiscordSignature(pubHex, badHdr, body); err == nil {
		t.Fatalf("expected non-numeric Discord timestamp to be rejected")
	}
}
