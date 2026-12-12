package notifications_test

import (
	"testing"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/notifications"
)

func TestBuildEmailRailSplit_TransactionalVsPRReview(t *testing.T) {
	cfg := &config.Config{
		ResendAPIKey:          "re_live_auth_only",
		BrevoSMTPHost:         "smtp-relay.brevo.com",
		BrevoSMTPPort:         587,
		BrevoSMTPUsername:     "brevo@scandrix.dev",
		BrevoSMTPPassword:     "brevo-pass",
		SMTPHost:              "smtp.resend.com",
		SMTPPort:              587,
		MailerSendAPIKey:      "mlsn_pr_primary",
		SenderAPIKey:          "sender_pr_fallback",
		SendPulseClientID:     "sp_id",
		SendPulseClientSecret: "sp_secret",
		EmailLabsAppKey:       "el_app",
		EmailLabsSecretKey:    "el_secret",
		EmailLabsSMTPAccount:  "1.scandrix.smtp",
		MailtrapAPIToken:      "mt_token",
		MailgunAPIKey:         "mg_key",
		MailgunDomain:         "mg.scandrix.dev",
	}

	txProvider, txNames := notifications.BuildTransactionalAuthEmailProvider(cfg)
	if txProvider == nil {
		t.Fatal("expected transactional auth email provider")
	}
	expectedTx := []string{"resend", "brevo_smtp"}
	if len(txNames) != len(expectedTx) {
		t.Fatalf("expected transactional providers %v, got %v", expectedTx, txNames)
	}
	for i, want := range expectedTx {
		if txNames[i] != want {
			t.Fatalf("expected txNames[%d]=%q, got %q", i, want, txNames[i])
		}
	}

	prProvider, prNames := notifications.BuildOrderedEmailProvider(cfg)
	if prProvider == nil {
		t.Fatal("expected PR review email provider")
	}
	expectedPR := []string{"mailersend", "sender"}
	if len(prNames) != len(expectedPR) {
		t.Fatalf("expected PR review providers %v, got %v", expectedPR, prNames)
	}
	for i, want := range expectedPR {
		if prNames[i] != want {
			t.Fatalf("expected prNames[%d]=%q, got %q", i, want, prNames)
		}
	}

	// Explicit secondary provider selection honors Primary + Secondary cap
	t.Setenv("API_NOTIFICATION_SECONDARY_EMAIL_PROVIDER", "mailgun")
	overrideProv, overrideNames := notifications.BuildOrderedEmailProvider(cfg)
	if overrideProv == nil {
		t.Fatal("expected PR review email provider with explicit secondary override")
	}
	expectedOverride := []string{"mailersend", "mailgun"}
	if len(overrideNames) != len(expectedOverride) {
		t.Fatalf("expected override providers %v, got %v", expectedOverride, overrideNames)
	}
	for i, want := range expectedOverride {
		if overrideNames[i] != want {
			t.Fatalf("expected overrideNames[%d]=%q, got %q", i, want, overrideNames[i])
		}
	}
}
