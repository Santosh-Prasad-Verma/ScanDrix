package orgparamusecases

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/organization/domain/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
)

// LLMConfigStatus reports health and readiness of the AI review pipeline.
type LLMConfigStatus struct {
	Configured bool   `json:"configured"`
	Provider   string `json:"provider"`
	ModelID    string `json:"modelId"`
	Status     string `json:"status"` // ready, degraded, unconfigured
}

// GetLLMConfigStatusUseCase inspects current model configurations from DB BYOK and server env.
type GetLLMConfigStatusUseCase struct {
	repo      orgparams.IOrganizationParametersRepository
	kmsRouter *kms.TenantKMSRouter
}

func NewGetLLMConfigStatusUseCase(repo orgparams.IOrganizationParametersRepository) *GetLLMConfigStatusUseCase {
	return &GetLLMConfigStatusUseCase{repo: repo}
}

func (uc *GetLLMConfigStatusUseCase) WithKMSRouter(router *kms.TenantKMSRouter) *GetLLMConfigStatusUseCase {
	if uc != nil {
		uc.kmsRouter = router
	}
	return uc
}

func (uc *GetLLMConfigStatusUseCase) Execute(ctx context.Context, wsID uuid.UUID) (*LLMConfigStatus, error) {
	var byokCfg *byok.BYOKConfig
	var domainCfg orgparams.BYOKConfigValue

	if wsID != uuid.Nil && uc.repo != nil {
		if param, err := uc.repo.FindByKey(ctx, wsID, orgparams.KeyBYOKConfig); err == nil && param != nil && len(param.ConfigValue) > 0 {
			var parsed byok.BYOKConfig
			if err := json.Unmarshal(param.ConfigValue, &parsed); err == nil {
				parsed.WorkspaceID = wsID
				parsed.KMSRouter = uc.kmsRouter
				byokCfg = &parsed
			}
			_ = json.Unmarshal(param.ConfigValue, &domainCfg)
		}
	}

	described := llm.DescribeLLMConfigStatus(byokCfg)
	if described.BYOK.Configured {
		return &LLMConfigStatus{
			Configured: true,
			Provider:   described.BYOK.ProviderID,
			ModelID:    described.BYOK.Model,
			Status:     "ready",
		}, nil
	}

	if len(domainCfg.Models) > 0 && strings.TrimSpace(domainCfg.Models[0].Provider) != "" && strings.TrimSpace(domainCfg.Models[0].ModelID) != "" {
		return &LLMConfigStatus{
			Configured: true,
			Provider:   strings.TrimSpace(domainCfg.Models[0].Provider),
			ModelID:    strings.TrimSpace(domainCfg.Models[0].ModelID),
			Status:     "ready",
		}, nil
	}

	if described.Env.Configured {
		return &LLMConfigStatus{
			Configured: true,
			Provider:   described.Env.ProviderID,
			ModelID:    described.Env.Model,
			Status:     "ready",
		}, nil
	}

	return &LLMConfigStatus{
		Configured: false,
		Provider:   "unconfigured",
		ModelID:    "",
		Status:     "unconfigured",
	}, nil
}
