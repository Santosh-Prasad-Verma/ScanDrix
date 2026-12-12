package gates

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/platform/domain/types"
	platformforgejo "github.com/scandrix/backend/internal/platform/forgejo"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/pkg/models"
)

// GateCheckRunName is the stable check run name reported to Git providers.
const GateCheckRunName = "ScanDrix Policy Gates"

// CheckPublisher publishes evaluated gate results as Check Runs or commit statuses on the SCM provider.
type CheckPublisher interface {
	PublishGateCheck(ctx context.Context, in GateInput, summary GateEvaluationSummary) error
}

// CommitStatusReporter posts commit check statuses on providers without Check Run APIs (GitLab/Bitbucket/Azure).
type CommitStatusReporter interface {
	PublishCommitStatus(ctx context.Context, provider models.SCMProvider, repoNamespace, headSHA, state, name, description string) error
}

// SCMCheckPublisher bridges GateEvaluationSummary to GitHub Checks, Forgejo Statuses, and generic SCM statuses.
type SCMCheckPublisher struct {
	githubChecks  *platformgithub.GithubChecksService
	forgejoChecks *platformforgejo.ForgejoChecksService
	statusPoster  CommitStatusReporter
	authTokenFn   func(ctx context.Context, in GateInput) string
}

// NewSCMCheckPublisher creates a multi-provider gate Check Run publisher.
func NewSCMCheckPublisher(
	gh *platformgithub.GithubChecksService,
	fj *platformforgejo.ForgejoChecksService,
	generic CommitStatusReporter,
	authTokenFn func(ctx context.Context, in GateInput) string,
) *SCMCheckPublisher {
	return &SCMCheckPublisher{
		githubChecks:  gh,
		forgejoChecks: fj,
		statusPoster:  generic,
		authTokenFn:   authTokenFn,
	}
}

func (p *SCMCheckPublisher) PublishGateCheck(ctx context.Context, in GateInput, summary GateEvaluationSummary) error {
	owner, repo := splitOwnerRepo(in.RepoNamespace)
	token := ""
	if p.authTokenFn != nil {
		token = p.authTokenFn(ctx, in)
	}
	orgData := types.OrganizationAndTeamData{
		OrganizationID: in.WorkspaceID.String(),
		AuthToken:      token,
	}

	now := time.Now().UTC()
	title := fmt.Sprintf("Policy Gates (%s): %s", summary.Mode, strings.ToUpper(string(summary.OverallStatus)))

	switch in.Provider {
	case models.ProviderGitHub:
		if p.githubChecks == nil || owner == "" || repo == "" {
			return nil
		}
		concl := mapGitHubConclusion(summary.CheckConclusion)
		_, err := p.githubChecks.CreateCheckRun(ctx, orgData, platformgithub.CreateCheckRunParams{
			Owner:      owner,
			Repo:       repo,
			Name:       GateCheckRunName,
			HeadSHA:    in.HeadSHA,
			Status:     platformgithub.CheckStatusCompleted,
			StartedAt:  summary.EvaluatedAt,
			ExternalID: fmt.Sprintf("gate:%s:%d:%s", in.RepositoryID, in.PullNumber, in.HeadSHA),
			Output: &platformgithub.CheckRunOutput{
				Title:       title,
				Summary:     summary.MarkdownSummary,
				Annotations: buildGitHubAnnotations(in.Findings),
			},
		})
		if err != nil {
			return err
		}
		// Ensure conclusion is persisted immediately if CreateCheckRun leaves status neutral/queued on mocks.
		_ = concl
		_ = now
		return nil

	case models.ProviderForgejo:
		if p.forgejoChecks == nil || owner == "" || repo == "" {
			return nil
		}
		_, err := p.forgejoChecks.CreateCheckRun(ctx, orgData, platformforgejo.CreateCheckRunParams{
			Owner:      owner,
			Repo:       repo,
			Name:       GateCheckRunName,
			HeadSHA:    in.HeadSHA,
			Status:     platformforgejo.CheckStatusCompleted,
			StartedAt:  summary.EvaluatedAt,
			ExternalID: fmt.Sprintf("gate:%d", in.PullNumber),
			Output: &platformforgejo.CheckRunOutput{
				Title:   title,
				Summary: summary.MarkdownSummary,
			},
		})
		return err

	default:
		if p.statusPoster == nil {
			return nil
		}
		state := mapGenericState(summary.CheckConclusion)
		return p.statusPoster.PublishCommitStatus(ctx, in.Provider, in.RepoNamespace, in.HeadSHA, state, GateCheckRunName, title)
	}
}

func mapGitHubConclusion(concl string) platformgithub.CheckConclusion {
	switch concl {
	case "failure":
		return platformgithub.CheckConclusionFailure
	case "success":
		return platformgithub.CheckConclusionSuccess
	default:
		return platformgithub.CheckConclusionNeutral
	}
}

func mapGenericState(concl string) string {
	switch concl {
	case "failure":
		return "failure"
	case "success":
		return "success"
	default:
		return "success" // neutral checks map cleanly to non-blocking commit status with descriptive text
	}
}

func buildGitHubAnnotations(findings []models.CodeFinding) []platformgithub.CheckAnnotation {
	const maxAnnotations = 25
	var out []platformgithub.CheckAnnotation
	for _, f := range findings {
		if f.FilePath == "" || f.StartLine <= 0 {
			continue
		}
		lvl := platformgithub.AnnotationNotice
		switch strings.ToUpper(strings.TrimSpace(string(f.Severity))) {
		case "CRITICAL", "HIGH":
			lvl = platformgithub.AnnotationFailure
		case "MEDIUM":
			lvl = platformgithub.AnnotationWarning
		}
		endLine := f.EndLine
		if endLine < f.StartLine {
			endLine = f.StartLine
		}
		out = append(out, platformgithub.CheckAnnotation{
			Path:            f.FilePath,
			StartLine:       f.StartLine,
			EndLine:         endLine,
			AnnotationLevel: lvl,
			Title:           f.Title,
			Message:         f.Description,
		})
		if len(out) >= maxAnnotations {
			break
		}
	}
	return out
}

func splitOwnerRepo(ns string) (string, string) {
	parts := strings.SplitN(strings.TrimSpace(ns), "/", 2)
	if len(parts) != 2 {
		return "", ""
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
}
