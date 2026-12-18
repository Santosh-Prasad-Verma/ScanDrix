package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/integrations/github"
	"github.com/scandrix/backend/internal/issues"
	"github.com/scandrix/backend/internal/planning"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/webhooks/ingestion"
	"github.com/scandrix/backend/pkg/models"
)

// handleIssueWebhookEvent processes `issues` (opened/edited/labeled) and non-PR
// `issue_comment` (`@scandrix plan`) outbox events:
//  1. Indexes the issue into `indexed_issues` partitioned by repo visibility.
//  2. Runs debounced 5-module enrichment and upserts the single living comment.
//  3. Evaluates `auto_planning_rulesets` (`!exclude > include`, bot-label guard) or explicit `@scandrix plan`
//     mentions to synthesize and persist a versioned Coding Plan.
func handleIssueWebhookEvent(
	ctx context.Context,
	repo *database.Repository,
	rotator *platformgithub.AppTokenRotator,
	payload []byte,
) error {
	if repo == nil || repo.Client() == nil {
		return nil
	}
	var evt ingestion.NormalizedWebhookEvent
	if err := json.Unmarshal(payload, &evt); err != nil {
		return fmt.Errorf("invalid issue webhook payload: %w", err)
	}

	wsID := evt.WorkspaceID
	provider := evt.Provider
	if provider == "" {
		provider = models.ProviderGitHub
	}
	if wsID == uuid.Nil && evt.InstallationID > 0 && provider == models.ProviderGitHub {
		if conn, err := repo.GetIntegrationConnectionByInstallationID(ctx, evt.InstallationID); err == nil && conn != nil {
			wsID = conn.WorkspaceID
		}
	}
	if wsID == uuid.Nil && evt.RepoNamespace != "" {
		if resolved, err := repo.GetWorkspaceIDByRepoNamespace(ctx, string(provider), evt.RepoNamespace); err == nil && resolved != uuid.Nil {
			wsID = resolved
		}
	}
	if wsID == uuid.Nil {
		slog.Warn("Skipping issue webhook event without workspace context", "repo", evt.RepoNamespace, "issue", evt.PullRequestNumber)
		return nil
	}

	var repoIDPtr *uuid.UUID
	if evt.RepoNamespace != "" {
		if tr, err := repo.GetTrackedRepositoryByWorkspaceAndNamespace(ctx, wsID, provider, evt.RepoNamespace); err == nil && tr != nil {
			repoIDPtr = &tr.ID
		}
	}

	// Extract full issue metadata from raw webhook payload when available.
	var rawIssue struct {
		Action string `json:"action"`
		Sender struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"sender"`
		Repository struct {
			Private bool `json:"private"`
		} `json:"repository"`
		Issue struct {
			ID     int64  `json:"id"`
			Number int    `json:"number"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			State  string `json:"state"`
			User   struct {
				Login string `json:"login"`
			} `json:"user"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
		} `json:"issue"`
		Comment *struct {
			Body string `json:"body"`
		} `json:"comment"`
	}
	if len(evt.RawPayload) > 0 {
		_ = json.Unmarshal(evt.RawPayload, &rawIssue)
	}

	issueNum := evt.PullRequestNumber
	if issueNum <= 0 {
		issueNum = rawIssue.Issue.Number
	}
	if issueNum <= 0 {
		return nil
	}

	title := strings.TrimSpace(evt.Title)
	if title == "" {
		title = strings.TrimSpace(rawIssue.Issue.Title)
	}
	bodyText := strings.TrimSpace(rawIssue.Issue.Body)
	if bodyText == "" && rawIssue.Comment == nil {
		bodyText = strings.TrimSpace(evt.CommentBody)
	}
	labels := make([]string, 0, len(rawIssue.Issue.Labels))
	for _, l := range rawIssue.Issue.Labels {
		if strings.TrimSpace(l.Name) != "" {
			labels = append(labels, strings.TrimSpace(l.Name))
		}
	}
	visibility := "public"
	if rawIssue.Repository.Private {
		visibility = "private"
	}
	extID := strconv.Itoa(issueNum)
	if rawIssue.Issue.ID > 0 {
		extID = strconv.FormatInt(rawIssue.Issue.ID, 10)
	}
	state := strings.TrimSpace(rawIssue.Issue.State)
	if state == "" {
		state = "open"
	}
	author := strings.TrimSpace(rawIssue.Issue.User.Login)
	if author == "" {
		author = evt.Sender
	}

	intelStore := issues.NewPostgresIntelStore(repo.Client())
	indexed, err := intelStore.UpsertIndexedIssue(ctx, issues.IndexedIssue{
		WorkspaceID:      wsID,
		RepositoryID:     repoIDPtr,
		RepoVisibility:   visibility,
		Provider:         string(provider),
		ExternalIssueKey: fmt.Sprintf("#%d", issueNum),
		ExternalIssueID:  extID,
		Title:            title,
		BodyText:         bodyText,
		State:            state,
		Labels:           labels,
		AuthorHandle:     author,
		ContentSHA256:    issues.ComputeIssueContentSHA256(title, bodyText),
	}, nil)
	if err != nil {
		return err
	}

	// Resolve GitHub App client if available so living comments & plan replies post directly.
	var ghClient *github.Client
	if provider == models.ProviderGitHub && rotator != nil && evt.InstallationID > 0 {
		if tok, tErr := rotator.GetInstallationToken(ctx, evt.InstallationID); tErr == nil && tok != "" {
			ghClient = github.NewClient(tok)
		}
	}

	// 2. Debounced 5-module issue enrichment on issue open/edit/label events
	if rawIssue.Comment == nil {
		existingEnr, _ := intelStore.GetIssueEnrichment(ctx, wsID, indexed.ID)
		if !issues.ShouldDebounceEnrichment(existingEnr, indexed.ContentSHA256, time.Now().UTC()) {
			matches, authors, sErr := intelStore.SearchHybridIssues(ctx, wsID, repoIDPtr, visibility, indexed.ID, title+" "+bodyText, nil, 10)
			if sErr == nil {
				var dups, sim []issues.HybridIssueMatch
				for _, m := range matches {
					if m.IsDuplicate {
						dups = append(dups, m)
					} else {
						sim = append(sim, m)
					}
				}
				relatedPRs, _ := intelStore.FindRelatedPRs(ctx, wsID, repoIDPtr, title+" "+bodyText, 5)
				assignees := issues.BuildNonPingingAssignees(sim, authors, relatedPRs, nil)
				debounceUntil := time.Now().UTC().Add(issues.DefaultEnrichmentDebounce)
				enr := issues.IssueEnrichment{
					WorkspaceID:        wsID,
					IndexedIssueID:     indexed.ID,
					Duplicates:         nonNilMatches(dups),
					SimilarIssues:      nonNilMatches(sim),
					RelatedPRs:         relatedPRs,
					SuggestedAssignees: assignees,
					AppliedLabels:      []string{},
					LastContentSHA256:  indexed.ContentSHA256,
					DebounceUntil:      &debounceUntil,
				}
				if existingEnr != nil {
					enr.EnrichmentCommentID = existingEnr.EnrichmentCommentID
				}
				livingMD := issues.RenderEnrichmentLivingComment(&enr)
				if ghClient != nil {
					parts := strings.SplitN(evt.RepoNamespace, "/", 2)
					if len(parts) == 2 {
						if existingID, pErr := strconv.ParseInt(enr.EnrichmentCommentID, 10, 64); pErr == nil && existingID > 0 {
							_ = ghClient.UpdateIssueComment(ctx, parts[0], parts[1], existingID, livingMD)
						} else if newID, cErr := ghClient.CreateIssueComment(ctx, parts[0], parts[1], issueNum, livingMD); cErr == nil && newID > 0 {
							enr.EnrichmentCommentID = strconv.FormatInt(newID, 10)
						}
					}
				}
				_, _ = intelStore.SaveIssueEnrichment(ctx, enr)
			}
		}
	}

	// 3. Explicit `@scandrix plan` command OR `auto_planning_rulesets` evaluation
	planStore := planning.NewPostgresStore(repo.Client())
	commentLower := strings.ToLower(evt.CommentBody)
	explicitPlan := rawIssue.Comment != nil && (strings.Contains(commentLower, "@scandrix plan") || strings.Contains(commentLower, "@drixy plan"))

	autoPlanTriggered := false
	if !explicitPlan && rawIssue.Comment == nil {
		if rulesets, rErr := planStore.ListAutoPlanningRulesets(ctx, wsID); rErr == nil {
			appliedByBot := strings.EqualFold(rawIssue.Sender.Type, "Bot")
			for _, rs := range rulesets {
				if rs.Provider != "" && rs.Provider != string(provider) {
					continue
				}
				if rs.RepositoryID != nil && (repoIDPtr == nil || *rs.RepositoryID != *repoIDPtr) {
					continue
				}
				if ok, _ := planning.EvaluateAutoPlanningRules(rs, labels, appliedByBot); ok {
					autoPlanTriggered = true
					break
				}
			}
		}
	}

	if explicitPlan || autoPlanTriggered {
		kbStore := docdiscovery.NewPostgresKnowledgeRepoStore(repo.Client())
		var kbSources []string
		if chunks, kbErr := kbStore.QueryKnowledgeChunks(ctx, wsID, docdiscovery.KnowledgeChunkQuery{
			Term:               title + " " + bodyText,
			TargetRepoIsPublic: visibility == "public",
			Limit:              4,
		}); kbErr == nil {
			for _, ch := range chunks {
				kbSources = append(kbSources, fmt.Sprintf("%s: %s", ch.FilePath, ch.Content))
			}
		}
		planPrompt := strings.TrimSpace(title + "\n\n" + bodyText)
		if explicitPlan && strings.TrimSpace(evt.CommentBody) != "" {
			planPrompt += "\n\nTrigger instruction:\n" + strings.TrimSpace(evt.CommentBody)
		}
		planID := uuid.New()
		ver := planning.SynthesizeCodingPlanVersion(planning.SynthesisInput{
			WorkspaceID:   wsID,
			PlanID:        planID,
			VersionNum:    1,
			Title:         fmt.Sprintf("%s (#%d)", title, issueNum),
			Prompt:        planPrompt,
			RepoNamespace: evt.RepoNamespace,
			KBSources:     kbSources,
			RelatedIssues: []string{fmt.Sprintf("#%d — %s", issueNum, title)},
			TriggerReason: "initial",
		})
		planStatus := planning.StatusNeedsReview
		res := planning.RepoResolutionResult{
			Resolved:      repoIDPtr != nil,
			Tier:          "webhook_issue",
			RepositoryID:  repoIDPtr,
			NamespacePath: evt.RepoNamespace,
			Confidence:    1.0,
		}
		if repoIDPtr == nil {
			planStatus = planning.StatusResolvingRepo
		}
		savedPlan, savedVer, pErr := planStore.CreatePlanWithVersion(ctx, &planning.CodingPlan{
			ID:               planID,
			WorkspaceID:      wsID,
			RepositoryID:     repoIDPtr,
			SourceKind:       "github_issue",
			IndexedIssueID:   &indexed.ID,
			SourcePullNumber: issueNum,
			Title:            fmt.Sprintf("%s (#%d)", title, issueNum),
			InputPrompt:      planPrompt,
			RepoResolution:   res,
			Status:           planStatus,
		}, ver)
		if pErr != nil {
			return pErr
		}
		if ghClient != nil {
			parts := strings.SplitN(evt.RepoNamespace, "/", 2)
			if len(parts) == 2 {
				reply := fmt.Sprintf("## ScanDrix Coding Plan Generated (v%d)\n\n%s\n\n- **Plan ID:** `%s`\n- **Phases:** %d (%d task(s))\n- Open in ScanDrix Dashboard: `/plan/%s`",
					savedVer.VersionNum, savedVer.SummaryMD, savedPlan.ID, len(savedVer.Phases), len(savedVer.Tasks), savedPlan.ID)
				_, _ = ghClient.CreateIssueComment(ctx, parts[0], parts[1], issueNum, reply)
			}
		}
	}

	return nil
}

func nonNilMatches(in []issues.HybridIssueMatch) []issues.HybridIssueMatch {
	if in == nil {
		return []issues.HybridIssueMatch{}
	}
	return in
}
