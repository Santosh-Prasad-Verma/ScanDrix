// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Code Review Platform
// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// ═══════════════════════════════════════════════════════════════

package orgparamusecases

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/organization/domain/organizationparameters"
)

// FindByKeyUseCase retrieves an organization parameter with secret masking for API safety.
type FindByKeyUseCase struct {
	repo orgparams.IOrganizationParametersRepository
}

func NewFindByKeyUseCase(repo orgparams.IOrganizationParametersRepository) *FindByKeyUseCase {
	return &FindByKeyUseCase{repo: repo}
}

func (uc *FindByKeyUseCase) Execute(ctx context.Context, wsID uuid.UUID, key orgparams.ParameterKey, maskSecrets bool) (*orgparams.OrganizationParametersEntity, error) {
	if wsID == uuid.Nil {
		return nil, errors.New("workspace ID is required")
	}
	if uc.repo == nil {
		return nil, errors.New("repository unavailable")
	}

	entity, err := uc.repo.FindByKey(ctx, wsID, key)
	if err != nil || entity == nil {
		return nil, err
	}

	if key == orgparams.KeyBYOKConfig && maskSecrets {
		var rawMap map[string]any
		if err := json.Unmarshal(entity.ConfigValue, &rawMap); err == nil {
			if creds, ok := rawMap["credentials"].([]any); ok {
				for _, c := range creds {
					if cMap, ok := c.(map[string]any); ok {
						if k, ok := cMap["apiKey"].(string); ok && k != "" {
							cMap["apiKey"] = MaskSecret(k)
						}
						if sets, ok := cMap["settings"].(map[string]any); ok {
							for _, secretKey := range []string{"awsSecretAccessKey", "awsSessionToken", "awsBearerToken"} {
								if sv, ok := sets[secretKey].(string); ok && sv != "" {
									sets[secretKey] = MaskSecret(sv)
								}
							}
						}
					}
				}
			}
			maskedBytes, _ := json.Marshal(rawMap)
			// Return a safe copy without mutating storage
			safeCopy := *entity
			safeCopy.ConfigValue = maskedBytes
			return &safeCopy, nil
		}
	}

	return entity, nil
}
