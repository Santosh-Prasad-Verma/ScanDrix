// Package cancellation provides immediate abortion of running review jobs
// when a pull request is force-pushed or synchronized with a newer commit SHA.
// This prevents diff line-drift (HTTP 422) and saves expensive LLM token costs.
package cancellation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// CancellationSignal models the abort notification broadcast across Redis pub/sub.
type CancellationSignal struct {
	WorkspaceID   string `json:"workspace_id,omitempty"`
	RepoNamespace string `json:"repo_namespace"`
	RepoID        string `json:"repo_id,omitempty"`
	PullNumber    int    `json:"pull_number"`
	SupersededBy  string `json:"superseded_by"`
	Timestamp     int64  `json:"timestamp"`
}

func FormatChannel(repoKey string, pullNumber int) string {
	return FormatWorkspaceChannel("", repoKey, pullNumber)
}

// FormatWorkspaceChannel builds a tenant-namespaced Redis pub/sub channel for PR cancellation.
func FormatWorkspaceChannel(workspaceID, repoKey string, pullNumber int) string {
	cleanWS := strings.ToLower(strings.TrimSpace(workspaceID))
	cleanKey := strings.ToLower(strings.TrimSpace(repoKey))
	if cleanWS == "" {
		return fmt.Sprintf("cancel:pr:%s:%d", cleanKey, pullNumber)
	}
	return fmt.Sprintf("cancel:pr:%s:%s:%d", cleanWS, cleanKey, pullNumber)
}

// PublishSuperseded broadcasts an abort signal over Redis when a newer commit arrives on a PR.
func PublishSuperseded(
	ctx context.Context,
	rdb *redis.Client,
	repoNamespace string,
	repoID string,
	pullNumber int,
	newHeadSHA string,
) error {
	return PublishSupersededForWorkspace(ctx, rdb, "", repoNamespace, repoID, pullNumber, newHeadSHA)
}

// PublishSupersededForWorkspace broadcasts a workspace-scoped abort signal over Redis.
func PublishSupersededForWorkspace(
	ctx context.Context,
	rdb *redis.Client,
	workspaceID string,
	repoNamespace string,
	repoID string,
	pullNumber int,
	newHeadSHA string,
) error {
	if rdb == nil || pullNumber <= 0 || newHeadSHA == "" {
		return nil
	}

	payload, err := json.Marshal(CancellationSignal{
		WorkspaceID:   strings.TrimSpace(workspaceID),
		RepoNamespace: repoNamespace,
		RepoID:        repoID,
		PullNumber:    pullNumber,
		SupersededBy:  newHeadSHA,
		Timestamp:     time.Now().Unix(),
	})
	if err != nil {
		return fmt.Errorf("marshal cancellation signal: %w", err)
	}

	var channels []string
	if repoNamespace != "" {
		channels = append(channels, FormatWorkspaceChannel(workspaceID, repoNamespace, pullNumber))
	}
	if repoID != "" && repoID != repoNamespace {
		channels = append(channels, FormatWorkspaceChannel(workspaceID, repoID, pullNumber))
	}

	for _, ch := range channels {
		if err := rdb.Publish(ctx, ch, payload).Err(); err != nil {
			slog.Warn("Failed publishing superseded cancellation signal", "channel", ch, "error", err)
		} else {
			slog.Info("Published superseded PR cancellation signal", "channel", ch, "new_sha", newHeadSHA)
		}
	}

	return nil
}

// WatchSuperseded listens for cancellation signals on the given PR.
// If an abort signal arrives with a different commit SHA, onCancel is invoked immediately.
// The caller must call the returned cleanup function when execution concludes.
func WatchSuperseded(
	ctx context.Context,
	rdb *redis.Client,
	repoNamespace string,
	repoID string,
	pullNumber int,
	currentHeadSHA string,
	onCancel func(newerSHA string),
) (cleanup func()) {
	return WatchSupersededForWorkspace(ctx, rdb, "", repoNamespace, repoID, pullNumber, currentHeadSHA, onCancel)
}

// WatchSupersededForWorkspace listens for workspace-scoped cancellation signals on the given PR.
func WatchSupersededForWorkspace(
	ctx context.Context,
	rdb *redis.Client,
	workspaceID string,
	repoNamespace string,
	repoID string,
	pullNumber int,
	currentHeadSHA string,
	onCancel func(newerSHA string),
) (cleanup func()) {
	if rdb == nil || pullNumber <= 0 || currentHeadSHA == "" {
		return func() {}
	}

	var channels []string
	if repoNamespace != "" {
		channels = append(channels, FormatWorkspaceChannel(workspaceID, repoNamespace, pullNumber))
	}
	if repoID != "" && repoID != repoNamespace {
		channels = append(channels, FormatWorkspaceChannel(workspaceID, repoID, pullNumber))
	}

	if len(channels) == 0 {
		return func() {}
	}

	sub := rdb.Subscribe(ctx, channels...)
	ch := sub.Channel()

	var once sync.Once
	stopChan := make(chan struct{})

	go func() {
		for {
			select {
			case <-stopChan:
				return
			case <-ctx.Done():
				return
			case msg, ok := <-ch:
				if !ok {
					return
				}
				var sig CancellationSignal
				if err := json.Unmarshal([]byte(msg.Payload), &sig); err != nil {
					continue
				}

				// If superseded by a newer SHA, trigger cancellation
				if sig.SupersededBy != "" && sig.SupersededBy != currentHeadSHA {
					slog.Warn("Active PR review superseded by newer push; aborting in-flight context",
						"pr", pullNumber,
						"current_sha", currentHeadSHA,
						"superseded_by", sig.SupersededBy,
					)
					if onCancel != nil {
						onCancel(sig.SupersededBy)
					}
					return
				}
			}
		}
	}()

	return func() {
		once.Do(func() {
			close(stopChan)
			_ = sub.Close()
		})
	}
}
