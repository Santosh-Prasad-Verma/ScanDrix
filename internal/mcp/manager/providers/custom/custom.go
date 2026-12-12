package custom

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/scandrix/backend/internal/mcp/manager/client"
	"github.com/scandrix/backend/internal/mcp/manager/crypto"
	"github.com/scandrix/backend/internal/mcp/manager/models"
	"github.com/scandrix/backend/internal/mcp/manager/providers"
	"github.com/scandrix/backend/internal/mcp/manager/providers/services"
	"github.com/scandrix/backend/internal/mcp/manager/repository"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/security/kms"
)

// CustomProvider manages user-registered MCP servers.
type CustomProvider struct {
	repo      *repository.MCPRepository
	encryptor *crypto.Encryptor
}

// NewCustomProvider initializes custom server management.
func NewCustomProvider(repo *repository.MCPRepository, encryptor *crypto.Encryptor) *CustomProvider {
	return &CustomProvider{
		repo:      repo,
		encryptor: encryptor,
	}
}

// GetIntegrations returns custom integrations configured for an organization.
func (p *CustomProvider) GetIntegrations(ctx context.Context, page, pageSize int, filters map[string]any) ([]models.MCPIntegration, error) {
	orgID, _ := filters["organizationId"].(string)
	if orgID == "" {
		return nil, errors.New("organizationId is required")
	}

	entities, err := p.repo.GetCustomIntegrations(ctx, orgID, true)
	if err != nil {
		return nil, err
	}

	descService := services.GetIntegrationDescriptionService()
	integrations := make([]models.MCPIntegration, 0, len(entities))
	for _, entity := range entities {
		desc := stringValue(entity.Description)
		if desc == "" {
			desc = descService.GetDescription("custom", entity.Name)
		}
		integrations = append(integrations, models.MCPIntegration{
			ID:          entity.ID,
			Name:        entity.Name,
			Description: desc,
			AuthScheme:  string(entity.AuthType),
			AppName:     entity.Name,
			Logo:        stringValue(entity.LogoURL),
			Provider:    models.ProviderCustom,
			BaseURL:     entity.BaseURL,
			Protocol:    entity.Protocol,
			Active:      entity.Active,
		})
	}

	return integrations, nil
}

// GetIntegration retrieves a specific custom integration for an organization.
func (p *CustomProvider) GetIntegration(ctx context.Context, integrationID, organizationID string) (*models.MCPIntegration, error) {
	entity, err := p.repo.GetCustomIntegrationByID(ctx, organizationID, integrationID, false)
	if err != nil {
		return nil, err
	}
	if entity == nil {
		return nil, fmt.Errorf("custom integration '%s' not found", integrationID)
	}

	desc := stringValue(entity.Description)
	if desc == "" {
		desc = services.GetIntegrationDescriptionService().GetDescription("custom", entity.Name)
	}

	return &models.MCPIntegration{
		ID:          entity.ID,
		Name:        entity.Name,
		Description: desc,
		AuthScheme:  string(entity.AuthType),
		AppName:     entity.Name,
		Logo:        stringValue(entity.LogoURL),
		Provider:    models.ProviderCustom,
		BaseURL:     entity.BaseURL,
		Protocol:    entity.Protocol,
		Active:      entity.Active,
	}, nil
}

// GetIntegrationRequiredParams returns required params for custom integrations.
func (p *CustomProvider) GetIntegrationRequiredParams(ctx context.Context, integrationID string) ([]models.MCPRequiredParam, error) {
	return []models.MCPRequiredParam{}, nil
}

// BuildClient creates an MCPClient for a custom integration, decrypting headers and credentials.
func (p *CustomProvider) BuildClient(ctx context.Context, orgID, integrationID string) (*client.MCPClient, error) {
	entity, err := p.repo.GetCustomIntegrationByID(ctx, orgID, integrationID, false)
	if err != nil {
		return nil, err
	}
	if entity == nil {
		return nil, fmt.Errorf("custom integration '%s' not found", integrationID)
	}
	if entity.Protocol == models.ProtocolStdio {
		return nil, errors.New("stdio protocol is disabled for custom integrations")
	}
	if _, err := netguard.ValidateExternalHTTPSURL(entity.BaseURL); err != nil {
		return nil, fmt.Errorf("custom integration URL blocked by SSRF guard: %w", err)
	}

	var decryptAuthFn, decryptHeadersFn func(string) (string, error)
	if p.encryptor != nil {
		decryptAuthFn = func(cipher string) (string, error) {
			return p.encryptor.DecryptForWorkspace(ctx, orgID, kms.PurposeMCPIntegrationAuth, cipher)
		}
		decryptHeadersFn = func(cipher string) (string, error) {
			return p.encryptor.DecryptForWorkspace(ctx, orgID, kms.PurposeMCPIntegrationHeaders, cipher)
		}
	}
	headers, err := crypto.BuildCustomConnectionHeadersWithDecrypters(decryptAuthFn, decryptHeadersFn, string(entity.AuthType), entity.Auth, entity.Headers)
	if err != nil {
		return nil, err
	}

	return client.NewMCPClient(entity.BaseURL, headers, entity.Name, models.ProviderCustom), nil
}

// GetIntegrationTools discovers tools exposed by a custom server.
func (p *CustomProvider) GetIntegrationTools(ctx context.Context, integrationID, organizationID string) ([]models.MCPTool, error) {
	c, err := p.BuildClient(ctx, organizationID, integrationID)
	if err != nil {
		return nil, err
	}

	toolsCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	tools, err := c.GetTools(toolsCtx)
	if err != nil {
		return []models.MCPTool{}, nil
	}

	for i := range tools {
		tools[i].Warning = providers.HasWarning(tools[i].Name)
	}

	return tools, nil
}

// VerifyManagedConnection executes tools check throwing if credentials fail.
func (p *CustomProvider) VerifyManagedConnection(ctx context.Context, integrationID, organizationID string) ([]models.MCPTool, error) {
	c, err := p.BuildClient(ctx, organizationID, integrationID)
	if err != nil {
		return nil, err
	}
	return c.GetTools(ctx)
}

// InitiateConnection links a custom integration to an organization connection.
func (p *CustomProvider) InitiateConnection(ctx context.Context, orgID string, dto models.InitiateConnectionDTO) (*models.MCPConnectionEntity, error) {
	entity, err := p.repo.GetCustomIntegrationByID(ctx, orgID, dto.IntegrationID, false)
	if err != nil {
		return nil, err
	}
	if entity == nil {
		return nil, fmt.Errorf("custom integration '%s' not found", dto.IntegrationID)
	}
	if entity.Protocol == models.ProtocolStdio {
		return nil, errors.New("stdio protocol is disabled for custom integrations")
	}
	if _, err := netguard.ValidateExternalHTTPSURL(entity.BaseURL); err != nil {
		return nil, fmt.Errorf("custom integration URL blocked by SSRF guard: %w", err)
	}

	tools, _ := p.GetIntegrationTools(ctx, dto.IntegrationID, orgID)
	allowedTools := dto.AllowedTools
	if len(allowedTools) == 0 {
		allowedTools = providers.DefaultReadOnlyToolSlugs(tools)
	}

	conn := &models.MCPConnectionEntity{
		OrganizationID: orgID,
		IntegrationID:  dto.IntegrationID,
		Provider:       string(models.ProviderCustom),
		Status:         models.ConnectionStatusActive,
		AppName:        entity.Name,
		MCPURL:         &entity.BaseURL,
		AllowedTools:   allowedTools,
		Metadata: map[string]any{
			"customIntegration": true,
		},
	}

	return conn, nil
}

// DeleteConnection handles connection removal.
func (p *CustomProvider) DeleteConnection(ctx context.Context, connectionID string) error {
	return nil
}

func stringValue(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}
