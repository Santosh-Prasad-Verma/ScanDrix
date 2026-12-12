package ci

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/pkg/models"
)

// EvaluateLocalDiff extracts the pull request or workspace unified diff and runs
// ScanDrix's deterministic AST & security rules engine locally so headless CI
// executions always analyze real code changes instead of emitting empty results.
func EvaluateLocalDiff(cfg HeadlessReviewConfig) ([]CIFinding, []string) {
	rawDiff := resolveLocalDiffText(cfg)
	if strings.TrimSpace(rawDiff) == "" {
		return []CIFinding{}, nil
	}

	patches, err := diff.ParseUnifiedDiff(strings.NewReader(rawDiff))
	if err != nil || len(patches) == 0 {
		return []CIFinding{}, nil
	}

	reviewedFiles := make([]string, 0, len(patches))
	seenFiles := make(map[string]struct{}, len(patches))
	for _, p := range patches {
		if p == nil {
			continue
		}
		path := p.NewPath
		if path == "" {
			path = p.OldPath
		}
		if path != "" {
			if _, ok := seenFiles[path]; !ok {
				seenFiles[path] = struct{}{}
				reviewedFiles = append(reviewedFiles, path)
			}
		}
	}

	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil || evaluator == nil {
		return []CIFinding{}, reviewedFiles
	}

	modelFindings := evaluator.EvaluatePatches(uuid.New(), uuid.Nil, patches)
	out := make([]CIFinding, 0, len(modelFindings))
	for _, f := range modelFindings {
		out = append(out, CIFinding{
			ID:          f.ID.String(),
			RuleID:      f.Category,
			RuleTitle:   f.Title,
			Category:    strings.ToUpper(strings.TrimSpace(f.Category)),
			Severity:    mapModelSeverityToCI(f.Severity),
			FilePath:    f.FilePath,
			StartLine:   f.StartLine,
			EndLine:     f.EndLine,
			Message:     f.Description,
			Description: f.Description,
			Suggestion:  f.SuggestedDiff,
			Confidence:  0.90,
		})
	}
	return out, reviewedFiles
}

func mapModelSeverityToCI(sev models.FindingSeverity) SeverityThreshold {
	switch strings.ToUpper(string(sev)) {
	case "CRITICAL":
		return FailCritical
	case "HIGH":
		return FailError
	case "MEDIUM":
		return FailWarning
	default:
		return FailInfo
	}
}

func resolveLocalDiffText(cfg HeadlessReviewConfig) string {
	if strings.TrimSpace(cfg.DiffFilePath) != "" {
		if data, err := os.ReadFile(strings.TrimSpace(cfg.DiffFilePath)); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			return string(data)
		}
	}

	workDir := strings.TrimSpace(cfg.WorkspaceDir)
	if workDir == "" {
		if wd, err := os.Getwd(); err == nil {
			workDir = wd
		}
	}

	if _, err := os.Stat(filepath.Join(workDir, ".git")); err != nil {
		// Also walk up once in case invoked from a subdirectory.
		cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
		cmd.Dir = workDir
		if out, revErr := cmd.Output(); revErr != nil || !strings.Contains(string(out), "true") {
			return ""
		}
	}

	candidates := [][]string{}
	target := strings.TrimSpace(cfg.TargetBranch)
	if target != "" {
		candidates = append(candidates,
			[]string{"diff", "--no-color", "--unified=3", fmt.Sprintf("%s...HEAD", target)},
			[]string{"diff", "--no-color", "--unified=3", fmt.Sprintf("%s..HEAD", target)},
		)
		if !strings.HasPrefix(target, "origin/") {
			candidates = append(candidates,
				[]string{"diff", "--no-color", "--unified=3", fmt.Sprintf("origin/%s...HEAD", target)},
			)
		}
	}
	candidates = append(candidates,
		[]string{"diff", "--no-color", "--unified=3", "HEAD~1..HEAD"},
		[]string{"diff", "--no-color", "--unified=3", "--cached"},
		[]string{"diff", "--no-color", "--unified=3"},
	)

	for _, args := range candidates {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		out, err := cmd.Output()
		if err == nil && len(strings.TrimSpace(string(out))) > 0 {
			return string(out)
		}
	}
	return ""
}
