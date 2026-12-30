package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	cmcontracts "github.com/scandrix/backend/internal/platform/domain/contracts"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"github.com/scandrix/backend/pkg/models"
	"golang.org/x/sync/singleflight"
)

// OAuthTokenRefresher refreshes an expiring OAuth token for non-GitHub VCS providers (GitLab, Bitbucket, Azure, Forgejo).
type OAuthTokenRefresher interface {
	RefreshProviderToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider, conn *models.IntegrationConnection) (string, error)
}

// SCMContextResolver resolves workspace credentials and adapter handles for live SCM operations.
type SCMContextResolver struct {
	source         SCMSourceRepository
	byProvider     map[models.SCMProvider]cmcontracts.ICodeManagementService
	tokenRotator   InstallationTokenSource
	oauthRefresher OAuthTokenRefresher
	refreshSF      singleflight.Group
}

// SetOAuthTokenRefresher attaches a cross-VCS OAuth token refresher guarded by singleflight locking.
func (r *SCMContextResolver) SetOAuthTokenRefresher(refresher OAuthTokenRefresher) {
	if r != nil {
		r.oauthRefresher = refresher
	}
}

// NewSCMContextResolver constructs a shared SCM resolver from full provider adapters.
func NewSCMContextResolver(
	source SCMSourceRepository,
	byProvider map[models.SCMProvider]cmcontracts.ICodeManagementService,
	tokenRotator InstallationTokenSource,
) *SCMContextResolver {
	return &SCMContextResolver{
		source:       source,
		byProvider:   byProvider,
		tokenRotator: tokenRotator,
	}
}

// OrgParamKeySCMMetadata stores non-secret per-provider SCM metadata (self-hosted URL, Azure org, Bitbucket username).
const OrgParamKeySCMMetadata = "scm_connection_metadata"

// SCMConnectionMetadata holds non-secret connection attributes for an SCM provider.
type SCMConnectionMetadata struct {
	BaseURL      string `json:"base_url,omitempty"`
	Organization string `json:"organization,omitempty"`
	Project      string `json:"project,omitempty"`
	Username     string `json:"username,omitempty"`
}

// LoadSCMMetadataMap reads non-secret SCM metadata keyed by canonical provider string.
func LoadSCMMetadataMap(ctx context.Context, source any, wsID uuid.UUID) map[string]SCMConnectionMetadata {
	out := make(map[string]SCMConnectionMetadata)
	store, ok := source.(interface {
		GetOrganizationParameter(ctx context.Context, wsID uuid.UUID, key string) (*models.OrganizationParameter, error)
	})
	if !ok || store == nil || wsID == uuid.Nil {
		return out
	}
	param, err := store.GetOrganizationParameter(ctx, wsID, OrgParamKeySCMMetadata)
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return out
	}
	_ = json.Unmarshal(param.ConfigValue, &out)
	if out == nil {
		out = make(map[string]SCMConnectionMetadata)
	}
	return out
}

func buildSCMCredentials(conn *models.IntegrationConnection, token string, meta SCMConnectionMetadata) map[string]any {
	creds := map[string]any{
		"token": token,
		"org":   conn.AccountName,
	}
	if meta.BaseURL != "" {
		creds["host"] = meta.BaseURL
		creds["baseURL"] = meta.BaseURL
	}
	if meta.Organization != "" {
		creds["org"] = meta.Organization
		creds["organization"] = meta.Organization
	}
	if meta.Project != "" {
		creds["project"] = meta.Project
	}
	if meta.Username != "" {
		creds["username"] = meta.Username
		creds["appPassword"] = token
	}
	return creds
}

// ResolvedSCMContext bundles the tracked repository, adapter, and credentials for one call.
type ResolvedSCMContext struct {
	Tracked    *models.TrackedRepository
	OrgData    types.OrganizationAndTeamData
	Descriptor types.RepositoryDescriptor
	Adapter    cmcontracts.ICodeManagementService
}

// Resolve resolves credentials and returns the SCM adapter for a tracked repository.
func (r *SCMContextResolver) Resolve(ctx context.Context, wsID, repositoryID uuid.UUID) (*ResolvedSCMContext, error) {
	if r == nil || r.source == nil {
		return nil, fmt.Errorf("scm context resolver unavailable")
	}
	tracked, err := r.source.GetTrackedRepositoryByID(ctx, wsID, repositoryID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRepositoryNotFound
		}
		return nil, fmt.Errorf("could not resolve repository: %w", err)
	}
	if tracked == nil {
		return nil, ErrRepositoryNotFound
	}
	if !tracked.IsActive {
		return nil, fmt.Errorf("repository %s is not active: %w", tracked.NamespacePath, ErrNotConnected)
	}
	adapter, ok := r.byProvider[tracked.Provider]
	if !ok || adapter == nil {
		return nil, fmt.Errorf("provider %s: %w", tracked.Provider, ErrNoSCMProvider)
	}
	conn, token, err := r.resolveConnectionToken(ctx, wsID, tracked.Provider)
	if err != nil {
		return nil, err
	}
	owner, name := splitNamespace(tracked.NamespacePath)
	meta := LoadSCMMetadataMap(ctx, r.source, wsID)[string(tracked.Provider)]
	return &ResolvedSCMContext{
		Tracked: tracked,
		OrgData: types.OrganizationAndTeamData{
			OrganizationID:         wsID.String(),
			WorkspaceID:            wsID,
			Provider:               string(tracked.Provider),
			ProviderID:             tracked.ExternalID,
			IntegrationCredentials: buildSCMCredentials(conn, token, meta),
		},
		Descriptor: types.RepositoryDescriptor{
			ID:       tracked.ExternalID,
			Name:     name,
			Owner:    owner,
			FullName: tracked.NamespacePath,
		},
		Adapter: adapter,
	}, nil
}

// ResolveProvider resolves the active adapter and token for a connected workspace provider.
func (r *SCMContextResolver) ResolveProvider(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*ResolvedSCMContext, error) {
	if r == nil || r.source == nil {
		return nil, fmt.Errorf("scm context resolver unavailable")
	}
	adapter, ok := r.byProvider[provider]
	if !ok || adapter == nil {
		return nil, fmt.Errorf("provider %s: %w", provider, ErrNoSCMProvider)
	}
	conn, token, err := r.resolveConnectionToken(ctx, wsID, provider)
	if err != nil {
		return nil, err
	}
	meta := LoadSCMMetadataMap(ctx, r.source, wsID)[string(provider)]
	return &ResolvedSCMContext{
		OrgData: types.OrganizationAndTeamData{
			OrganizationID:         wsID.String(),
			WorkspaceID:            wsID,
			Provider:               string(provider),
			IntegrationCredentials: buildSCMCredentials(conn, token, meta),
		},
		Adapter: adapter,
	}, nil
}

func (r *SCMContextResolver) resolveConnectionToken(ctx context.Context, wsID uuid.UUID, provider models.SCMProvider) (*models.IntegrationConnection, string, error) {
	conn, err := r.source.GetIntegrationConnection(ctx, wsID, provider)
	if err != nil {
		return nil, "", fmt.Errorf("could not read %s credentials: %w", provider, err)
	}
	if conn == nil || !conn.IsConnected {
		return nil, "", fmt.Errorf("%s: %w", provider, ErrNotConnected)
	}
	token := strings.TrimSpace(conn.AccessTokenEnc)
	if provider == models.ProviderGitHub && (conn.AuthType == "app" || token == "") && conn.InstallationID > 0 {
		if r.tokenRotator == nil {
			return nil, "", fmt.Errorf("github app token rotator unavailable: %w", ErrNotConnected)
		}
		minted, tErr := r.tokenRotator.GetInstallationToken(ctx, conn.InstallationID)
		if tErr != nil {
			return nil, "", fmt.Errorf("failed obtaining github installation token: %w", tErr)
		}
		token = minted
	}
	if token == "" && provider != models.ProviderGitHub && r.oauthRefresher != nil {
		refreshed, rErr := r.RefreshProviderTokenSingleflight(ctx, wsID, provider, conn)
		if rErr != nil {
			return nil, "", fmt.Errorf("failed refreshing %s oauth token: %w", provider, rErr)
		}
		token = refreshed
	}
	if token == "" {
		return nil, "", fmt.Errorf("%s credential is empty: %w", provider, ErrNotConnected)
	}
	return conn, token, nil
}

// RefreshProviderTokenSingleflight coalesces concurrent OAuth refresh calls for the same workspace and VCS provider
// so single-use refresh tokens are not rotated twice concurrently.
func (r *SCMContextResolver) RefreshProviderTokenSingleflight(
	ctx context.Context,
	wsID uuid.UUID,
	provider models.SCMProvider,
	conn *models.IntegrationConnection,
) (string, error) {
	if r == nil || r.oauthRefresher == nil {
		return "", fmt.Errorf("%s oauth refresher unavailable: %w", provider, ErrNotConnected)
	}
	sfKey := wsID.String() + ":" + string(provider)
	res, err, _ := r.refreshSF.Do(sfKey, func() (any, error) {
		return r.oauthRefresher.RefreshProviderToken(ctx, wsID, provider, conn)
	})
	if err != nil {
		return "", err
	}
	tok, _ := res.(string)
	if strings.TrimSpace(tok) == "" {
		return "", fmt.Errorf("%s refreshed empty oauth token", provider)
	}
	return tok, nil
}
