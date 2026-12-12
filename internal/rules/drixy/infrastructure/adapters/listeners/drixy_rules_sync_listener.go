// ═══════════════════════════════════════════════════════════════
// ScanDrix AI - Enterprise Rule System
// File: drixy_rules_sync_listener.go
// ═══════════════════════════════════════════════════════════════

package listeners

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/rules/drixy/domain/interfaces"
	"github.com/scandrix/backend/internal/rules/drixy/domain/utils"
	"github.com/scandrix/backend/internal/rules/drixy/infrastructure/adapters/services"
	"golang.org/x/sync/singleflight"
)

// PullRequestClosedEvent models SCM webhook events for merged pull requests.
type PullRequestClosedEvent struct {
	OrganizationID string
	TeamID         string
	RepositoryID   string
	RepositoryName string
	Merged         bool
	BaseBranch     string
	ModifiedFiles  []string
}

// SyncJobEnqueuer offloads rule synchronization to a durable asynchronous worker queue/outbox.
type SyncJobEnqueuer interface {
	EnqueueRuleSync(ctx context.Context, params services.SyncRepositoryParams) error
}

// DrixyRulesSyncListener responds to merged pull requests by triggering automatic rule synchronization.
// Uses per-repository singleflight deduplication (and optional async queue offloading) so unrelated
// repositories never serialize behind a global lock during traffic bursts.
type DrixyRulesSyncListener struct {
	syncService  *services.DrixyRulesSyncService
	rulesService *services.DrixyRulesService
	enqueuer     SyncJobEnqueuer
	syncGroup    singleflight.Group
}

// NewDrixyRulesSyncListener constructs a new listener instance.
func NewDrixyRulesSyncListener(
	syncService *services.DrixyRulesSyncService,
	rulesService *services.DrixyRulesService,
) *DrixyRulesSyncListener {
	return &DrixyRulesSyncListener{
		syncService:  syncService,
		rulesService: rulesService,
	}
}

// WithSyncEnqueuer attaches an async outbox/queue enqueuer so webhook handlers return without blocking on LLM/git I/O.
func (l *DrixyRulesSyncListener) WithSyncEnqueuer(enqueuer SyncJobEnqueuer) *DrixyRulesSyncListener {
	l.enqueuer = enqueuer
	return l
}

// IsSupportedRuleChangePath checks whether a modified path in a merged PR is a Drixy/ScanDrix or IDE/agent rule file.
func IsSupportedRuleChangePath(path string) bool {
	if path == "" {
		return false
	}
	clean := strings.TrimPrefix(strings.TrimPrefix(strings.ReplaceAll(path, "\\", "/"), "./"), "/")
	lower := strings.ToLower(clean)
	return utils.IsDrixyRuleTemplateFile(clean) ||
		utils.IsIdeRuleSource(clean) ||
		strings.HasPrefix(lower, ".scandrix/rules/") ||
		strings.HasPrefix(lower, ".drixy/rules/")
}

// HandlePullRequestClosed inspects merged PR file changes and triggers coalesced rule sync when rule files change.
func (l *DrixyRulesSyncListener) HandlePullRequestClosed(ctx context.Context, event PullRequestClosedEvent) error {
	if !event.Merged {
		return nil
	}

	hasRuleFileChanges := false
	for _, f := range event.ModifiedFiles {
		if IsSupportedRuleChangePath(f) {
			hasRuleFileChanges = true
			break
		}
	}
	if !hasRuleFileChanges {
		return nil
	}

	syncParams := services.SyncRepositoryParams{
		OrganizationID: event.OrganizationID,
		TeamID:         event.TeamID,
		RepositoryID:   event.RepositoryID,
		RepositoryName: event.RepositoryName,
		DefaultBranch:  event.BaseBranch,
	}

	sfKey := event.OrganizationID + ":" + event.RepositoryID + ":" + event.BaseBranch
	_, err, _ := l.syncGroup.Do(sfKey, func() (any, error) {
		if l.enqueuer != nil {
			enqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := l.enqueuer.EnqueueRuleSync(enqCtx, syncParams); err != nil {
				slog.Warn("Failed enqueuing async rule sync; falling back to bounded inline sync",
					"repo", event.RepositoryName, "error", err)
			} else {
				return nil, nil
			}
		}

		ctxTimeout, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()

		slog.Info("Detected rule/instruction file modifications in merged PR; synchronizing rules",
			"repo", event.RepositoryName, "branch", event.BaseBranch)

		if _, err := l.syncService.SyncRepositoryMainFast(ctxTimeout, syncParams); err != nil {
			slog.Warn("Failed synchronizing repository rules after merge",
				"repo", event.RepositoryName, "error", err)
			return nil, err
		}
		return nil, nil
	})

	return err
}

// IsGlobalSourceRepository checks if a repository is configured as the organization-wide global rules source.
func (l *DrixyRulesSyncListener) IsGlobalSourceRepository(config *interfaces.GlobalRulesSourceConfig, repoID string) bool {
	if config == nil {
		return false
	}
	for _, r := range config.Repositories {
		if r.ID == repoID {
			return true
		}
	}
	return false
}
