package configengine_test

import (
	"testing"

	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInRepoParser_ParsesAndResolvesReviewProfiles(t *testing.T) {
	yamlCfg := []byte(`
version: "1"
profiles:
  - name: payments-security
    paths: ["services/payments/**"]
    strictness: STRICT
    personas: ["SECURITY_AUDITOR", "CONCURRENCY_SPECIALIST"]
    focus: ["idempotency keys", "decimal precision"]
    max_comments: 20
  - name: generated-docs
    paths: ["docs/**", "**/*.pb.go"]
    ignore: ["docs/archive/**"]
    strictness: LENIENT
    max_comments: 2
`)

	parser := configengine.NewInRepoConfigParser()
	parsed, _, err := parser.ParseContent(".scandrix.yml", yamlCfg)
	require.NoError(t, err)
	require.Len(t, parsed.Profiles, 2)

	payments := configengine.ResolvePathProfile(parsed.Profiles, "services/payments/stripe/charge.go")
	assert.Equal(t, []string{"payments-security"}, payments.MatchedNames)
	assert.False(t, payments.Skipped)
	assert.Equal(t, "STRICT", payments.Strictness)
	assert.Equal(t, []string{"SECURITY_AUDITOR", "CONCURRENCY_SPECIALIST"}, payments.Personas)
	require.NotNil(t, payments.MaxComments)
	assert.Equal(t, 20, *payments.MaxComments)

	ignoredDoc := configengine.ResolvePathProfile(parsed.Profiles, "docs/archive/old.md")
	assert.True(t, ignoredDoc.Skipped)

	regularDoc := configengine.ResolvePathProfile(parsed.Profiles, "docs/api.md")
	assert.False(t, regularDoc.Skipped)
	assert.Equal(t, "LENIENT", regularDoc.Strictness)
}
