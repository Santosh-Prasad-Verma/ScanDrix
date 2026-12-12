package intoto_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/provenance/intoto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDurableSigningKey_FailsProductionWithoutKeyAndVerifiesAcrossRestarts(t *testing.T) {
	t.Setenv("PROVENANCE_SIGNING_KEY", "")

	// Production must fail closed if PROVENANCE_SIGNING_KEY is missing
	_, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.Error(t, err)

	// Generate durable seed and reload twice -> identical verifying keys
	_, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	t.Setenv("PROVENANCE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))

	att1, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.NoError(t, err)
	att2, err := intoto.NewProvenanceAttestorStrictFromEnv("production")
	require.NoError(t, err)

	env, err := att1.AttestAndSign(intoto.ReviewAttestationPredicate{
		WorkspaceID:       uuid.New(),
		RepoNamespace:     "acme/api",
		CommitSHA:         "deadbeef",
		PullRequestNumber: 77,
		Decision:          intoto.DecisionApproved,
		AttestedAt:        time.Now().UTC(),
	})
	require.NoError(t, err)

	// Attestor instance 2 verifies envelope signed by instance 1 cleanly
	stmt, err := att2.VerifyEnvelope(env, att2.PublicKey())
	require.NoError(t, err)
	assert.Equal(t, "acme/api", stmt.Subject[0].Name)
}
