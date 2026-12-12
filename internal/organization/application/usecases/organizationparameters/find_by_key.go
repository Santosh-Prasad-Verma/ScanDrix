package orgparamusecases

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/organization/domain/organizationparameters"
	"github.com/scandrix/backend/internal/security/kms"
)

// FindByKeyUseCase retrieves an organization parameter with secret masking for API safety.
type FindByKeyUseCase struct {
	repo      orgparams.IOrganizationParametersRepository
	kmsRouter *kms.TenantKMSRouter
}

func NewFindByKeyUseCase(repo orgparams.IOrganizationParametersRepository) *FindByKeyUseCase {
	return &FindByKeyUseCase{repo: repo}
}

// WithKMSRouter attaches the tenant CMEK router used to mask/unseal BYOK secrets.
func (uc *FindByKeyUseCase) WithKMSRouter(router *kms.TenantKMSRouter) *FindByKeyUseCase {
	if uc != nil {
		uc.kmsRouter = router
	}
	return uc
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
						isManaged, _ := cMap["managed"].(bool)
						if isManaged {
							delete(cMap, "apiKey")
							if sets, ok := cMap["settings"].(map[string]any); ok {
								for _, secretKey := range []string{"awsAccessKeyId", "awsSecretAccessKey", "awsSessionToken", "awsBearerToken", "serviceAccountJson"} {
									delete(sets, secretKey)
								}
							}
							continue
						}
						if k, ok := cMap["apiKey"].(string); ok && k != "" {
							cMap["apiKey"] = maskEncryptedOrLegacySecretForWorkspace(ctx, uc.kmsRouter, wsID, k)
						}
						if sets, ok := cMap["settings"].(map[string]any); ok {
							for _, secretKey := range []string{"awsAccessKeyId", "awsSecretAccessKey", "awsSessionToken", "awsBearerToken", "serviceAccountJson"} {
								if sv, ok := sets[secretKey].(string); ok && sv != "" {
									sets[secretKey] = maskEncryptedOrLegacySecretForWorkspace(ctx, uc.kmsRouter, wsID, sv)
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

func maskEncryptedOrLegacySecretForWorkspace(ctx context.Context, router *kms.TenantKMSRouter, wsID uuid.UUID, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if kms.IsTenantKMSEnvelope(trimmed) {
		if dec, err := DecryptSecretForWorkspace(ctx, router, wsID, trimmed); err == nil {
			return MaskSecret(dec)
		}
		return "••••"
	}
	if dec, err := DecryptSecretForWorkspace(ctx, router, wsID, trimmed); err == nil {
		return MaskSecret(dec)
	}
	if dec, err := byok.DecryptKey(trimmed); err == nil {
		return MaskSecret(dec)
	}
	if strings.HasPrefix(trimmed, "{") {
		return "••••"
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil && len(b) >= 28 {
		return "••••"
	}
	if len(trimmed) >= 56 && len(trimmed)%2 == 0 {
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) >= 28 {
			return "••••"
		}
	}
	return MaskSecret(trimmed)
}
