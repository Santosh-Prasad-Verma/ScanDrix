package llm

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/scandrix/backend/internal/security/kms"
	"github.com/scandrix/backend/pkg/models"
)

// WorkspaceTenantStore abstracts workspace-scoped BYOK and sovereignty parameter reads.
type WorkspaceTenantStore interface {
	GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	GetDecryptedIntegrationToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (string, error)
	TenantKMSRouter() *kms.TenantKMSRouter
}

// TenantScopedAgentRunner resolves workspace-specific BYOK credentials and data sovereignty
// policies dynamically per agent turn instead of pinning every tenant to one startup slot.
type TenantScopedAgentRunner struct {
	gateway  *Gateway
	store    WorkspaceTenantStore
	fallback contracts.AgentRunner
}

// NewTenantScopedAgentRunner builds a tenant-aware AgentRunner backed by Gateway and WorkspaceTenantStore.
func NewTenantScopedAgentRunner(
	gateway *Gateway,
	store WorkspaceTenantStore,
	fallback contracts.AgentRunner,
) *TenantScopedAgentRunner {
	return &TenantScopedAgentRunner{
		gateway:  gateway,
		store:    store,
		fallback: fallback,
	}
}

func extractOrgIDFromAgentTurn(input contracts.AgentRunInput, toolCtx contracts.ToolContext) string {
	if toolCtx.Services != nil {
		if v, ok := toolCtx.Services["organization_id"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if input.TelemetryMetadata != nil {
		if v, ok := input.TelemetryMetadata["organization_id"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// Run resolves the caller workspace's BYOK slots and sovereignty policy, then executes the turn
// with bounded candidate failover.
func (r *TenantScopedAgentRunner) Run(
	ctx context.Context,
	spec contracts.AgentSpec,
	input contracts.AgentRunInput,
	toolCtx contracts.ToolContext,
) (*contracts.RunState, error) {
	orgStr := extractOrgIDFromAgentTurn(input, toolCtx)
	if r == nil || r.gateway == nil || r.store == nil || orgStr == "" {
		if r != nil && r.fallback != nil {
			return r.fallback.Run(ctx, spec, input, toolCtx)
		}
		return nil, fmt.Errorf("agent runner unavailable: missing tenant or gateway configuration")
	}

	wsID, parseErr := uuid.Parse(orgStr)
	if parseErr != nil || wsID == uuid.Nil {
		if r.fallback != nil {
			return r.fallback.Run(ctx, spec, input, toolCtx)
		}
		return nil, fmt.Errorf("invalid organization_id %q for agent turn", orgStr)
	}

	req := ReviewRequest{
		WorkspaceID: wsID,
	}

	// 1. Load workspace sovereignty policy (fail closed on malformed policy).
	if param, err := r.store.GetOrganizationParameter(ctx, wsID, "data_sovereignty_config"); err == nil && param != nil && len(param.ConfigValue) > 0 {
		pol, polErr := ParseSovereigntyPolicy(param.ConfigValue)
		if polErr != nil {
			return nil, fmt.Errorf("invalid workspace data_sovereignty_config: %w", polErr)
		}
		req.Sovereignty = pol
	}

	// 2. Load workspace v2 BYOK config with tenant CMEK router, then legacy provider tokens.
	if param, err := r.store.GetOrganizationParameter(ctx, wsID, "byok_config"); err == nil && param != nil {
		if migrated, err := byok.MigrateLegacyToV2(param.ConfigValue); err == nil && migrated != nil && len(migrated.Models) > 0 {
			migrated.WorkspaceID = wsID
			migrated.KMSRouter = r.store.TenantKMSRouter()
			req.BYOKConfig = migrated
		}
	}
	if req.BYOKConfig == nil {
		if tok, _ := r.store.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("anthropic")); tok != "" {
			req.BYOKAnthropicKey = tok
		}
		if tok, _ := r.store.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("openai")); tok != "" {
			req.BYOKOpenAIKey = tok
		}
		if tok, _ := r.store.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("gemini")); tok != "" {
			req.BYOKGeminiKey = tok
		}
		if tok, _ := r.store.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("deepseek")); tok != "" {
			req.BYOKDeepSeekKey = tok
		}
		if tok, _ := r.store.GetDecryptedIntegrationToken(ctx, wsID, models.SCMProvider("openrouter")); tok != "" {
			req.BYOKOpenRouterKey = tok
		}
	}

	candidates, err := r.gateway.ResolveReviewSlotCandidates(req)
	if err != nil {
		return nil, err
	}

	zeroRetention := req.Sovereignty != nil && req.Sovereignty.ZeroDiffRetention
	opName := "AgentTurn:" + spec.RunName
	state, _, callErr := executeWithCandidateFallback(ctx, candidates, req.Sovereignty, opName, func(attemptCtx context.Context, slot *byok.NormalizedModel) (*contracts.RunState, error) {
		runnerInst, buildErr := r.gateway.Engine().BuildAgentRunnerWithOptions(*slot, zeroRetention)
		if buildErr != nil {
			return nil, buildErr
		}
		return runnerInst.Run(attemptCtx, spec, input, toolCtx)
	})
	return state, callErr
}
