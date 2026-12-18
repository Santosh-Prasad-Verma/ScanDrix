package ingestion

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/pkg/models"
)

// WebhookParser transforms heterogeneous VCS webhook payloads into normalized events.
type WebhookParser struct{}

// NewWebhookParser initializes the parser.
func NewWebhookParser() *WebhookParser {
	return &WebhookParser{}
}

// Parse converts a payload from any supported provider into a NormalizedWebhookEvent.
func (p *WebhookParser) Parse(provider models.SCMProvider, eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	switch provider {
	case models.ProviderGitHub:
		return p.parseGitHub(eventType, body)
	case models.ProviderGitLab:
		return p.parseGitLab(eventType, body)
	case models.ProviderBitbucket:
		return p.parseBitbucket(eventType, body)
	case models.ProviderAzure:
		return p.parseAzureDevOps(eventType, body)
	case models.ProviderForgejo:
		return p.parseForgejo(eventType, body)
	default:
		return nil, fmt.Errorf("unsupported webhook provider: %s", provider)
	}
}

func (p *WebhookParser) parseGitHub(eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	if eventType == "pull_request_review_comment" || eventType == "issue_comment" {
		var commentData struct {
			Action string `json:"action"`
			Issue  *struct {
				Number      int    `json:"number"`
				Title       string `json:"title"`
				PullRequest *struct {
					URL string `json:"url"`
				} `json:"pull_request"`
			} `json:"issue"`
			PullRequest *struct {
				Number int    `json:"number"`
				Title  string `json:"title"`
			} `json:"pull_request"`
			Installation *struct {
				ID int64 `json:"id"`
			} `json:"installation"`
			Comment struct {
				ID       int64  `json:"id"`
				Body     string `json:"body"`
				Path     string `json:"path"`
				DiffHunk string `json:"diff_hunk"`
				User     struct {
					Login string `json:"login"`
					Type  string `json:"type"`
				} `json:"user"`
			} `json:"comment"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		}

		if err := json.Unmarshal(body, &commentData); err != nil {
			return nil, err
		}

		prNum := 0
		prTitle := ""
		if commentData.PullRequest != nil {
			prNum = commentData.PullRequest.Number
			prTitle = commentData.PullRequest.Title
		} else if commentData.Issue != nil {
			prNum = commentData.Issue.Number
			prTitle = commentData.Issue.Title
		}

		var instID int64
		if commentData.Installation != nil {
			instID = commentData.Installation.ID
		}

		lowerBody := strings.ToLower(commentData.Comment.Body)
		if strings.Contains(lowerBody, "@scandrix dismiss") || strings.Contains(lowerBody, "@scandrix false-positive") || strings.Contains(lowerBody, "@scandrix ignore") {
			dismissReason := "FALSE_POSITIVE"
			if strings.Contains(lowerBody, "wont-fix") || strings.Contains(lowerBody, "won't fix") {
				dismissReason = "WONT_FIX"
			}
			commands.RecordShadowComparison("dismiss_parser", commentData.Comment.Body, commentData.Comment.User.Login, commands.CommentContext{Scope: commands.ScopeBoth}, true, dismissReason)
			return &NormalizedWebhookEvent{
				ID:                uuid.New(),
				Provider:          models.ProviderGitHub,
				Action:            ActionFeedbackDismissed,
				DismissalReason:   dismissReason,
				RepoNamespace:     commentData.Repository.FullName,
				PullRequestNumber: prNum,
				Title:             prTitle,
				InstallationID:    instID,
				CommentID:         commentData.Comment.ID,
				CommentBody:       commentData.Comment.Body,
				CommentFilePath:   commentData.Comment.Path,
				DiffHunk:          commentData.Comment.DiffHunk,
				Sender:            commentData.Comment.User.Login,
				RawPayload:        body,
				ReceivedAt:        time.Now().UTC(),
			}, nil
		}

		if commentData.Action != "" && commentData.Action != "created" {
			return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
		}
		if eventType == "issue_comment" && (commentData.Issue == nil || commentData.Issue.PullRequest == nil) {
			// Support `@scandrix plan` / Create Plan triggers on non-PR tracker issues.
			if commentData.Issue != nil && commentData.Issue.Number > 0 && !strings.EqualFold(commentData.Comment.User.Type, "Bot") &&
				(strings.Contains(lowerBody, "@scandrix plan") || strings.Contains(lowerBody, "@drixy plan")) {
				return &NormalizedWebhookEvent{
					ID:                uuid.New(),
					Provider:          models.ProviderGitHub,
					Action:            ActionIssueEvent,
					RepoNamespace:     commentData.Repository.FullName,
					PullRequestNumber: commentData.Issue.Number,
					Title:             commentData.Issue.Title,
					InstallationID:    instID,
					CommentID:         commentData.Comment.ID,
					CommentBody:       commentData.Comment.Body,
					Sender:            commentData.Comment.User.Login,
					Manual:            true,
					RawPayload:        body,
					ReceivedAt:        time.Now().UTC(),
				}, nil
			}
			return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
		}
		if strings.EqualFold(commentData.Comment.User.Type, "Bot") || !IsReviewTriggerComment(commentData.Comment.Body, commentData.Comment.User.Login) {
			return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
		}

		return &NormalizedWebhookEvent{
			ID:                uuid.New(),
			Provider:          models.ProviderGitHub,
			Action:            ActionCommentCreated,
			RepoNamespace:     commentData.Repository.FullName,
			PullRequestNumber: prNum,
			Title:             prTitle,
			InstallationID:    instID,
			CommentID:         commentData.Comment.ID,
			CommentBody:       commentData.Comment.Body,
			CommentFilePath:   commentData.Comment.Path,
			DiffHunk:          commentData.Comment.DiffHunk,
			Sender:            commentData.Comment.User.Login,
			Manual:            true,
			RawPayload:        body,
			ReceivedAt:        time.Now().UTC(),
		}, nil
	}

	if eventType == "installation" {
		var installData struct {
			Action       string `json:"action"`
			Installation struct {
				ID      int64 `json:"id"`
				Account struct {
					Login string `json:"login"`
				} `json:"account"`
			} `json:"installation"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
			Sender struct {
				Login string `json:"login"`
			} `json:"sender"`
		}
		if err := json.Unmarshal(body, &installData); err != nil {
			return nil, err
		}

		action := ActionIgnored
		switch installData.Action {
		case "created", "unsuspend":
			action = ActionInstallationCreated
		case "deleted", "suspend":
			action = ActionInstallationDeleted
		}

		repos := make([]string, len(installData.Repositories))
		for i, r := range installData.Repositories {
			repos[i] = r.FullName
		}

		return &NormalizedWebhookEvent{
			ID:             uuid.New(),
			Provider:       models.ProviderGitHub,
			Action:         action,
			RepoNamespace:  installData.Installation.Account.Login,
			InstallationID: installData.Installation.ID,
			Repositories:   repos,
			Sender:         installData.Sender.Login,
			RawPayload:     body,
			ReceivedAt:     time.Now().UTC(),
		}, nil
	}

	if eventType == "installation_repositories" {
		var repoData struct {
			Action       string `json:"action"`
			Installation struct {
				ID      int64 `json:"id"`
				Account struct {
					Login string `json:"login"`
				} `json:"account"`
			} `json:"installation"`
			RepositoriesAdded []struct {
				FullName string `json:"full_name"`
			} `json:"repositories_added"`
			RepositoriesRemoved []struct {
				FullName string `json:"full_name"`
			} `json:"repositories_removed"`
			Sender struct {
				Login string `json:"login"`
			} `json:"sender"`
		}
		if err := json.Unmarshal(body, &repoData); err != nil {
			return nil, err
		}

		action := ActionIgnored
		var repos []string
		if repoData.Action == "added" {
			action = ActionReposAdded
			for _, r := range repoData.RepositoriesAdded {
				repos = append(repos, r.FullName)
			}
		} else if repoData.Action == "removed" {
			action = ActionReposRemoved
			for _, r := range repoData.RepositoriesRemoved {
				repos = append(repos, r.FullName)
			}
		}

		return &NormalizedWebhookEvent{
			ID:             uuid.New(),
			Provider:       models.ProviderGitHub,
			Action:         action,
			RepoNamespace:  repoData.Installation.Account.Login,
			InstallationID: repoData.Installation.ID,
			Repositories:   repos,
			Sender:         repoData.Sender.Login,
			RawPayload:     body,
			ReceivedAt:     time.Now().UTC(),
		}, nil
	}

	if eventType == "push" {
		var pushData struct {
			Ref          string `json:"ref"`
			After        string `json:"after"`
			Before       string `json:"before"`
			Installation struct {
				ID int64 `json:"id"`
			} `json:"installation"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Sender struct {
				Login string `json:"login"`
			} `json:"sender"`
			Commits []struct {
				Added    []string `json:"added"`
				Modified []string `json:"modified"`
				Removed  []string `json:"removed"`
			} `json:"commits"`
		}
		if err := json.Unmarshal(body, &pushData); err != nil {
			return nil, err
		}
		seenPath := make(map[string]bool)
		var pushed []string
		for _, c := range pushData.Commits {
			for _, group := range [][]string{c.Added, c.Modified, c.Removed} {
				for _, p := range group {
					if p != "" && !seenPath[p] {
						seenPath[p] = true
						pushed = append(pushed, p)
					}
				}
			}
		}
		return &NormalizedWebhookEvent{
			ID:             uuid.New(),
			Provider:       models.ProviderGitHub,
			Action:         ActionPush,
			RepoNamespace:  pushData.Repository.FullName,
			InstallationID: pushData.Installation.ID,
			HeadSHA:        pushData.After,
			BaseSHA:        pushData.Before,
			HeadBranch:     strings.TrimPrefix(pushData.Ref, "refs/heads/"),
			Sender:         pushData.Sender.Login,
			PushedFiles:    pushed,
			RawPayload:     body,
			ReceivedAt:     time.Now().UTC(),
		}, nil
	}

	if eventType == "issues" {
		var issueData struct {
			Action string `json:"action"`
			Issue  struct {
				ID      int64  `json:"id"`
				Number  int    `json:"number"`
				Title   string `json:"title"`
				Body    string `json:"body"`
				HTMLURL string `json:"html_url"`
				User    struct {
					Login string `json:"login"`
				} `json:"user"`
			} `json:"issue"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Installation *struct {
				ID int64 `json:"id"`
			} `json:"installation"`
		}
		if err := json.Unmarshal(body, &issueData); err != nil {
			return nil, err
		}
		switch issueData.Action {
		case "opened", "edited", "labeled":
			var instID int64
			if issueData.Installation != nil {
				instID = issueData.Installation.ID
			}
			return &NormalizedWebhookEvent{
				ID:                uuid.New(),
				Provider:          models.ProviderGitHub,
				Action:            ActionIssueEvent,
				RepoNamespace:     issueData.Repository.FullName,
				PullRequestNumber: issueData.Issue.Number,
				Title:             issueData.Issue.Title,
				PRURL:             issueData.Issue.HTMLURL,
				CommentBody:       issueData.Issue.Body,
				Sender:            issueData.Issue.User.Login,
				InstallationID:    instID,
				RawPayload:        body,
				ReceivedAt:        time.Now().UTC(),
			}, nil
		default:
			return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
		}
	}

	if eventType != "pull_request" {
		return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
	}

	var data struct {
		Action      string `json:"action"`
		Number      int    `json:"number"`
		PullRequest struct {
			Number       int        `json:"number"`
			Title        string     `json:"title"`
			HTMLURL      string     `json:"html_url"`
			Draft        bool       `json:"draft"`
			Merged       bool       `json:"merged"`
			Additions    int        `json:"additions"`
			Deletions    int        `json:"deletions"`
			ChangedFiles int        `json:"changed_files"`
			CreatedAt    *time.Time `json:"created_at"`
			ClosedAt     *time.Time `json:"closed_at"`
			MergedAt     *time.Time `json:"merged_at"`
			Head         struct {
				SHA  string `json:"sha"`
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
					Fork     bool   `json:"fork"`
				} `json:"repo"`
			} `json:"head"`
			Base struct {
				SHA  string `json:"sha"`
				Ref  string `json:"ref"`
				Repo *struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"base"`
			User struct {
				Login string `json:"login"`
			} `json:"user"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation *struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}

	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	prNum := data.Number
	if prNum == 0 {
		prNum = data.PullRequest.Number
	}

	var instID int64
	if data.Installation != nil {
		instID = data.Installation.ID
	}

	action := mapGitHubAction(data.Action)
	isFork := false
	if data.PullRequest.Head.Repo != nil {
		if data.PullRequest.Head.Repo.Fork {
			isFork = true
		} else if data.PullRequest.Base.Repo != nil &&
			data.PullRequest.Head.Repo.FullName != "" &&
			data.PullRequest.Base.Repo.FullName != "" &&
			!strings.EqualFold(data.PullRequest.Head.Repo.FullName, data.PullRequest.Base.Repo.FullName) {
			isFork = true
		}
	}
	return &NormalizedWebhookEvent{
		ID:                uuid.New(),
		Provider:          models.ProviderGitHub,
		Action:            action,
		RepoNamespace:     data.Repository.FullName,
		PullRequestNumber: prNum,
		InstallationID:    instID,
		Title:             data.PullRequest.Title,
		HeadSHA:           data.PullRequest.Head.SHA,
		BaseSHA:           data.PullRequest.Base.SHA,
		HeadBranch:        data.PullRequest.Head.Ref,
		BaseBranch:        data.PullRequest.Base.Ref,
		IsFork:            isFork,
		PRURL:             data.PullRequest.HTMLURL,
		Merged:            data.PullRequest.Merged,
		IsDraft:           data.PullRequest.Draft,
		Additions:         data.PullRequest.Additions,
		Deletions:         data.PullRequest.Deletions,
		ChangedFiles:      data.PullRequest.ChangedFiles,
		OpenedAt:          data.PullRequest.CreatedAt,
		ClosedAt:          data.PullRequest.ClosedAt,
		MergedAt:          data.PullRequest.MergedAt,
		Sender:            data.PullRequest.User.Login,
		RawPayload:        body,
		ReceivedAt:        time.Now().UTC(),
	}, nil
}

func (p *WebhookParser) parseGitLab(eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	var data struct {
		ObjectKind string `json:"object_kind"`
		EventType  string `json:"event_type"`
		Ref        string `json:"ref"`
		Before     string `json:"before"`
		After      string `json:"after"`
		UserName   string `json:"user_username"`
		Project    struct {
			PathWithNamespace string `json:"path_with_namespace"`
		} `json:"project"`
		User struct {
			Username string `json:"username"`
		} `json:"user"`
		ObjectAttributes struct {
			ID           int64  `json:"id"`
			IID          int    `json:"iid"`
			Title        string `json:"title"`
			Action       string `json:"action"`
			Note         string `json:"note"`
			NoteableType string `json:"noteable_type"`
			LastCommit   struct {
				ID string `json:"id"`
			} `json:"last_commit"`
			SourceBranch    string `json:"source_branch"`
			TargetBranch    string `json:"target_branch"`
			SourceProjectID int64  `json:"source_project_id"`
			TargetProjectID int64  `json:"target_project_id"`
		} `json:"object_attributes"`
		MergeRequest *struct {
			IID        int    `json:"iid"`
			Title      string `json:"title"`
			LastCommit struct {
				ID string `json:"id"`
			} `json:"last_commit"`
		} `json:"merge_request"`
		Commits []struct {
			Added    []string `json:"added"`
			Modified []string `json:"modified"`
			Removed  []string `json:"removed"`
		} `json:"commits"`
	}

	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	switch eventType {
	case "", "Merge Request Hook", "Note Hook", "Push Hook":
	default:
		return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
	}

	kind := data.ObjectKind
	if kind == "" {
		kind = data.EventType
	}
	if kind == "" {
		switch eventType {
		case "Merge Request Hook":
			kind = "merge_request"
		case "Note Hook":
			kind = "note"
		case "Push Hook":
			kind = "push"
		}
	}

	switch kind {
	case "merge_request":
		action := ActionIgnored
		switch data.ObjectAttributes.Action {
		case "open":
			action = ActionOpened
		case "update":
			action = ActionSynchronize
		case "reopen":
			action = ActionReopened
		case "close", "merge":
			action = ActionClosed
		case "":
			if data.EventType == "merge_request" {
				action = ActionOpened
			}
		}
		return &NormalizedWebhookEvent{
			ID:                uuid.New(),
			Provider:          models.ProviderGitLab,
			Action:            action,
			Merged:            data.ObjectAttributes.Action == "merge",
			RepoNamespace:     data.Project.PathWithNamespace,
			PullRequestNumber: data.ObjectAttributes.IID,
			Title:             data.ObjectAttributes.Title,
			HeadSHA:           data.ObjectAttributes.LastCommit.ID,
			HeadBranch:        data.ObjectAttributes.SourceBranch,
			BaseBranch:        data.ObjectAttributes.TargetBranch,
			IsFork:            data.ObjectAttributes.SourceProjectID > 0 && data.ObjectAttributes.TargetProjectID > 0 && data.ObjectAttributes.SourceProjectID != data.ObjectAttributes.TargetProjectID,
			Sender:            data.User.Username,
			RawPayload:        body,
			ReceivedAt:        time.Now().UTC(),
		}, nil
	case "note":
		if data.ObjectAttributes.NoteableType != "MergeRequest" || data.MergeRequest == nil ||
			!IsReviewTriggerComment(data.ObjectAttributes.Note, data.User.Username) {
			return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
		}
		return &NormalizedWebhookEvent{
			ID:                uuid.New(),
			Provider:          models.ProviderGitLab,
			Action:            ActionCommentCreated,
			RepoNamespace:     data.Project.PathWithNamespace,
			PullRequestNumber: data.MergeRequest.IID,
			Title:             data.MergeRequest.Title,
			HeadSHA:           data.MergeRequest.LastCommit.ID,
			CommentID:         data.ObjectAttributes.ID,
			CommentBody:       data.ObjectAttributes.Note,
			Sender:            data.User.Username,
			RawPayload:        body,
			ReceivedAt:        time.Now().UTC(),
		}, nil
	case "push":
		seenPath := make(map[string]bool)
		var pushed []string
		for _, c := range data.Commits {
			for _, group := range [][]string{c.Added, c.Modified, c.Removed} {
				for _, pth := range group {
					if pth != "" && !seenPath[pth] {
						seenPath[pth] = true
						pushed = append(pushed, pth)
					}
				}
			}
		}
		sender := data.UserName
		if sender == "" {
			sender = data.User.Username
		}
		return &NormalizedWebhookEvent{
			ID:            uuid.New(),
			Provider:      models.ProviderGitLab,
			Action:        ActionPush,
			RepoNamespace: data.Project.PathWithNamespace,
			HeadSHA:       data.After,
			BaseSHA:       data.Before,
			HeadBranch:    strings.TrimPrefix(data.Ref, "refs/heads/"),
			Sender:        sender,
			PushedFiles:   pushed,
			RawPayload:    body,
			ReceivedAt:    time.Now().UTC(),
		}, nil
	default:
		return &NormalizedWebhookEvent{Action: ActionIgnored}, nil
	}
}

type bitbucketPullRequestPayload struct {
	ID     int    `json:"id"`
	Title  string `json:"title"`
	Source struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
		Commit struct {
			Hash string `json:"hash"`
		} `json:"commit"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		LatestCommit string `json:"latestCommit"`
	} `json:"source"`
	Destination struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
		Commit struct {
			Hash string `json:"hash"`
		} `json:"commit"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		LatestCommit string `json:"latestCommit"`
	} `json:"destination"`
	FromRef *struct {
		DisplayID    string `json:"displayId"`
		LatestCommit string `json:"latestCommit"`
	} `json:"fromRef"`
	ToRef *struct {
		DisplayID    string `json:"displayId"`
		LatestCommit string `json:"latestCommit"`
	} `json:"toRef"`
}

func (p *WebhookParser) parseBitbucket(eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	var data struct {
		Repository struct {
			FullName string `json:"full_name"`
			Slug     string `json:"slug"`
			Project  struct {
				Key string `json:"key"`
			} `json:"project"`
		} `json:"repository"`
		Actor struct {
			Username    string `json:"username"`
			Slug        string `json:"slug"`
			DisplayName string `json:"displayName"`
		} `json:"actor"`
		Comment *struct {
			ID      int64 `json:"id"`
			Content struct {
				Raw string `json:"raw"`
			} `json:"content"`
			Text string `json:"text"`
		} `json:"comment"`
		PullRequest   bitbucketPullRequestPayload `json:"pullrequest"`
		PullRequestDC bitbucketPullRequestPayload `json:"pullRequest"`
	}

	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	pr := data.PullRequest
	if pr.ID == 0 && data.PullRequestDC.ID > 0 {
		pr = data.PullRequestDC
	}

	repoNS := data.Repository.FullName
	if repoNS == "" && data.Repository.Project.Key != "" && data.Repository.Slug != "" {
		repoNS = data.Repository.Project.Key + "/" + data.Repository.Slug
	}
	sender := data.Actor.Username
	if sender == "" {
		sender = data.Actor.Slug
	}
	if sender == "" {
		sender = data.Actor.DisplayName
	}

	headSHA := pr.Source.Commit.Hash
	if headSHA == "" {
		headSHA = pr.Source.LatestCommit
	}
	headBranch := pr.Source.Branch.Name
	if headSHA == "" && pr.FromRef != nil {
		headSHA = pr.FromRef.LatestCommit
		if headBranch == "" {
			headBranch = pr.FromRef.DisplayID
		}
	}
	baseSHA := pr.Destination.Commit.Hash
	if baseSHA == "" {
		baseSHA = pr.Destination.LatestCommit
	}
	baseBranch := pr.Destination.Branch.Name
	if baseSHA == "" && pr.ToRef != nil {
		baseSHA = pr.ToRef.LatestCommit
		if baseBranch == "" {
			baseBranch = pr.ToRef.DisplayID
		}
	}

	action := ActionIgnored
	merged := false
	var commentID int64
	var commentBody string
	switch eventType {
	case "pullrequest:created", "pr:opened":
		action = ActionOpened
	case "pullrequest:updated", "pr:modified", "pr:from_ref_updated":
		action = ActionSynchronize
	case "pullrequest:fulfilled", "pr:merged":
		action = ActionClosed
		merged = true
	case "pullrequest:rejected", "pr:declined", "pr:deleted":
		action = ActionClosed
	case "pullrequest:comment_created", "pr:comment:added":
		if data.Comment != nil {
			commentID = data.Comment.ID
			commentBody = data.Comment.Content.Raw
			if commentBody == "" {
				commentBody = data.Comment.Text
			}
			if IsReviewTriggerComment(commentBody, sender) {
				action = ActionCommentCreated
			}
		}
	}

	isBBFork := pr.Source.Repository.FullName != "" &&
		pr.Destination.Repository.FullName != "" &&
		!strings.EqualFold(strings.TrimSpace(pr.Source.Repository.FullName), strings.TrimSpace(pr.Destination.Repository.FullName))

	return &NormalizedWebhookEvent{
		ID:                uuid.New(),
		Provider:          models.ProviderBitbucket,
		Action:            action,
		Merged:            merged,
		RepoNamespace:     repoNS,
		PullRequestNumber: pr.ID,
		Title:             pr.Title,
		HeadSHA:           headSHA,
		BaseSHA:           baseSHA,
		HeadBranch:        headBranch,
		BaseBranch:        baseBranch,
		IsFork:            isBBFork,
		Sender:            sender,
		CommentID:         commentID,
		CommentBody:       commentBody,
		RawPayload:        body,
		ReceivedAt:        time.Now().UTC(),
	}, nil
}

func (p *WebhookParser) parseAzureDevOps(eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	var data struct {
		EventType string `json:"eventType"`
		Resource  struct {
			PullRequestID int    `json:"pullRequestId"`
			Title         string `json:"title"`
			Repository    struct {
				Name    string `json:"name"`
				Project struct {
					Name string `json:"name"`
				} `json:"project"`
			} `json:"repository"`
			CreatedBy struct {
				DisplayName string `json:"displayName"`
			} `json:"createdBy"`
			LastMergeSourceCommit struct {
				CommitID string `json:"commitId"`
			} `json:"lastMergeSourceCommit"`
			Comment *struct {
				ID      int64  `json:"id"`
				Content string `json:"content"`
				Author  struct {
					DisplayName string `json:"displayName"`
				} `json:"author"`
			} `json:"comment"`
			PullRequest *struct {
				PullRequestID int    `json:"pullRequestId"`
				Title         string `json:"title"`
			} `json:"pullRequest"`
		} `json:"resource"`
	}

	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	resolvedType := data.EventType
	if resolvedType == "" {
		resolvedType = eventType
	}

	prNum := data.Resource.PullRequestID
	title := data.Resource.Title
	if prNum == 0 && data.Resource.PullRequest != nil {
		prNum = data.Resource.PullRequest.PullRequestID
		if title == "" {
			title = data.Resource.PullRequest.Title
		}
	}
	sender := data.Resource.CreatedBy.DisplayName

	action := ActionIgnored
	merged := false
	var commentID int64
	var commentBody string
	switch resolvedType {
	case "git.pullrequest.created":
		action = ActionOpened
	case "git.pullrequest.updated", "git.pullrequest.merge.attempted":
		action = ActionSynchronize
	case "git.pullrequest.merged":
		action = ActionClosed
		merged = true
	case "ms.vss-code.git-pullrequest-comment-event":
		if data.Resource.Comment != nil {
			commentID = data.Resource.Comment.ID
			commentBody = data.Resource.Comment.Content
			if sender == "" {
				sender = data.Resource.Comment.Author.DisplayName
			}
			if IsReviewTriggerComment(commentBody, sender) {
				action = ActionCommentCreated
			}
		}
	}

	repo := ""
	if data.Resource.Repository.Project.Name != "" || data.Resource.Repository.Name != "" {
		repo = fmt.Sprintf("%s/%s", data.Resource.Repository.Project.Name, data.Resource.Repository.Name)
	}

	return &NormalizedWebhookEvent{
		ID:                uuid.New(),
		Provider:          models.ProviderAzure,
		Action:            action,
		Merged:            merged,
		RepoNamespace:     repo,
		PullRequestNumber: prNum,
		Title:             title,
		HeadSHA:           data.Resource.LastMergeSourceCommit.CommitID,
		Sender:            sender,
		CommentID:         commentID,
		CommentBody:       commentBody,
		RawPayload:        body,
		ReceivedAt:        time.Now().UTC(),
	}, nil
}

func (p *WebhookParser) parseForgejo(eventType string, body []byte) (*NormalizedWebhookEvent, error) {
	evt, err := p.parseGitHub(eventType, body)
	if err != nil {
		return nil, err
	}
	if evt != nil && evt.Action != ActionIgnored {
		evt.Provider = models.ProviderForgejo
	}
	return evt, nil
}

func mapGitHubAction(action string) WebhookAction {
	switch action {
	case "opened":
		return ActionOpened
	case "synchronize", "synchronized", "ready_for_review":
		return ActionSynchronize
	case "reopened":
		return ActionReopened
	case "closed":
		return ActionClosed
	default:
		return ActionIgnored
	}
}

// ExtractRepoNamespace scans body for common repo name or installation account keys before full parsing.
func ExtractRepoNamespace(body []byte) (string, error) {
	var quickCheck struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Project struct {
			PathWithNamespace string `json:"path_with_namespace"`
		} `json:"project"`
		Installation struct {
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		} `json:"installation"`
	}

	if err := json.Unmarshal(body, &quickCheck); err != nil {
		return "", err
	}

	if quickCheck.Repository.FullName != "" {
		return quickCheck.Repository.FullName, nil
	}
	if quickCheck.Project.PathWithNamespace != "" {
		return quickCheck.Project.PathWithNamespace, nil
	}
	if quickCheck.Installation.Account.Login != "" {
		return quickCheck.Installation.Account.Login, nil
	}

	return "", errors.New("could not identify repository or installation namespace")
}
