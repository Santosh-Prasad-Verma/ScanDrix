package azuredevops

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestVerifyAzureServiceHookSignature_HMACAndFallback(t *testing.T) {
	payload := []byte(`{"eventType":"git.pullrequest.created"}`)
	secret := "azdo-webhook-secret-2026"

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if !verifyAzureServiceHookSignature(secret, payload, sig) {
		t.Fatal("expected valid sha256= HMAC to verify")
	}
	if !verifyAzureServiceHookSignature(secret, payload, secret) {
		t.Fatal("expected exact legacy shared secret to verify")
	}
	if verifyAzureServiceHookSignature(secret, payload, "wrong") {
		t.Fatal("expected wrong signature to fail")
	}
	if verifyAzureServiceHookSignature(secret, payload, "") {
		t.Fatal("expected empty signature header to fail when secret configured")
	}
	if verifyAzureServiceHookSignature("", payload, "") {
		t.Fatal("expected empty webhook secret to fail closed")
	}
	if verifyAzureServiceHookSignature("", payload, secret) {
		t.Fatal("expected empty webhook secret to reject arbitrary tokens")
	}
}
