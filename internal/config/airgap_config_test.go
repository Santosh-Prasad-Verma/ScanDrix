package config_test

import (
	"testing"

	"github.com/scandrix/backend/internal/config"
	"github.com/stretchr/testify/require"
)

func TestLoad_AirgappedModeValidation(t *testing.T) {
	t.Setenv("APP_ENV", "development")
	t.Setenv("ENVIRONMENT", "development")
	t.Setenv("SCANDRIX_ENV", "")
	t.Setenv("GO_ENV", "")
	t.Setenv("SCANDRIX_AIRGAPPED_MODE", "true")
	t.Setenv("SCANDRIX_EGRESS_ALLOWLIST", "")

	// Empty allowlist in airgapped mode must fail config load
	_, err := config.Load()
	require.Error(t, err)
	require.Contains(t, err.Error(), "SCANDRIX_EGRESS_ALLOWLIST")

	// Disallowed VLLM endpoint blocked
	t.Setenv("SCANDRIX_EGRESS_ALLOWLIST", "vllm.internal:8000")
	t.Setenv("VLLM_ENDPOINT", "https://api.openai.com/v1")
	_, err = config.Load()
	require.Error(t, err)

	// Allowlisted internal endpoint succeeds
	t.Setenv("VLLM_ENDPOINT", "https://vllm.internal:8000/v1")
	t.Setenv("S3_ENDPOINT", "")
	t.Setenv("LOCAL_LLM_ENDPOINT", "")
	cfg, err := config.Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)
}
