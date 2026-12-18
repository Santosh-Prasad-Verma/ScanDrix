package review

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/pkg/models"
)

const (
	// MaxAutoReviewsPerWindow caps automatic PR reviews inside AutoReviewBurstWindow (Kodus pattern).
	MaxAutoReviewsPerWindow = 3
	// AutoReviewBurstWindow defines the sliding churn window for burst auto-pause.
	AutoReviewBurstWindow = 15 * time.Minute
)

// ShouldPauseReviewBurst pauses automatic review storms on active draft/churn PRs
// after 3 reviews in 15 minutes unless explicitly triggered by a manual review command.
func ShouldPauseReviewBurst(recentAutoCount int, manual bool) bool {
	if manual {
		return false
	}
	return recentAutoCount >= MaxAutoReviewsPerWindow
}

type repositorySettingsReader interface {
	GetRepositoryReviewSettings(context.Context, uuid.UUID, uuid.UUID) (models.RepositoryReviewSettings, error)
}

// IsBotPullRequestAuthor returns true for automated dependency or CI bots.
func IsBotPullRequestAuthor(author string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(author))
	if trimmed == "" {
		return false
	}
	if strings.HasSuffix(trimmed, "[bot]") || strings.HasPrefix(trimmed, "app/") {
		return true
	}
	switch trimmed {
	case "dependabot",
		"renovate",
		"renovatebot",
		"github-actions",
		"snyk-bot",
		"pre-commit-ci",
		"allcontributors",
		"imgbot",
		"greenkeeper",
		"pyup-bot",
		"mergify",
		"semantic-release-bot",
		"codecov",
		"mend-bolt-for-github",
		"white-source-bolt-for-github":
		return true
	default:
		return false
	}
}

func repositoryPolicyReason(cfg models.RepositoryReviewSettings, task ExecutionTask) (string, error) {
	if !cfg.Active {
		return "monitoring paused", nil
	}
	if !cfg.AutoReviewEnabled && !task.Manual {
		return "automatic reviews disabled", nil
	}
	author := strings.ToLower(strings.TrimSpace(task.Author))
	if !task.Manual && cfg.IgnoreBots {
		if author == "" {
			return "", errors.New("pull request author is required for repository policy")
		}
		if IsBotPullRequestAuthor(author) {
			return "bot review excluded", nil
		}
	}
	if len(cfg.BranchesMonitored) > 0 {
		if task.BaseBranch == "" {
			return "", errors.New("target branch is required for repository policy")
		}
		for _, pattern := range cfg.BranchesMonitored {
			if matched, _ := path.Match(pattern, task.BaseBranch); matched {
				return "", nil
			}
			if strings.HasSuffix(pattern, "/**") && models.MatchesRepositoryPattern(task.BaseBranch, pattern) {
				return "", nil
			}
		}
		return "target branch excluded", nil
	}
	return "", nil
}

// Preserve the original bytes for every included file so ignored paths cannot
// reach static analysis or the LLM through the unfiltered raw diff.
func filterRepositoryDiff(raw string, patterns []string) string {
	if len(patterns) == 0 {
		return raw
	}
	blocks := strings.Split(strings.TrimPrefix(raw, "diff --git "), "\ndiff --git ")
	var result strings.Builder
	for index, block := range blocks {
		if index < len(blocks)-1 {
			block += "\n"
		}
		header := strings.SplitN(block, "\n", 2)[0]
		paths := strings.SplitN(header, " b/", 2)
		if len(paths) != 2 {
			continue
		}
		oldPath, newPath := strings.TrimPrefix(paths[0], "a/"), paths[1]
		// Header delimiters are ambiguous when a filename contains " b/".
		// File metadata before the first hunk identifies the actual paths.
		for _, line := range strings.Split(block, "\n")[1:] {
			if strings.HasPrefix(line, "@@") {
				break
			}
			switch {
			case strings.HasPrefix(line, "--- a/"):
				oldPath = strings.TrimSuffix(strings.TrimPrefix(line, "--- a/"), "\t")
			case strings.HasPrefix(line, "+++ b/"):
				newPath = strings.TrimSuffix(strings.TrimPrefix(line, "+++ b/"), "\t")
			case strings.HasPrefix(line, "rename from "):
				oldPath = strings.TrimPrefix(line, "rename from ")
			case strings.HasPrefix(line, "rename to "):
				newPath = strings.TrimPrefix(line, "rename to ")
			}
		}
		excluded := false
		for _, pattern := range patterns {
			if models.MatchesRepositoryPattern(oldPath, pattern) || models.MatchesRepositoryPattern(newPath, pattern) {
				excluded = true
				break
			}
		}
		if !excluded {
			result.WriteString("diff --git ")
			result.WriteString(block)
		}
	}
	return result.String()
}
