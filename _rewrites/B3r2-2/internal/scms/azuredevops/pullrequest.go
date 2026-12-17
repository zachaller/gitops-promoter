package azuredevops

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/microsoft/azure-devops-go-api/azuredevops/v7"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/core"
	"github.com/microsoft/azure-devops-go-api/azuredevops/v7/git"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	// completionTimeout bounds how long Merge waits for Azure DevOps to complete a pull request.
	completionTimeout      = 30 * time.Second
	completionPollInterval = time.Second
)

// azdoPullRequestGetter is the Azure DevOps git API surface used to wait for a pull request to complete. The
// git.Client returned by git.NewClient satisfies it; tests implement it with a fake.
type azdoPullRequestGetter interface {
	GetPullRequestById(context.Context, git.GetPullRequestByIdArgs) (*git.GitPullRequest, error)
}

// waitForCompletion polls the pull request until Azure DevOps reports it completed, and returns the merge commit
// SHA of the completion. Azure DevOps completes pull requests asynchronously.
func waitForCompletion(ctx context.Context, gitClient azdoPullRequestGetter, gitRepo *v1alpha1.GitRepository, prID int, timeout, interval time.Duration) (string, error) {
	logger := log.FromContext(ctx)

	var project string
	if gitRepo != nil && gitRepo.Spec.AzureDevOps != nil {
		project = gitRepo.Spec.AzureDevOps.Project
	}

	var last *git.GitPullRequest
	var stopErr error

	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(pollCtx context.Context) (bool, error) {
		id := prID
		start := time.Now()
		got, err := gitClient.GetPullRequestById(pollCtx, git.GetPullRequestByIdArgs{
			PullRequestId: &id,
			Project:       &project,
		})
		if pollCtx.Err() == nil {
			statusCode := http.StatusOK
			if err != nil {
				statusCode = http.StatusInternalServerError
			}
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
		}
		if err != nil {
			if pollCtx.Err() != nil {
				// The request was cut off by the end of the wait; report the wait's outcome instead.
				return false, nil
			}
			stopErr = fmt.Errorf("failed to get pull request %d after requesting completion: %w", prID, err)
			return false, stopErr
		}
		if got == nil || got.Status == nil {
			return false, nil
		}
		last = got

		switch *got.Status {
		case git.PullRequestStatusValues.Completed:
			return true, nil
		case git.PullRequestStatusValues.Abandoned:
			stopErr = fmt.Errorf("pull request %d was abandoned while waiting for it to complete", prID)
			return false, stopErr
		}

		if msg := derefString(got.MergeFailureMessage); msg != "" {
			stopErr = fmt.Errorf("pull request %d could not be completed: %s", prID, msg)
			return false, stopErr
		}
		logger.V(4).Info("Waiting for Azure DevOps pull request to complete", "pullRequestId", prID, "mergeStatus", mergeStatusOf(got))
		return false, nil
	})
	if stopErr != nil {
		return "", stopErr
	}
	if err != nil {
		if wait.Interrupted(err) && ctx.Err() == nil {
			return "", fmt.Errorf("pull request %d was not completed within %s of the completion request (mergeStatus %q)", prID, timeout.String(), mergeStatusOf(last))
		}
		return "", err //nolint:wrapcheck // the caller's context error is returned as is
	}

	if last != nil && last.LastMergeCommit != nil && last.LastMergeCommit.CommitId != nil {
		return *last.LastMergeCommit.CommitId, nil
	}
	return "", nil
}

// mergeStatusOf returns the merge status of the pull request, or "" when unknown.
func mergeStatusOf(pr *git.GitPullRequest) string {
	if pr == nil || pr.MergeStatus == nil {
		return ""
	}
	return string(*pr.MergeStatus)
}

// PullRequest implements the scms.PullRequestProvider interface for Azure DevOps.
type PullRequest struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewAzdoPullRequestProvider creates a new instance of PullRequest for Azure DevOps.
func NewAzdoPullRequestProvider(k8sClient client.Client, settingsMgr *settings.Manager, secret v1.Secret, scmProvider v1alpha1.GenericScmProvider, org string) (*PullRequest, error) {
	conn, _, err := GetClient(context.Background(), scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		client:      conn,
		k8sClient:   k8sClient,
		settingsMgr: settingsMgr,
	}, nil
}

// getGitRepository resolves the GitRepository referenced by the pull request.
func (pr *PullRequest) getGitRepository(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	return gitRepo, nil
}

// newGitClient creates an Azure DevOps git client from the provider's connection.
func (pr *PullRequest) newGitClient(ctx context.Context) (git.Client, error) {
	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return nil, fmt.Errorf("failed to create Git client: %w", err)
	}
	return gitClient, nil
}

// repoArgs returns the repository name and project of the GitRepository.
func repoArgs(gitRepo *v1alpha1.GitRepository) (string, string) {
	if gitRepo == nil || gitRepo.Spec.AzureDevOps == nil {
		return "", ""
	}
	return gitRepo.Spec.AzureDevOps.Name, gitRepo.Spec.AzureDevOps.Project
}

// parsePRID parses the pull request ID from the PullRequest status.
func parsePRID(prObj v1alpha1.PullRequest) (int, error) {
	prID, err := strconv.Atoi(prObj.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}
	return prID, nil
}

// errorStatusCode returns 500 when err is non-nil, else successCode.
func errorStatusCode(err error, successCode int) int {
	if err != nil {
		return http.StatusInternalServerError
	}
	return successCode
}

// Create creates a new pull request with the specified title, head, base, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	if title == "" {
		return "", errors.New("title is required for pull request creation")
	}

	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}

	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return "", err
	}

	sourceRef, targetRef, err := getFormattedRefs(head, base)
	if err != nil {
		return "", fmt.Errorf("failed to validate branch reference: %w", err)
	}

	repoName, project := repoArgs(gitRepo)
	start := time.Now()
	created, err := gitClient.CreatePullRequest(ctx, git.CreatePullRequestArgs{
		GitPullRequestToCreate: &git.GitPullRequest{
			Title:         &title,
			Description:   &description,
			SourceRefName: &sourceRef,
			TargetRefName: &targetRef,
		},
		RepositoryId: &repoName,
		Project:      &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, errorStatusCode(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}

	id := strconv.Itoa(*created.PullRequestId)
	logger.V(4).Info("Created Azure DevOps pull request", "pullRequestId", id)
	return id, nil
}

// Update updates an existing pull request with the specified title and description.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName, project := repoArgs(gitRepo)
	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &git.GitPullRequest{
			Title:       &title,
			Description: &description,
		},
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, errorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	return nil
}

// Close abandons an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName, project := repoArgs(gitRepo)
	status := git.PullRequestStatusValues.Abandoned
	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &git.GitPullRequest{
			Status: &status,
		},
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, errorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to close pull request: %w", err)
	}
	return nil
}

// Merge requests completion of an existing pull request and waits for Azure DevOps to complete it.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return scms.MergeResult{}, err
	}

	repoName, project := repoArgs(gitRepo)
	status := git.PullRequestStatusValues.Completed
	mergeCommitMessage := pullRequest.Spec.Commit.Message
	deleteSourceBranch := false
	mergeSha := pullRequest.Spec.MergeSha

	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &git.GitPullRequest{
			Status: &status,
			CompletionOptions: &git.GitPullRequestCompletionOptions{
				MergeCommitMessage: &mergeCommitMessage,
				DeleteSourceBranch: &deleteSourceBranch,
			},
			LastMergeSourceCommit: &git.GitCommitRef{
				CommitId: &mergeSha,
			},
		},
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, errorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to complete pull request: %w", err)
	}

	sha, err := waitForCompletion(ctx, gitClient, gitRepo, prID, completionTimeout, completionPollInterval)
	if err != nil {
		return scms.MergeResult{}, err
	}
	logger.V(4).Info("Azure DevOps pull request completed", "pullRequestId", prID, "mergeCommit", sha)
	return scms.MergeResult{CommitSHA: sha}, nil
}

// FindOpen looks for an active pull request from the source branch to the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return scms.FindOpenResult{}, err
	}

	repoName, project := repoArgs(gitRepo)
	status := git.PullRequestStatusValues.Active
	sourceRef := ensureRefsFormat(pullRequest.Spec.SourceBranch)
	targetRef := ensureRefsFormat(pullRequest.Spec.TargetBranch)

	start := time.Now()
	prs, err := gitClient.GetPullRequests(ctx, git.GetPullRequestsArgs{
		RepositoryId: &repoName,
		Project:      &project,
		SearchCriteria: &git.GitPullRequestSearchCriteria{
			Status:        &status,
			SourceRefName: &sourceRef,
			TargetRefName: &targetRef,
		},
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, errorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to search pull requests: %w", err)
	}
	if prs == nil || len(*prs) == 0 {
		return scms.FindOpenResult{}, nil
	}

	first := (*prs)[0]
	if first.PullRequestId == nil || first.Status == nil || first.CreationDate == nil {
		return scms.FindOpenResult{}, errors.New("azure DevOps returned a pull request without id, status or creation date")
	}
	prID := *first.PullRequestId

	if _, err := pr.generatePullRequestUrl(ctx, pullRequest, prID); err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to generate pull request URL: %w", err)
	}

	log.FromContext(ctx).V(4).Info("Found open Azure DevOps pull request", "pullRequestId", prID, "status", string(*first.Status))
	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.Itoa(prID),
		CreationTime:   first.CreationDate.Time,
		LabelsReported: false,
	}, nil
}

// Get fetches a pull request by its ID.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	_, project := repoArgs(gitRepo)
	start := time.Now()
	got, err := gitClient.GetPullRequestById(ctx, git.GetPullRequestByIdArgs{
		PullRequestId: &prID,
		Project:       &project,
	})
	if err != nil {
		if isAzureDevOpsNotFound(err) {
			metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, http.StatusNotFound, time.Since(start), nil)
			return scms.GetPullRequestResult{}, nil
		}
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, http.StatusInternalServerError, time.Since(start), nil)
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, http.StatusOK, time.Since(start), nil)
	if got == nil {
		return scms.GetPullRequestResult{}, nil
	}

	var prStatus git.PullRequestStatus
	if got.Status != nil {
		prStatus = *got.Status
	}
	result := scms.GetPullRequestResult{
		Found: true,
		State: mapAzureDevOpsPRStatusToState(prStatus),
	}
	if result.State == v1alpha1.PullRequestMerged && got.LastMergeCommit != nil && got.LastMergeCommit.CommitId != nil {
		result.MergedTargetSHA = *got.LastMergeCommit.CommitId
	}
	if got.ClosedDate != nil {
		result.MergedAt = got.ClosedDate.Time
	}
	return result, nil
}

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return "", fmt.Errorf("failed to convert PR ID to int when generating pull request url: %w", err)
	}
	return pr.generatePullRequestUrl(ctx, pullRequest, prID)
}

// generatePullRequestUrl returns the web URL of the pull request with the given ID. It resolves only the SCM
// provider spec, never its Secret.
func (pr *PullRequest) generatePullRequestUrl(ctx context.Context, prObj v1alpha1.PullRequest, prId int) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, prObj)
	if err != nil {
		return "", err
	}

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, pr.k8sClient, pr.settingsMgr, gitRepo, &prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get SCM provider: %w", err)
	}

	repoName, project := repoArgs(gitRepo)
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/pullrequest/%d", domainOrDefault(scmProvider), organization(scmProvider), project, repoName, prId), nil
}

// AddLabels adds labels (tags) to the pull request. Azure DevOps creates missing tags.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName, project := repoArgs(gitRepo)
	for _, labelName := range labelNames {
		name := labelName
		start := time.Now()
		_, err := gitClient.CreatePullRequestLabel(ctx, git.CreatePullRequestLabelArgs{
			Label:         &core.WebApiCreateTagRequestData{Name: &name},
			PullRequestId: &prID,
			Project:       &project,
			RepositoryId:  &repoName,
		})
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, statusCodeFor(err, http.StatusOK), time.Since(start), nil)
		if err != nil {
			return fmt.Errorf("failed to add label %q to pull request: %w", labelName, err)
		}
	}
	return nil
}

// RemoveLabels removes labels (tags) from the pull request. Labels that are not on the pull request are ignored.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := parsePRID(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName, project := repoArgs(gitRepo)
	for _, labelName := range labelNames {
		name := labelName
		start := time.Now()
		err := gitClient.DeletePullRequestLabels(ctx, git.DeletePullRequestLabelsArgs{
			LabelIdOrName: &name,
			PullRequestId: &prID,
			Project:       &project,
			RepositoryId:  &repoName,
		})
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, statusCodeFor(err, http.StatusOK), time.Since(start), nil)
		if err != nil {
			if isAzureDevOpsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", labelName, err)
		}
	}
	return nil
}

// mapAzureDevOpsPRStatusToState maps an Azure DevOps pull request status to a PullRequest state.
func mapAzureDevOpsPRStatusToState(status git.PullRequestStatus) v1alpha1.PullRequestState {
	switch status {
	case git.PullRequestStatusValues.Active:
		return v1alpha1.PullRequestOpen
	case git.PullRequestStatusValues.Completed:
		return v1alpha1.PullRequestMerged
	case git.PullRequestStatusValues.Abandoned:
		return v1alpha1.PullRequestClosed
	default:
		return v1alpha1.PullRequestOpen
	}
}

// ensureRefsFormat returns the branch name as a full ref: names already starting with refs/ are unchanged, others
// get the refs/heads/ prefix. An empty name stays empty.
func ensureRefsFormat(branchName string) string {
	if branchName == "" {
		return ""
	}
	if strings.HasPrefix(branchName, "refs/") {
		return branchName
	}
	return "refs/heads/" + branchName
}

// getFormattedRefs returns the source and target branches as full refs. Both are required.
func getFormattedRefs(head, base string) (string, string, error) {
	sourceRef := ensureRefsFormat(head)
	targetRef := ensureRefsFormat(base)
	if sourceRef == "" || targetRef == "" {
		return "", "", errors.New("source and target branches are required for pull request creation")
	}
	return sourceRef, targetRef, nil
}
