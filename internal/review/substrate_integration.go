package review

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/billing/ledger"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/explain"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/platform"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/review/domain"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/verifier"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/sandbox/environments"
	"github.com/scandrix/backend/internal/sandbox/proxy"
	"github.com/scandrix/backend/internal/security/archreview"
	"github.com/scandrix/backend/pkg/models"
)

func (o *Orchestrator) initPlatformSubsystems(repo *database.Repository) {
	o.walkthroughMgr = NewLivingWalkthroughManager(nil, nil)
	o.formalVerifier = verifier.NewFormalVerifier(nil, nil, verifier.DefaultFormalSolverTimeout)
	if repo == nil || repo.Client() == nil {
		return
	}
	dbc := repo.Client()
	o.configStore = configengine.NewPostgresConfigStore(dbc)
	o.knowledgeStore = docdiscovery.NewPostgresKnowledgeRepoStore(dbc)
	o.guidelineSvc = rules.NewCrossRepoGuidelineService(nil, nil, rules.NewPostgresGuidelinePreferenceStore(dbc))
	o.creditLedger = ledger.NewService(ledger.NewPostgresLedgerStore(dbc), ledger.NewOutboxNotifier(dbc))
	o.walkthroughMgr = NewLivingWalkthroughManager(NewPostgresWalkthroughStore(dbc), nil)
	o.slopStore = NewPostgresSlopStore(dbc)
	o.riskApprovalStore = NewPostgresMergeRiskApprovalStore(dbc)
	o.checkOverrideStore = gates.NewPostgresCheckOverrideStore(dbc)
	o.secArchStore = archreview.NewStore(dbc)
	o.formalVerifier = verifier.NewFormalVerifier(verifier.NewPostgresFormalVerificationStore(dbc), nil, verifier.DefaultFormalSolverTimeout)
	o.issueIntelStore = issues.NewPostgresIntelStore(dbc)
	o.explainStore = explain.NewPostgresStore(dbc)
}

func (o *Orchestrator) SetCredentialBroker(b *proxy.CredentialBroker) { o.credentialBroker = b }
func (o *Orchestrator) SetCreditLedger(l *ledger.Service)             { o.creditLedger = l }
func (o *Orchestrator) SetKnowledgeStore(k *docdiscovery.PostgresKnowledgeRepoStore) {
	o.knowledgeStore = k
}
func (o *Orchestrator) SetConfigStore(c *configengine.PostgresConfigStore) { o.configStore = c }

// dbSevenStepConfigProvider bridges PostgresConfigStore, org parameters, and repository settings
// into configengine.SevenStepConfigProvider.
type dbSevenStepConfigProvider struct {
	db             *database.Client
	store          *configengine.PostgresConfigStore
	orgParamReader OrgParamReader
	settingsReader repositorySettingsReader
}

func (p *dbSevenStepConfigProvider) GetOrganizationConfig(ctx context.Context, orgID uuid.UUID) (*domain.CodeReviewConfig, error) {
	if p.orgParamReader == nil || orgID == uuid.Nil {
		return nil, nil
	}
	param, err := p.orgParamReader.GetOrganizationParameter(ctx, orgID, "code_review_config")
	if err != nil || param == nil || len(param.ConfigValue) == 0 {
		return nil, nil
	}
	var cfg domain.CodeReviewConfig
	if json.Unmarshal(param.ConfigValue, &cfg) != nil {
		return nil, nil
	}
	return &cfg, nil
}
func (p *dbSevenStepConfigProvider) GetTeamConfig(ctx context.Context, orgID, teamID uuid.UUID) (*domain.CodeReviewConfig, error) {
	return nil, nil
}
func (p *dbSevenStepConfigProvider) GetRepositoryConfig(ctx context.Context, orgID, repoID uuid.UUID) (*domain.CodeReviewConfig, error) {
	if p.settingsReader == nil || orgID == uuid.Nil || repoID == uuid.Nil {
		return nil, nil
	}
	settings, err := p.settingsReader.GetRepositoryReviewSettings(ctx, orgID, repoID)
	if err != nil || len(settings.CodeReviewConfig) == 0 {
		return nil, nil
	}
	raw, _ := json.Marshal(settings.CodeReviewConfig)
	var cfg domain.CodeReviewConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return nil, nil
	}
	return &cfg, nil
}
func (p *dbSevenStepConfigProvider) GetRepositoryTeamID(ctx context.Context, orgID, repoID uuid.UUID) (*uuid.UUID, error) {
	return nil, nil
}
func (p *dbSevenStepConfigProvider) GetCentralRepoConfig(ctx context.Context, orgID uuid.UUID) (*configengine.InRepoConfiguration, error) {
	if p.db == nil || orgID == uuid.Nil {
		return nil, nil
	}
	var raw []byte
	err := p.db.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT sparse_patch
			FROM public.workspace_config_policies
			WHERE workspace_id = $1 AND scope = 'CENTRAL_CONFIG' AND repository_id IS NULL
			LIMIT 1
		`, orgID).Scan(&raw)
	})
	if err != nil || len(raw) == 0 {
		return nil, nil
	}
	var cfg configengine.InRepoConfiguration
	if json.Unmarshal(raw, &cfg) != nil {
		return nil, nil
	}
	return &cfg, nil
}
func (p *dbSevenStepConfigProvider) GetRepoSparseUIConfig(ctx context.Context, orgID, repoID uuid.UUID) (*configengine.SparseUIConfigPatch, error) {
	if p.store == nil || repoID == uuid.Nil {
		return nil, nil
	}
	return p.store.LoadSparseUIConfig(ctx, orgID, repoID)
}
func (p *dbSevenStepConfigProvider) GetWorkspaceLockConfig(ctx context.Context, orgID uuid.UUID) (*configengine.LockedPolicySettings, error) {
	if p.db == nil || orgID == uuid.Nil {
		return nil, nil
	}
	var cfgRaw, keysRaw []byte
	var enforce bool
	var branch string
	err := p.db.ExecWithTenant(ctx, orgID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT sparse_patch, locked_keys, enforce_protected_branch, protected_branch
			FROM public.workspace_config_policies
			WHERE workspace_id = $1 AND scope = 'WORKSPACE_LOCK' AND repository_id IS NULL
			LIMIT 1
		`, orgID).Scan(&cfgRaw, &keysRaw, &enforce, &branch)
	})
	if err != nil {
		return nil, nil
	}
	var out configengine.LockedPolicySettings
	out.EnforceProtectedBranch = enforce
	out.ProtectedBranch = branch
	_ = json.Unmarshal(cfgRaw, &out.Config)
	_ = json.Unmarshal(keysRaw, &out.LockedKeys)
	return &out, nil
}
func (p *dbSevenStepConfigProvider) SaveConfigSnapshot(ctx context.Context, snap configengine.ConfigSnapshotRecord) error {
	if p.store == nil {
		return nil
	}
	return p.store.SaveConfigSnapshot(ctx, snap)
}

func (o *Orchestrator) applySevenStepConfigAndSnapshot(ctx context.Context, task ExecutionTask, patches []*diff.FilePatch) (configengine.CascadeResolutionResult, []string) {
	if o == nil || o.configStore == nil || task.WorkspaceID == uuid.Nil {
		return configengine.CascadeResolutionResult{}, nil
	}
	var dbClient *database.Client
	if o.repo != nil {
		dbClient = o.repo.Client()
	}
	provider := &dbSevenStepConfigProvider{
		db:             dbClient,
		store:          o.configStore,
		orgParamReader: o.orgParamReader,
		settingsReader: o.settingsReader,
	}
	parser := configengine.NewInRepoConfigParser()
	// Load repository configuration ONLY from protected BaseBranch (never untrusted PR diff patches, P0-07).
	var protectedInRepo *configengine.InRepoConfiguration
	var crossRepoRefs []string
	if task.SCMAdapter != nil && task.RepoNamespace != "" && strings.TrimSpace(task.BaseBranch) != "" {
		for _, candidate := range []string{".scandrix.yaml", ".scandrix.yml", ".scandrix/config.yaml", ".scandrix/config.yml"} {
			raw, fErr := task.SCMAdapter.GetFileContent(ctx, task.RepoNamespace, task.BaseBranch, candidate)
			if fErr == nil && len(raw) > 0 {
				if parsed, _, pErr := parser.ParseContent(candidate, raw); pErr == nil && parsed != nil {
					protectedInRepo = parsed
					break
				}
			}
		}
	}
	if protectedInRepo != nil && len(protectedInRepo.CustomRulesPaths) > 0 {
		for _, p := range protectedInRepo.CustomRulesPaths {
			if strings.Contains(p, ":") {
				crossRepoRefs = append(crossRepoRefs, p)
			}
		}
	}

	resolver := configengine.NewCascadeResolver(provider, parser)
	res, err := resolver.ResolveSevenStep(ctx, configengine.SevenStepResolveInput{
		WorkspaceID:           task.WorkspaceID,
		RepositoryID:          task.RepositoryID,
		ReviewID:              &task.ReviewID,
		SourceBranch:          task.BaseBranch,
		ProtectedBranch:       task.BaseBranch,
		InRepoConfig:          protectedInRepo,
		ProtectedInRepoConfig: protectedInRepo,
		PersistSnapshot:       true,
	})
	if err != nil {
		slog.Debug("7-step config snapshot skipped or warned", "review_id", task.ReviewID, "error", err)
		return configengine.CascadeResolutionResult{}, crossRepoRefs
	}
	return res, crossRepoRefs
}

type scmCrossRepoBridge struct {
	repo    *database.Repository
	adapter platform.SCMAdapter
}

func (b *scmCrossRepoBridge) CanUserReadRepo(ctx context.Context, userID, workspaceID uuid.UUID, repoSlug string) (bool, error) {
	if b.repo == nil || workspaceID == uuid.Nil {
		return false, nil
	}
	repos, err := b.repo.ListTrackedRepositories(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	for _, r := range repos {
		if strings.EqualFold(strings.TrimSpace(r.NamespacePath), strings.TrimSpace(repoSlug)) && r.IsActive {
			return true, nil
		}
	}
	return false, nil
}

func (b *scmCrossRepoBridge) FetchGuidelineFile(ctx context.Context, repoSlug, filePath, ref string) (string, error) {
	if b.adapter == nil {
		return "", errors.New("SCM adapter unavailable")
	}
	if ref == "" {
		ref = "main"
	}
	raw, err := b.adapter.GetFileContent(ctx, repoSlug, ref, filePath)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (o *Orchestrator) isTargetRepoPublicFailClosed(ctx context.Context, task ExecutionTask) bool {
	if o == nil || o.repo == nil || o.repo.Client() == nil || task.WorkspaceID == uuid.Nil || task.RepositoryID == uuid.Nil {
		return true
	}
	isPublic := true
	err := o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COALESCE(is_public, true)
			FROM public.tracked_repositories
			WHERE id = $1
		`, task.RepositoryID).Scan(&isPublic)
	})
	if err != nil {
		return true
	}
	return isPublic
}

func (o *Orchestrator) appendConnectedKnowledgeAndCrossRepoContext(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	existingCustomRules string,
	crossRepoRefs []string,
) string {
	var sb strings.Builder
	if strings.TrimSpace(existingCustomRules) != "" {
		sb.WriteString(existingCustomRules)
	}

	if o != nil && o.knowledgeStore != nil && task.WorkspaceID != uuid.Nil {
		isPublic := o.isTargetRepoPublicFailClosed(ctx, task)
		chunks, err := o.knowledgeStore.QueryKnowledgeChunks(ctx, task.WorkspaceID, docdiscovery.KnowledgeChunkQuery{
			TargetRepoIsPublic: isPublic,
			Limit:              6,
		})
		if err == nil && len(chunks) > 0 {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString("### Connected Workspace Knowledge Context\n")
			for _, ch := range chunks {
				sb.WriteString("- [")
				sb.WriteString(ch.FilePath)
				sb.WriteString("] ")
				snippet := strings.TrimSpace(ch.Content)
				if len(snippet) > 1200 {
					snippet = snippet[:1200] + "..."
				}
				sb.WriteString(snippet)
				sb.WriteByte('\n')
			}
		}
	}

	if o != nil && len(crossRepoRefs) > 0 && o.repo != nil && o.repo.Client() != nil {
		var changedPaths []string
		for _, p := range patches {
			if p.NewPath != "" {
				changedPaths = append(changedPaths, p.NewPath)
			} else if p.OldPath != "" {
				changedPaths = append(changedPaths, p.OldPath)
			}
		}
		bridge := &scmCrossRepoBridge{repo: o.repo, adapter: task.SCMAdapter}
		svc := rules.NewCrossRepoGuidelineService(bridge, bridge, rules.NewPostgresGuidelinePreferenceStore(o.repo.Client()))
		if entries, _, err := svc.ResolveForReview(ctx, task.WorkspaceID, uuid.Nil, crossRepoRefs, changedPaths); err == nil && len(entries) > 0 {
			if sb.Len() > 0 {
				sb.WriteString("\n\n")
			}
			sb.WriteString("### Cross-Repository Review Guidelines\n")
			for _, e := range entries {
				sb.WriteString("- [")
				sb.WriteString(e.SourceRepo)
				sb.WriteByte(':')
				sb.WriteString(e.FilePath)
				sb.WriteString("] ")
				snippet := strings.TrimSpace(e.Content)
				if len(snippet) > 1200 {
					snippet = snippet[:1200] + "..."
				}
				sb.WriteString(snippet)
				sb.WriteByte('\n')
			}
		}
	}

	return sb.String()
}

func (o *Orchestrator) reserveFundedPRCredits(ctx context.Context, task ExecutionTask, patchCount int) (uuid.UUID, bool, error) {
	if o == nil || o.creditLedger == nil || o.repo == nil || o.repo.Client() == nil || task.WorkspaceID == uuid.Nil {
		return uuid.Nil, false, nil
	}
	var hasBalanceRow bool
	_ = o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
		var exists int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM public.workspace_credit_balances WHERE workspace_id = $1`, task.WorkspaceID).Scan(&exists); err == nil {
			hasBalanceRow = true
		}
		return nil
	})
	if !hasBalanceRow {
		return uuid.Nil, false, nil
	}
	units := int64(patchCount)
	if units <= 0 {
		units = 1
	}
	resID := task.ReviewID
	if resID == uuid.Nil {
		resID = uuid.New()
	}
	_, _, err := o.creditLedger.Reserve(ctx, ledger.ReserveRequest{
		WorkspaceID:    task.WorkspaceID,
		ReservationID:  resID,
		IdempotencyKey: "pr-reserve:" + resID.String(),
		Operation:      ledger.OpPRReview,
		EstimatedUnits: units,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrInsufficientCredits) {
			return uuid.Nil, false, err
		}
		slog.Warn("Credit ledger reservation skipped due to transient store error", "workspace_id", task.WorkspaceID, "error", err)
		return uuid.Nil, false, nil
	}
	return resID, true, nil
}

func (o *Orchestrator) settleFundedPRCredits(task ExecutionTask, resID uuid.UUID, patchCount int) {
	if o == nil || o.creditLedger == nil || resID == uuid.Nil || task.WorkspaceID == uuid.Nil {
		return
	}
	units := int64(patchCount)
	if units <= 0 {
		units = 1
	}
	_, _, _ = o.creditLedger.Settle(context.Background(), ledger.SettleRequest{
		WorkspaceID:    task.WorkspaceID,
		ReservationID:  resID,
		IdempotencyKey: "pr-settle:" + resID.String(),
		Operation:      ledger.OpPRReview,
		ActualUnits:    units,
	})
}

func (o *Orchestrator) attachCredentialProxyGrant(task ExecutionTask, params *contracts.CreateSandboxParams) string {
	if o == nil || o.credentialBroker == nil || params == nil {
		return ""
	}
	host := scmAllowedHost(task.Provider)
	handle, err := o.credentialBroker.IssueHandle(proxy.SessionGrant{
		WorkspaceID:     task.WorkspaceID.String(),
		SandboxID:       task.ReviewID.String(),
		AllowedGitHosts: []string{host},
		GitUsername:     params.AuthUsername,
		GitToken:        params.AuthToken,
	})
	if err != nil {
		slog.Warn("Failed issuing sandbox opaque proxy handle", "review_id", task.ReviewID, "error", err)
		return ""
	}
	if params.SandboxMetadata == nil {
		params.SandboxMetadata = make(map[string]string)
	}
	for k, v := range handle.SandboxEnv() {
		params.SandboxMetadata[k] = v
	}
	if handle.ProxyBaseURL != "" {
		params.AuthToken = ""
	}
	return handle.Handle
}

type sandboxEnvExecutor struct {
	sbx contracts.SandboxInstance
}

func (s *sandboxEnvExecutor) RestoreSnapshot(ctx context.Context, snapshotID string) error {
	if s == nil || s.sbx == nil {
		return contracts.ErrSnapshotUnsupported
	}
	capSbx, ok := s.sbx.(contracts.SnapshotCapableSandbox)
	if !ok {
		return contracts.ErrSnapshotUnsupported
	}
	return capSbx.RestoreSnapshot(ctx, snapshotID)
}

func (s *sandboxEnvExecutor) ProbePortsInSandbox(ctx context.Context, ports []environments.PortProbe, timeout time.Duration) error {
	if s == nil || s.sbx == nil {
		return errors.New("sandbox instance is required")
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	return environments.WaitForPortsInSandbox(ctx, func(probeCtx context.Context, cmd string, env map[string]string) error {
		res, err := s.sbx.Run(probeCtx, cmd, env, timeout+5*time.Second)
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return errors.New("sandbox port probe failed: " + res.Stderr)
		}
		return nil
	}, ports, timeout)
}
func (s *sandboxEnvExecutor) RunCommand(ctx context.Context, command string, env map[string]string) error {
	res, err := s.sbx.Run(ctx, command, env, 90*time.Second)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errors.New("sandbox command exited non-zero: " + res.Stderr)
	}
	return nil
}

// compileAndSaveExplainSnapshot best-effort compiles and persists a commit-pinned Explain snapshot
// after a PR review completes so the Explain workspace is immediately populated.
func (o *Orchestrator) compileAndSaveExplainSnapshot(
	ctx context.Context,
	task ExecutionTask,
	patches []*diff.FilePatch,
	allFindings []models.CodeFinding,
) {
	if o == nil || o.explainStore == nil || task.WorkspaceID == uuid.Nil || task.RepositoryID == uuid.Nil || task.PullNumber <= 0 {
		return
	}
	files := make([]explain.SemanticFileInput, 0, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		fp := strings.TrimSpace(p.NewPath)
		if fp == "" || fp == "/dev/null" {
			fp = strings.TrimSpace(p.OldPath)
		}
		if fp == "" {
			continue
		}
		var patchBuf, newBuf strings.Builder
		for _, hk := range p.Hunks {
			patchBuf.WriteString(hk.Header + "\n")
			for _, ln := range hk.Lines {
				switch ln.Type {
				case diff.LineAddition:
					patchBuf.WriteString("+" + ln.Content + "\n")
					newBuf.WriteString(ln.Content + "\n")
				case diff.LineDeletion:
					patchBuf.WriteString("-" + ln.Content + "\n")
				default:
					patchBuf.WriteString(" " + ln.Content + "\n")
					newBuf.WriteString(ln.Content + "\n")
				}
			}
		}
		status := "modified"
		if p.IsNew {
			status = "added"
		} else if p.IsDeleted {
			status = "removed"
		}
		files = append(files, explain.SemanticFileInput{
			FilePath:   fp,
			OldPath:    p.OldPath,
			Status:     status,
			Patch:      patchBuf.String(),
			NewContent: newBuf.String(),
		})
	}
	isPublic := true
	if task.IsPrivateRepo != nil && *task.IsPrivateRepo {
		isPublic = false
	}
	prov := strings.ToLower(strings.TrimSpace(string(task.Provider)))
	if prov == "" {
		prov = "github"
	}
	snap := explain.CompileChangeStack(explain.CompileInput{
		WorkspaceID:  task.WorkspaceID,
		RepositoryID: task.RepositoryID,
		Provider:     prov,
		PullNumber:   task.PullNumber,
		ReviewRunID:  task.ReviewID,
		HeadSHA:      task.HeadSHA,
		BaseSHA:      task.BaseSHA,
		IsPublicRepo: isPublic,
		Files:        files,
		Findings:     allFindings,
	})
	if _, err := o.explainStore.SaveSnapshot(ctx, snap); err != nil {
		slog.Debug("Explain snapshot persistence warning", "review_id", task.ReviewID, "error", err)
	}
}
func (s *sandboxEnvExecutor) CaptureSnapshot(ctx context.Context) (string, error) {
	if s == nil || s.sbx == nil {
		return "", contracts.ErrSnapshotUnsupported
	}
	capSbx, ok := s.sbx.(contracts.SnapshotCapableSandbox)
	if !ok {
		return "", contracts.ErrSnapshotUnsupported
	}
	return capSbx.CaptureSnapshot(ctx)
}

func (o *Orchestrator) prepareCodingEnvironmentInSandbox(ctx context.Context, task ExecutionTask, sbx contracts.SandboxInstance, env map[string]string) {
	if o == nil || o.repo == nil || o.repo.Client() == nil || sbx == nil || task.WorkspaceID == uuid.Nil {
		return
	}
	var spec environments.EnvironmentSpec
	var setupRaw, startupRaw, portsRaw []byte
	err := o.repo.Client().ExecWithTenant(ctx, task.WorkspaceID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, repository_id, name, provider, base_branch, setup_commands, startup_commands, snapshot_id, snapshot_hash, snapshot_status, ports, readiness_timeout_sec
			FROM public.coding_environments
			WHERE workspace_id = $1 AND (repository_id = $2 OR repository_id IS NULL)
			ORDER BY (repository_id IS NOT NULL) DESC, updated_at DESC
			LIMIT 1
		`, task.WorkspaceID, task.RepositoryID).Scan(
			&spec.ID, &spec.WorkspaceID, &spec.RepositoryID, &spec.Name, &spec.Provider, &spec.BaseBranch,
			&setupRaw, &startupRaw, &spec.SnapshotID, &spec.SnapshotHash, &spec.SnapshotStatus, &portsRaw, &spec.ReadinessTimeoutSec,
		)
	})
	if err != nil {
		return
	}
	_ = json.Unmarshal(setupRaw, &spec.SetupCommands)
	_ = json.Unmarshal(startupRaw, &spec.StartupCommands)
	_ = json.Unmarshal(portsRaw, &spec.Ports)

	mgr := environments.NewManager(environments.NewPostgresEnvironmentStore(o.repo.Client()))
	if _, err := mgr.EnsureReady(ctx, spec, &sandboxEnvExecutor{sbx: sbx}, env); err != nil {
		slog.Warn("Coding environment startup warning inside sandbox", "review_id", task.ReviewID, "env_name", spec.Name, "error", err)
	}
}

func scmAllowedHost(p models.SCMProvider) string {
	switch p {
	case models.ProviderGitLab:
		return "gitlab.com"
	case models.ProviderBitbucket:
		return "bitbucket.org"
	case models.ProviderAzure:
		return "dev.azure.com"
	case models.ProviderForgejo:
		return "codeberg.org"
	default:
		return "github.com"
	}
}
