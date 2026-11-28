// Package razorpay_test implements Suite M: Razorpay Payment, Subscription & FinOps Security Tests.
package razorpay_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/tests/testenv"
	"github.com/stretchr/testify/require"
)

// setupTestRepoAndClient creates an active PostgreSQL client and repository connected to the test database.
func setupTestRepoAndClient(t *testing.T) (*database.Client, *database.Repository) {
	t.Helper()
	dbURL := testenv.DatabaseURL()
	require.NotEmpty(t, dbURL, "Database connection URL must be available in .env")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	opts := database.DefaultPoolOptions()
	opts.MaxConns = 8
	opts.MinConns = 0
	opts.MaxConnIdleTime = 5 * time.Second
	client, err := database.NewClientWithOptions(ctx, dbURL, opts)
	require.NoError(t, err, "failed to connect to PostgreSQL test database")
	t.Cleanup(client.Close)

	repo := database.NewRepository(client)
	return client, repo
}

// createTestWorkspace registers an isolated test workspace and an owner profile with automated cascade cleanup.
func createTestWorkspace(t *testing.T, client *database.Client, prefix string) uuid.UUID {
	t.Helper()
	wsID := uuid.New()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	slug := fmt.Sprintf("ws-%s-%s", prefix, wsID.String()[:8])
	name := fmt.Sprintf("Suite M Test Org (%s)", prefix)

	_, err := client.Pool.Exec(ctx, `
		INSERT INTO workspaces (id, slug, name)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING;
	`, wsID, slug, name)
	require.NoError(t, err)

	ownerEmail := fmt.Sprintf("owner-%s@scandrix.internal", wsID.String()[:8])
	_, _ = client.Pool.Exec(ctx, `
		INSERT INTO account_profiles (workspace_id, email, display_name, role)
		VALUES ($1, $2, $3, 'OWNER')
		ON CONFLICT DO NOTHING;
	`, wsID, ownerEmail, "Billing Org Owner")

	_, _ = client.Pool.Exec(ctx, `
		INSERT INTO organization_billing_seats (workspace_id, tier, max_seats, allocated_seats)
		VALUES ($1, 'FREE', 5, 1)
		ON CONFLICT (workspace_id) DO NOTHING;
	`, wsID)

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = client.Pool.Exec(cleanCtx, "DELETE FROM workspaces WHERE id = $1", wsID)
	})

	return wsID
}

// signPayload computes the HMAC-SHA256 signature string for raw webhook payloads.
func signPayload(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil))
}

// signCheckout computes the HMAC-SHA256 signature for Order Checkout verification (order_id|payment_id).
func signCheckout(secret, orderID, paymentID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(orderID + "|" + paymentID))
	return hex.EncodeToString(mac.Sum(nil))
}

// signSubscriptionCheckout computes the HMAC-SHA256 signature for Subscription Checkout verification (payment_id|subscription_id).
func signSubscriptionCheckout(secret, paymentID, subscriptionID string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(paymentID + "|" + subscriptionID))
	return hex.EncodeToString(mac.Sum(nil))
}
