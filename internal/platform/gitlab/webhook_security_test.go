package gitlab

import "testing"

func TestVerifyWebhookSignature_ConstantTime(t *testing.T) {
	a := NewAdapter("https://gitlab.example.com", "pat")
	if !a.VerifyWebhookSignature("top-secret-gl-token", nil, "top-secret-gl-token") {
		t.Fatal("expected exact GitLab webhook token to validate")
	}
	if a.VerifyWebhookSignature("top-secret-gl-token", nil, "top-secret-gl-tokex") {
		t.Fatal("expected near-match GitLab token to fail")
	}
	if a.VerifyWebhookSignature("top-secret-gl-token", nil, "short") {
		t.Fatal("expected different-length GitLab token to fail")
	}
	if a.VerifyWebhookSignature("", nil, "anything") {
		t.Fatal("expected empty configured secret to fail closed")
	}
}
