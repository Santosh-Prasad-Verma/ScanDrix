package orgparamusecases

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/organization/domain/organizationparameters"
	"github.com/stretchr/testify/require"
)

type llmStatusRepoStub struct {
	param *orgparams.OrganizationParametersEntity
	err   error
}

func (s *llmStatusRepoStub) Find(context.Context, orgparams.OrganizationParametersFilter) ([]*orgparams.OrganizationParametersEntity, error) {
	return nil, nil
}
func (s *llmStatusRepoStub) FindOne(context.Context, orgparams.OrganizationParametersFilter) (*orgparams.OrganizationParametersEntity, error) {
	return s.param, s.err
}
func (s *llmStatusRepoStub) FindByID(context.Context, uuid.UUID) (*orgparams.OrganizationParametersEntity, error) {
	return s.param, s.err
}
func (s *llmStatusRepoStub) FindByOrganizationName(context.Context, string) (*orgparams.OrganizationParametersEntity, error) {
	return s.param, s.err
}
func (s *llmStatusRepoStub) FindByKey(context.Context, uuid.UUID, orgparams.ParameterKey) (*orgparams.OrganizationParametersEntity, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.param, nil
}
func (s *llmStatusRepoStub) FindByKeyAndValue(context.Context, orgparams.ParameterKey, map[string]any) ([]*orgparams.OrganizationParametersEntity, error) {
	return nil, nil
}
func (s *llmStatusRepoStub) FindByKeyAndValueFuzzy(context.Context, orgparams.ParameterKey, map[string]any, bool) ([]*orgparams.OrganizationParametersEntity, error) {
	return nil, nil
}
func (s *llmStatusRepoStub) Create(context.Context, *orgparams.OrganizationParametersEntity) (*orgparams.OrganizationParametersEntity, error) {
	return nil, nil
}
func (s *llmStatusRepoStub) Update(context.Context, orgparams.OrganizationParametersFilter, *orgparams.OrganizationParametersEntity) (*orgparams.OrganizationParametersEntity, error) {
	return nil, nil
}
func (s *llmStatusRepoStub) Delete(context.Context, uuid.UUID, orgparams.ParameterKey) error {
	return nil
}

func TestGetLLMConfigStatusUseCase_HonestReporting(t *testing.T) {
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "API_ANTHROPIC_API_KEY",
		"OPENAI_API_KEY", "API_OPEN_AI_API_KEY",
		"GEMINI_API_KEY", "API_GOOGLE_AI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GEMINI_API_KEYS",
		"DEEPSEEK_API_KEY", "API_DEEPSEEK_API_KEY",
		"OPENROUTER_API_KEY", "API_OPEN_ROUTER_API_KEY", "API_OPENROUTER_API_KEY", "OPENROUTER_API_KEYS",
		"MISTRAL_API_KEY", "API_MISTRAL_API_KEY", "MISTRAL_API_KEYS",
		"GROQ_API_KEY", "API_GROQ_API_KEY", "GROQ_API_KEYS",
		"COHERE_API_KEY", "API_COHERE_API_KEY", "COHERE_API_KEYS",
		"REQUESTY_API_KEY", "REQUESTY_API_KEYS",
		"CLOUDFLARE_AI_API_TOKEN", "CLOUDFLARE_AI_API_TOKENS",
		"NOVITA_API_KEY", "API_NOVITA_AI_API_KEY",
		"MOONSHOT_API_KEY", "API_MOONSHOT_API_KEY",
		"ZAI_API_KEY", "API_ZAI_API_KEY",
		"AZURE_OPENAI_API_KEY", "API_AZURE_OPENAI_API_KEY",
		"FIREWORKS_API_KEY", "API_FIREWORKS_API_KEY",
		"BEDROCK_BEARER_TOKEN", "API_BEDROCK_BEARER_TOKEN",
		"VERTEX_ACCESS_TOKEN", "API_VERTEX_AI_API_KEY",
		"VLLM_ENDPOINT", "LOCAL_LLM_ENDPOINT",
		"API_LLM_PROVIDER", "API_LLM_PROVIDER_MODEL", "AI_MODEL_DEFAULT", "NEON_AI_GATEWAY_TOKEN",
	} {
		t.Setenv(k, "")
	}

	wsID := uuid.New()
	ucUnconf := NewGetLLMConfigStatusUseCase(&llmStatusRepoStub{err: errors.New("not found")})
	st, err := ucUnconf.Execute(context.Background(), wsID)
	require.NoError(t, err)
	require.False(t, st.Configured)
	require.Equal(t, "unconfigured", st.Provider)
	require.Equal(t, "", st.ModelID)
	require.Equal(t, "unconfigured", st.Status)

	raw, _ := json.Marshal(orgparams.BYOKConfigValue{
		Models: []orgparams.BYOKModel{
			{ID: "m1", Provider: "openai", ModelID: "gpt-4o", IsDefault: true},
		},
	})
	ucBYOK := NewGetLLMConfigStatusUseCase(&llmStatusRepoStub{
		param: &orgparams.OrganizationParametersEntity{
			WorkspaceID: wsID,
			ConfigKey:   orgparams.KeyBYOKConfig,
			ConfigValue: raw,
		},
	})
	stBYOK, err := ucBYOK.Execute(context.Background(), wsID)
	require.NoError(t, err)
	require.True(t, stBYOK.Configured)
	require.Equal(t, "openai", stBYOK.Provider)
	require.Equal(t, "gpt-4o", stBYOK.ModelID)
	require.Equal(t, "ready", stBYOK.Status)
}
