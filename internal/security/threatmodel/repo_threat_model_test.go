// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package threatmodel

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeTargetIdentity(t *testing.T) {
	want := "github.com/acme/scandrix"
	assert.Equal(t, want, NormalizeTargetIdentity("git@github.com:Acme/ScanDrix.git"))
	assert.Equal(t, want, NormalizeTargetIdentity("https://github.com/acme/scandrix/"))
	assert.Equal(t, want, NormalizeTargetIdentity("ssh://git@github.com:22/acme/scandrix.git"))
	assert.Equal(t, "acme/scandrix", NormalizeTargetIdentity("Acme/ScanDrix"))
}

func TestPrioritizeRepoPaths(t *testing.T) {
	ranked := PrioritizeRepoPaths([]string{
		"internal/common/format_helpers.go",
		"internal/auth/rbac_middleware_test.go",
		"internal/auth/jwt_validator.go",
		"internal/api/controllers/webhook_handler.go",
		"internal/database/tenant_repo.go",
	})
	require.Len(t, ranked, 5)
	assert.Equal(t, "internal/auth/jwt_validator.go", ranked[0].Path)
	assert.Equal(t, "critical", ranked[0].Tier)
	assert.Equal(t, "test", ranked[len(ranked)-1].Tier)
}

func TestBuildDeepScanThreatModelAndAmend(t *testing.T) {
	files := map[string]string{
		"internal/proxy/fetch.go": `
package proxy
func FetchURL(u string) {
	resp, _ := http.Get(u)
	_ = resp
}
`,
		"internal/ai/prompt.go": `
package ai
func Ask(userText string) []ChatMessage {
	return []ChatMessage{{Role: "user", Content: userText}}
}
`,
		"migrations/010_rls.sql": `
ALTER TABLE public.items ENABLE ROW LEVEL SECURITY;
`,
	}

	report := BuildDeepScanThreatModel("https://github.com/acme/repo.git", files)
	require.NotNil(t, report)
	assert.Equal(t, "github.com/acme/repo", report.TargetKey)
	assert.NotEmpty(t, report.SeverityCalibration)

	types := map[string]bool{}
	for _, entry := range report.AttackSurface {
		types[entry.Type] = true
	}
	assert.True(t, types["SSRF_FETCH_SINK"])
	assert.True(t, types["AI_PROMPT_SINK"])
	assert.True(t, types["TENANT_RLS_BOUNDARY"])

	// Too-short amendment is rejected
	require.Error(t, report.Amend("auditor", "too short"))
	require.NoError(t, report.Amend("auditor", "Confirmed netguard.DialControl restricts outbound SSRF on internal/proxy/fetch.go."))
	digest := report.FormatPromptDigest(2000)
	assert.Contains(t, digest, "## Repository Threat Model")
	assert.Contains(t, digest, "SSRF_FETCH_SINK")
	assert.Contains(t, digest, "netguard.DialControl")
}
