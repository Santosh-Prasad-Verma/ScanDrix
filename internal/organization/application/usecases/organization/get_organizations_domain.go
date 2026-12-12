package orgusecases

import (
	"context"
	"encoding/json"

	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/organization/domain/organization"
	"github.com/scandrix/backend/internal/organization/domain/organizationparameters"
)

// GetOrganizationsByDomainUseCase discovers organizations configured with auto-join for an email domain.
type GetOrganizationsByDomainUseCase struct {
	orgRepo   orgdomain.IOrganizationRepository
	paramRepo orgparams.IOrganizationParametersRepository
}

func NewGetOrganizationsByDomainUseCase(
	orgRepo orgdomain.IOrganizationRepository,
	paramRepo orgparams.IOrganizationParametersRepository,
) *GetOrganizationsByDomainUseCase {
	return &GetOrganizationsByDomainUseCase{
		orgRepo:   orgRepo,
		paramRepo: paramRepo,
	}
}

func (uc *GetOrganizationsByDomainUseCase) Execute(ctx context.Context, domain string) ([]*orgdomain.OrganizationEntity, error) {
	domain = auth.NormalizeDomainName(domain)
	if domain == "" || uc.paramRepo == nil || uc.orgRepo == nil {
		return []*orgdomain.OrganizationEntity{}, nil
	}

	params, err := uc.paramRepo.FindByKeyAndValue(ctx, orgparams.KeyAutoJoinConfig, map[string]any{
		"enabled": true,
	})
	if err != nil {
		return nil, err
	}

	var matchedOrgs []*orgdomain.OrganizationEntity
	for _, p := range params {
		var cfg orgparams.AutoJoinConfigValue
		if err := json.Unmarshal(p.ConfigValue, &cfg); err != nil || !cfg.Enabled {
			continue
		}
		for _, d := range cfg.Domains {
			if norm := auth.NormalizeDomainName(d); norm != "" && norm == domain {
				org, err := uc.orgRepo.FindByID(ctx, p.WorkspaceID)
				if err == nil && org != nil && org.Status {
					matchedOrgs = append(matchedOrgs, org)
				}
				break
			}
		}
	}

	return matchedOrgs, nil
}
