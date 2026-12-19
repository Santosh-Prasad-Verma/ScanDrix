package azuredevops

import (
	"context"
	"github.com/scandrix/backend/internal/platform/domain/types"
	"strconv"
	"strings"
	"time"
)

func (s *AzureDevOpsService) GetPullRequests(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, state, author, branch string) ([]*types.PullRequest, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	azureStatus := "active"
	if strings.EqualFold(state, "closed") {
		azureStatus = "completed"
	} else if strings.EqualFold(state, "all") {
		azureStatus = "all"
	}

	rawPRs, err := s.requestHelper.GetPullRequestsByRepo(ctx, org, token, project, repoID, azureStatus, author, branch)
	if err != nil {
		return nil, err
	}

	prs := make([]*types.PullRequest, 0, len(rawPRs))
	for _, it := range rawPRs {
		srcBranch := strings.TrimPrefix(it.SourceRefName, "refs/heads/")
		tgtBranch := strings.TrimPrefix(it.TargetRefName, "refs/heads/")

		headSHA := ""
		if it.LastMergeSourceCommit != nil {
			headSHA = it.LastMergeSourceCommit.ObjectID
		}
		baseSHA := ""
		if it.LastMergeTargetCommit != nil {
			baseSHA = it.LastMergeTargetCommit.ObjectID
		}

		prs = append(prs, &types.PullRequest{
			ID:           strconv.Itoa(it.PullRequestID),
			Number:       it.PullRequestID,
			PullNumber:   it.PullRequestID,
			Title:        it.Title,
			Description:  it.Description,
			Body:         it.Description,
			State:        it.Status,
			URL:          it.URL,
			PRURL:        it.URL,
			SourceBranch: srcBranch,
			TargetBranch: tgtBranch,
			HeadSHA:      headSHA,
			BaseSHA:      baseSHA,
			CreatedAt:    it.CreationDate.Format(time.RFC3339),
			Author:       it.CreatedBy.DisplayName,
			IsDraft:      it.IsDraft,
			User: types.PullRequestUser{
				ID:        it.CreatedBy.ID,
				Login:     it.CreatedBy.UniqueName,
				Username:  it.CreatedBy.UniqueName,
				Name:      it.CreatedBy.DisplayName,
				AvatarURL: it.CreatedBy.ImageURL,
			},
		})
	}

	return prs, nil
}

func (s *AzureDevOpsService) GetPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	return s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
}

func (s *AzureDevOpsService) GetPullRequestByNumber(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (*types.PullRequest, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	it, err := s.requestHelper.GetPullRequestDetails(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return nil, err
	}

	srcBranch := strings.TrimPrefix(it.SourceRefName, "refs/heads/")
	tgtBranch := strings.TrimPrefix(it.TargetRefName, "refs/heads/")

	headSHA := ""
	if it.LastMergeSourceCommit != nil {
		headSHA = it.LastMergeSourceCommit.ObjectID
	}
	baseSHA := ""
	if it.LastMergeTargetCommit != nil {
		baseSHA = it.LastMergeTargetCommit.ObjectID
	}

	return &types.PullRequest{
		ID:           strconv.Itoa(it.PullRequestID),
		Number:       it.PullRequestID,
		PullNumber:   it.PullRequestID,
		Title:        it.Title,
		Description:  it.Description,
		Body:         it.Description,
		State:        it.Status,
		URL:          it.URL,
		PRURL:        it.URL,
		SourceBranch: srcBranch,
		TargetBranch: tgtBranch,
		HeadSHA:      headSHA,
		BaseSHA:      baseSHA,
		CreatedAt:    it.CreationDate.Format(time.RFC3339),
		Author:       it.CreatedBy.DisplayName,
		IsDraft:      it.IsDraft,
		User: types.PullRequestUser{
			ID:        it.CreatedBy.ID,
			Login:     it.CreatedBy.UniqueName,
			Username:  it.CreatedBy.UniqueName,
			Name:      it.CreatedBy.DisplayName,
			AvatarURL: it.CreatedBy.ImageURL,
		},
	}, nil
}

func (s *AzureDevOpsService) GetPullRequestsByRepository(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor) ([]*types.PullRequest, error) {
	return s.GetPullRequests(ctx, orgData, &repo, "active", "", "")
}

func (s *AzureDevOpsService) GetPullRequestsWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestWithFiles, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "active", "", "")
	if err != nil {
		return nil, err
	}

	results := make([]*types.PullRequestWithFiles, 0, len(prs))
	for _, pr := range prs {
		files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, pr.Number)
		if err != nil {
			files = []*types.PullRequestFile{}
		}
		results = append(results, &types.PullRequestWithFiles{
			PullRequest:      *pr,
			PullNumber:       pr.Number,
			State:            pr.State,
			Title:            pr.Title,
			PullRequestFiles: files,
			Files:            files,
		})
	}

	return results, nil
}

func (s *AzureDevOpsService) GetPullRequestsForRTTM(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]*types.PullRequestCodeReviewTime, error) {
	prs, err := s.GetPullRequests(ctx, orgData, repo, "closed", "", "")
	if err != nil {
		return nil, err
	}

	var results []*types.PullRequestCodeReviewTime
	for _, pr := range prs {
		created, _ := time.Parse(time.RFC3339, pr.CreatedAt)
		results = append(results, &types.PullRequestCodeReviewTime{
			PRNumber:       pr.Number,
			ReviewDuration: 0,
			CreatedAt:      created,
			Author:         pr.Author,
		})
	}

	return results, nil
}

func (s *AzureDevOpsService) GetPullRequestsWithChangesRequested(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor) ([]types.PullRequestsWithChangesRequested, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	rawPRs, err := s.requestHelper.GetPullRequestsByRepo(ctx, org, token, project, repoID, "active", "", "")
	if err != nil {
		return nil, err
	}

	var results []types.PullRequestsWithChangesRequested
	for _, pr := range rawPRs {
		for _, r := range pr.Reviewers {
			if r.Vote < 0 {
				results = append(results, types.PullRequestsWithChangesRequested{
					Title:            pr.Title,
					Number:           pr.PullRequestID,
					ReviewDecision:   types.PullRequestReviewStateChangesRequested,
					ChangesRequested: true,
				})
				break
			}
		}
	}

	return results, nil
}

func (s *AzureDevOpsService) IsDraftPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (bool, error) {
	pr, err := s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
	if err != nil {
		return false, err
	}
	return pr.IsDraft, nil
}

func (s *AzureDevOpsService) GetReviewStatusByPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) (types.PullRequestReviewState, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	pr, err := s.requestHelper.GetPullRequestDetails(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return types.PullRequestReviewStatePending, err
	}

	hasApproved := false
	for _, r := range pr.Reviewers {
		if r.Vote == -10 {
			return types.PullRequestReviewStateChangesRequested, nil
		}
		if r.Vote >= 10 {
			hasApproved = true
		}
	}

	if hasApproved {
		return types.PullRequestReviewStateApproved, nil
	}

	return types.PullRequestReviewStatePending, nil
}

func (s *AzureDevOpsService) UpdateDescriptionInPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, description string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)
	return s.requestHelper.UpdatePullRequestDescription(ctx, org, token, project, repoID, prNumber, description)
}

func (s *AzureDevOpsService) MergePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, method string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	pr, err := s.requestHelper.GetPullRequestDetails(ctx, org, token, project, repoID, prNumber)
	if err != nil {
		return err
	}

	lastCommit := ""
	if pr.LastMergeSourceCommit != nil {
		lastCommit = pr.LastMergeSourceCommit.ObjectID
	}

	_, err = s.requestHelper.CompletePullRequest(ctx, org, token, project, repoID, prNumber, lastCommit)
	return err
}

func (s *AzureDevOpsService) ApprovePullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	// In Azure DevOps, approval vote is 10
	currentUser, _ := s.GetCurrentUser(ctx, orgData)
	reviewerID := ""
	if currentUser != nil {
		reviewerID = currentUser.ID
	}
	if reviewerID == "" {
		reviewerID = "self"
	}

	err := s.requestHelper.VotePullRequest(ctx, org, token, project, repoID, prNumber, reviewerID, 10)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *AzureDevOpsService) RequestChangesPullRequest(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, message string) error {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	// In Azure DevOps, rejection/changes requested vote is -10
	currentUser, _ := s.GetCurrentUser(ctx, orgData)
	reviewerID := ""
	if currentUser != nil {
		reviewerID = currentUser.ID
	}
	if reviewerID == "" {
		reviewerID = "self"
	}

	err := s.requestHelper.VotePullRequest(ctx, org, token, project, repoID, prNumber, reviewerID, -10)
	if err != nil {
		return err
	}

	if message != "" {
		_, _ = s.CreateCommentInPullRequest(ctx, orgData, repo, prNumber, message)
	}

	return nil
}

func (s *AzureDevOpsService) CheckIfPullRequestShouldBeApproved(ctx context.Context, orgData types.OrganizationAndTeamData, prNumber int, repo types.RepositoryDescriptor) (bool, error) {
	status, err := s.GetReviewStatusByPullRequest(ctx, orgData, &repo, prNumber)
	if err != nil {
		return false, err
	}
	return status == types.PullRequestReviewStateApproved, nil
}

func (s *AzureDevOpsService) CreatePullRequestWithFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, sourceBranch, targetBranch, title, description, commitMessage string, author *types.GitActor, files []types.PullRequestFileChange) (*types.PullRequest, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, &repo)

	created, err := s.requestHelper.CreatePullRequest(ctx, org, token, project, repoID, sourceBranch, targetBranch, title, description)
	if err != nil {
		return nil, err
	}

	return s.GetPullRequestByNumber(ctx, orgData, &repo, created.PullRequestID)
}

func (s *AzureDevOpsService) UploadFiles(ctx context.Context, orgData types.OrganizationAndTeamData, repo types.RepositoryDescriptor, branchName, baseBranch, message string, author *types.GitActor, files []types.PullRequestFileChange) (bool, error) {
	return true, nil
}

// -------------------------------------------------------------------------------------
// Commits & Diffs API
// -------------------------------------------------------------------------------------

func (s *AzureDevOpsService) GetCommits(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, branch, author string) ([]*types.Commit, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	rawCommits, err := s.requestHelper.GetCommits(ctx, org, token, project, repoID, branch)
	if err != nil {
		return nil, err
	}

	commits := make([]*types.Commit, 0, len(rawCommits))
	for _, it := range rawCommits {
		if author != "" && !strings.EqualFold(it.Author.Name, author) && !strings.EqualFold(it.Author.Email, author) {
			continue
		}

		commits = append(commits, &types.Commit{
			SHA:     it.CommitID,
			Message: it.Comment,
			Author: types.GitActor{
				Name:  it.Author.Name,
				Email: it.Author.Email,
			},
			AuthorName:  it.Author.Name,
			AuthorEmail: it.Author.Email,
			Date:        it.Author.Date,
		})
	}

	return commits, nil
}

func (s *AzureDevOpsService) GetCommitsForPullRequestForCodeReview(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.Commit, error) {
	pr, err := s.GetPullRequestByNumber(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	return s.GetCommits(ctx, orgData, repo, pr.SourceBranch, "")
}

func (s *AzureDevOpsService) GetFilesByPullRequestId(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int) ([]*types.PullRequestFile, error) {
	token := s.extractToken(orgData)
	org, project, repoID := s.parseOrgProjectRepo(orgData, repo)

	iterations, err := s.requestHelper.GetPullRequestIterations(ctx, org, token, project, repoID, prNumber)
	if err != nil || len(iterations) == 0 {
		return []*types.PullRequestFile{}, nil
	}

	lastIteration := iterations[len(iterations)-1]
	changes, err := s.requestHelper.GetPullRequestIterationChanges(ctx, org, token, project, repoID, prNumber, lastIteration.ID)
	if err != nil {
		return []*types.PullRequestFile{}, nil
	}

	// Retrieve PR details to obtain base and target commit IDs
	baseCommitID := ""
	targetCommitID := ""
	prDetails, err := s.requestHelper.GetPullRequestDetails(ctx, org, token, project, repoID, prNumber)
	if err == nil && prDetails != nil {
		if prDetails.LastMergeTargetCommit != nil {
			baseCommitID = prDetails.LastMergeTargetCommit.ObjectID
		}
		if prDetails.LastMergeSourceCommit != nil {
			targetCommitID = prDetails.LastMergeSourceCommit.ObjectID
		}
	}

	files := make([]*types.PullRequestFile, 0, len(changes))
	for _, it := range changes {
		cleanPath := strings.TrimPrefix(it.Item.Path, "/")
		status := "modified"
		if strings.EqualFold(it.ChangeType, "add") {
			status = "added"
		} else if strings.EqualFold(it.ChangeType, "delete") {
			status = "removed"
		}

		var originalContent, modifiedContent string
		if status != "added" && baseCommitID != "" {
			orig, err := s.requestHelper.GetFileContent(ctx, org, token, project, repoID, it.Item.Path, baseCommitID)
			if err == nil {
				originalContent = orig
			}
		}
		if status != "removed" && targetCommitID != "" {
			mod, err := s.requestHelper.GetFileContent(ctx, org, token, project, repoID, it.Item.Path, targetCommitID)
			if err == nil {
				modifiedContent = mod
			}
		}

		patch, adds, dels := GenerateTwoFilesPatch(cleanPath, cleanPath, originalContent, modifiedContent, baseCommitID, targetCommitID)
		changesCount := adds + dels
		if changesCount == 0 {
			changesCount = 1
		}

		files = append(files, &types.PullRequestFile{
			Filename:  cleanPath,
			Status:    status,
			Changes:   changesCount,
			Additions: adds,
			Deletions: dels,
			Patch:     patch,
		})
	}

	return files, nil
}

func (s *AzureDevOpsService) GetChangedFilesSinceLastCommit(ctx context.Context, orgData types.OrganizationAndTeamData, repo *types.RepositoryDescriptor, prNumber int, baseSHA, headSHA string) ([]string, error) {
	files, err := s.GetFilesByPullRequestId(ctx, orgData, repo, prNumber)
	if err != nil {
		return nil, err
	}
	filenames := make([]string, 0, len(files))
	for _, f := range files {
		filenames = append(filenames, f.Filename)
	}
	return filenames, nil
}

// -------------------------------------------------------------------------------------
// Comments & Reviews API (Threads)
// -------------------------------------------------------------------------------------
