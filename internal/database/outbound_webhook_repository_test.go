package database

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/pkg/models"
)

func TestOutboundWebhookSubscriptions_LifecycleAndTenantIsolation(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("SCANDRIX_E2E_RUNTIME_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("SCANDRIX_TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("SCANDRIX_TEST_DATABASE_URL not configured")
	}
	if err := ValidateSafeTestDSN(dsn); err != nil {
		t.Skipf("unsafe test dsn: %v", err)
	}

	var ephemeralMaster [32]byte
	if _, err := rand.Read(ephemeralMaster[:]); err != nil {
		t.Fatalf("rand master key: %v", err)
	}
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", hex.EncodeToString(ephemeralMaster[:]))
	client, err := NewClient(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test db: %v", err)
	}
	defer client.Close()
	repo := NewRepository(client)

	ctx := context.Background()
	wsA := uuid.New()
	wsB := uuid.New()
	defer func() {
		_ = client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, wsA, wsB)
			return nil
		})
	}()
	if err := client.ExecAsSystem(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, slug, name) VALUES
				($1, $3, 'Webhook Test A'),
				($2, $4, 'Webhook Test B')
		`, wsA, wsB, "wh-a-"+wsA.String()[:8], "wh-b-"+wsB.String()[:8])
		return err
	}); err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	sub, plainSecret, err := repo.CreateOutboundWebhookSubscription(
		ctx,
		wsA,
		nil,
		"CI Alerts",
		"https://example.com/webhooks/scandrix",
		"Primary endpoint",
		[]string{"review.completed", "sso.status_changed"},
	)
	if err != nil {
		t.Fatalf("CreateOutboundWebhookSubscription: %v", err)
	}
	if !strings.HasPrefix(plainSecret, "whsec_") || len(plainSecret) != 70 {
		t.Fatalf("expected whsec_ + 64 hex secret, got prefix len=%d", len(plainSecret))
	}
	if sub.SecretPrefix == plainSecret || !sub.HasSecret {
		t.Fatalf("expected masked prefix and hasSecret=true, got prefix=%q", sub.SecretPrefix)
	}

	// Tenant isolation: wsB cannot see or mutate wsA's subscription
	listB, err := repo.ListOutboundWebhookSubscriptions(ctx, wsB)
	if err != nil {
		t.Fatalf("List wsB: %v", err)
	}
	if len(listB) != 0 {
		t.Fatalf("expected 0 subscriptions visible to wsB, got %d", len(listB))
	}
	if err := repo.DeleteOutboundWebhookSubscription(ctx, wsB, sub.ID); err == nil {
		t.Fatal("expected wsB delete on wsA subscription to fail")
	}

	// Target matching decodes secret cleanly for matching events only
	targets, err := repo.ListMatchingEnabledWebhookTargets(ctx, wsA, "review.completed")
	if err != nil || len(targets) != 1 || targets[0].SigningSecret != plainSecret {
		t.Fatalf("expected 1 matching target with decrypted secret, got err=%v targets=%v", err, targets)
	}
	noMatch, err := repo.ListMatchingEnabledWebhookTargets(ctx, wsA, "security.critical_vulnerability")
	if err != nil || len(noMatch) != 0 {
		t.Fatalf("expected 0 matches for unsubscribed event, got err=%v len=%d", err, len(noMatch))
	}

	// Secret rotation replaces ciphertext and plaintext secret
	rotatedSub, rotatedSecret, err := repo.RotateOutboundWebhookSecret(ctx, wsA, sub.ID)
	if err != nil {
		t.Fatalf("RotateOutboundWebhookSecret: %v", err)
	}
	if rotatedSecret == plainSecret {
		t.Fatal("rotated secret must differ from previous secret")
	}
	if rotatedSub.ID != sub.ID {
		t.Fatalf("unexpected rotated sub id: %s", rotatedSub.ID)
	}

	// Record delivery updates failureCount and creates delivery history
	statusCode := 502
	errMsg := "upstream 502"
	if err := repo.RecordOutboundWebhookDelivery(ctx, &models.OutboundWebhookDelivery{
		WorkspaceID:    wsA,
		SubscriptionID: sub.ID,
		EventType:      "review.completed",
		DeliveryID:     uuid.NewString(),
		Status:         "failed",
		HTTPStatus:     &statusCode,
		ErrorMessage:   &errMsg,
		DurationMs:     42,
		AttemptCount:   1,
	}); err != nil {
		t.Fatalf("RecordOutboundWebhookDelivery (failed): %v", err)
	}
	okCode := 200
	if err := repo.RecordOutboundWebhookDelivery(ctx, &models.OutboundWebhookDelivery{
		WorkspaceID:    wsA,
		SubscriptionID: sub.ID,
		EventType:      "webhook.test",
		DeliveryID:     uuid.NewString(),
		Status:         "delivered",
		HTTPStatus:     &okCode,
		DurationMs:     15,
		AttemptCount:   1,
	}); err != nil {
		t.Fatalf("RecordOutboundWebhookDelivery (delivered): %v", err)
	}

	fetched, err := repo.GetOutboundWebhookSubscription(ctx, wsA, sub.ID)
	if err != nil {
		t.Fatalf("GetOutboundWebhookSubscription: %v", err)
	}
	if fetched.FailureCount != 0 || fetched.LastStatusCode == nil || *fetched.LastStatusCode != 200 {
		t.Fatalf("expected failureCount reset to 0 and lastStatusCode=200, got %+v", fetched)
	}
	deliveries, total, err := repo.ListOutboundWebhookDeliveries(ctx, wsA, sub.ID, 10, 0)
	if err != nil || total != 2 || len(deliveries) != 2 {
		t.Fatalf("expected 2 deliveries, got total=%d len=%d err=%v", total, len(deliveries), err)
	}
}
