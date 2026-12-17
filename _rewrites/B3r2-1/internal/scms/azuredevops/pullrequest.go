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
// client returned by git.NewClient satisfies it; tests implement it with a fake.
type azdoPullRequestGetter interface {
	GetPullRequestById(context.Context, git.GetPullRequestByIdArgs) (*git.GitPullRequest, error)
}

// PullRequest implements scms.PullRequestProvider for Azure DevOps.
type PullRequest struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewAzdoPullRequestProvider creates a PullRequest provider for Azure DevOps.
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

// getGitRepository resolves the GitRepository referenced by the PullRequest.
func (pr *PullRequest) getGitRepository(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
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

// parsePullRequestID parses the pull request status ID.
func parsePullRequestID(pullRequest v1alpha1.PullRequest) (int, error) {
	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}
	return prID, nil
}

// recordPullRequestCall records an SCM call on the PullRequest API.
func recordPullRequestCall(ctx context.Context, gitRepo *v1alpha1.GitRepository, operation metrics.SCMOperation, statusCode int, start time.Time) {
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, operation, statusCode, time.Since(start), nil)
}

// codeOrInternalError returns successCode when err is nil and 500 otherwise.
func codeOrInternalError(err error, successCode int) int {
	if err != nil {
		return http.StatusInternalServerError
	}
	return successCode
}

// Create creates a pull request from head to base and returns its ID.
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

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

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
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreate, codeOrInternalError(err, http.StatusCreated), start)
	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}

	id := strconv.Itoa(*created.PullRequestId)
	logger.V(4).Info("Created Azure DevOps pull request", "id", id)
	return id, nil
}

// Update updates the title and description of the pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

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
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationUpdate, codeOrInternalError(err, http.StatusOK), start)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	return nil
}

// Close abandons the pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return err
	}

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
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
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationClose, codeOrInternalError(err, http.StatusOK), start)
	if err != nil {
		return fmt.Errorf("failed to close pull request: %w", err)
	}
	return nil
}

// Merge requests completion of the pull request at the expected source commit, then waits for Azure DevOps to
// complete it, which happens asynchronously.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return scms.MergeResult{}, err
	}

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	status := git.PullRequestStatusValues.Completed
	message := pullRequest.Spec.Commit.Message
	deleteSourceBranch := false
	mergeSha := pullRequest.Spec.MergeSha

	start := time.Now()
	_, err = gitClient.UpdatePullRequest(ctx, git.UpdatePullRequestArgs{
		GitPullRequestToUpdate: &git.GitPullRequest{
			Status: &status,
			CompletionOptions: &git.GitPullRequestCompletionOptions{
				MergeCommitMessage: &message,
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
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationMerge, codeOrInternalError(err, http.StatusOK), start)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to complete pull request: %w", err)
	}

	sha, err := waitForCompletion(ctx, gitClient, gitRepo, prID, completionTimeout, completionPollInterval)
	if err != nil {
		return scms.MergeResult{}, err
	}
	return scms.MergeResult{CommitSHA: sha}, nil
}

// waitForCompletion polls the pull request until Azure DevOps reports it completed, and returns the merge commit
// SHA. The first poll is immediate.
func waitForCompletion(ctx context.Context, gitClient azdoPullRequestGetter, gitRepo *v1alpha1.GitRepository, prID int, timeout, interval time.Duration) (string, error) {
	var project string
	if gitRepo != nil && gitRepo.Spec.AzureDevOps != nil {
		project = gitRepo.Spec.AzureDevOps.Project
	}

	var last *git.GitPullRequest
	err := wait.PollUntilContextTimeout(ctx, interval, timeout, true, func(pollCtx context.Context) (bool, error) {
		id := prID
		start := time.Now()
		got, err := gitClient.GetPullRequestById(pollCtx, git.GetPullRequestByIdArgs{
			PullRequestId: &id,
			Project:       &project,
		})
		if pollCtx.Err() == nil {
			recordPullRequestCall(pollCtx, gitRepo, metrics.SCMOperationGet, codeOrInternalError(err, http.StatusOK), start)
		}
		if err != nil {
			return false, fmt.Errorf("failed to get pull request %d after requesting completion: %w", prID, err)
		}
		if got == nil || got.Status == nil {
			return false, nil
		}
		last = got
		switch *got.Status {
		case git.PullRequestStatusValues.Completed:
			return true, nil
		case git.PullRequestStatusValues.Abandoned:
			return false, fmt.Errorf("pull request %d was abandoned while waiting for it to complete", prID)
		}
		if got.MergeFailureMessage != nil && *got.MergeFailureMessage != "" {
			return false, fmt.Errorf("pull request %d could not be completed: %s", prID, *got.MergeFailureMessage)
		}
		return false, nil
	})
	if err != nil {
		if wait.Interrupted(err) && ctx.Err() == nil {
			var mergeStatus string
			if last != nil && last.MergeStatus != nil {
				mergeStatus = string(*last.MergeStatus)
			}
			return "", fmt.Errorf("pull request %d was not completed within %s of the completion request (mergeStatus %q)", prID, timeout.String(), mergeStatus)
		}
		return "", err
	}

	if last != nil && last.LastMergeCommit != nil && last.LastMergeCommit.CommitId != nil {
		return *last.LastMergeCommit.CommitId, nil
	}
	return "", nil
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

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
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
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationList, codeOrInternalError(err, http.StatusOK), start)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to search pull requests: %w", err)
	}
	if prs == nil || len(*prs) == 0 {
		return scms.FindOpenResult{}, nil
	}

	first := (*prs)[0]
	if first.PullRequestId == nil || first.Status == nil || first.CreationDate == nil {
		return scms.FindOpenResult{}, fmt.Errorf("pull request list response for %q to %q is missing the pull request id, status or creation date",
			sourceRef, targetRef)
	}
	prID := *first.PullRequestId

	if _, err := pr.generatePullRequestUrl(ctx, pullRequest, prID); err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to generate pull request URL: %w", err)
	}

	log.FromContext(ctx).V(4).Info("Found open Azure DevOps pull request", "id", prID, "status", *first.Status)
	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.Itoa(prID),
		CreationTime:   first.CreationDate.Time,
		LabelsReported: false,
	}, nil
}

// Get fetches the pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitClient, err := pr.newGitClient(ctx)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	project := gitRepo.Spec.AzureDevOps.Project

	start := time.Now()
	got, err := gitClient.GetPullRequestById(ctx, git.GetPullRequestByIdArgs{
		PullRequestId: &prID,
		Project:       &project,
	})
	if err != nil {
		if isAzureDevOpsNotFound(err) {
			recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, http.StatusNotFound, start)
			return scms.GetPullRequestResult{}, nil
		}
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, http.StatusInternalServerError, start)
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, http.StatusOK, start)
	if got == nil {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{Found: true}
	if got.Status != nil {
		result.State = mapAzureDevOpsPRStatusToState(*got.Status)
	} else {
		result.State = mapAzureDevOpsPRStatusToState("")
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

// generatePullRequestUrl returns the web URL of pull request prId. It needs only the SCM provider object, not its
// Secret.
func (pr *PullRequest) generatePullRequestUrl(ctx context.Context, prObj v1alpha1.PullRequest, prId int) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, prObj)
	if err != nil {
		return "", err
	}

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, pr.k8sClient, pr.settingsMgr, gitRepo, &prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get SCM provider: %w", err)
	}

	var org string
	if azdo := scmProvider.GetSpec().AzureDevOps; azdo != nil {
		org = azdo.Organization
	}
	var project, name string
	if gitRepo.Spec.AzureDevOps != nil {
		project = gitRepo.Spec.AzureDevOps.Project
		name = gitRepo.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/pullrequest/%d", domainOf(scmProvider), org, project, name, prId), nil
}

// AddLabels adds labels (tags) to the pull request. Azure DevOps creates missing tags.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := parsePullRequestID(pullRequest)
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

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

	for _, labelName := range labelNames {
		name := labelName
		start := time.Now()
		_, err := gitClient.CreatePullRequestLabel(ctx, git.CreatePullRequestLabelArgs{
			Label:         &core.WebApiCreateTagRequestData{Name: &name},
			RepositoryId:  &repoName,
			PullRequestId: &prID,
			Project:       &project,
		})
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationAddLabels, statusCodeFor(err, http.StatusOK, http.StatusInternalServerError), start)
		if err != nil {
			return fmt.Errorf("failed to add label %q to pull request: %w", labelName, err)
		}
	}
	return nil
}

// RemoveLabels removes labels (tags) from the pull request. Labels that are not on the pull request are ignored.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := parsePullRequestID(pullRequest)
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

	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

	for _, labelName := range labelNames {
		name := labelName
		start := time.Now()
		err := gitClient.DeletePullRequestLabels(ctx, git.DeletePullRequestLabelsArgs{
			LabelIdOrName: &name,
			RepositoryId:  &repoName,
			PullRequestId: &prID,
			Project:       &project,
		})
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationRemoveLabels, statusCodeFor(err, http.StatusOK, http.StatusInternalServerError), start)
		if err != nil {
			if isAzureDevOpsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", labelName, err)
		}
	}
	return nil
}

// mapAzureDevOpsPRStatusToState maps an Azure DevOps pull request status to a PullRequestState.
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

// ensureRefsFormat returns the branch as a full ref name: refs/heads/<name> unless it already starts with refs/.
func ensureRefsFormat(branchName string) string {
	if branchName == "" {
		return ""
	}
	if strings.HasPrefix(branchName, "refs/") {
		return branchName
	}
	return "refs/heads/" + branchName
}

// getFormattedRefs formats the source and target branches as full ref names.
func getFormattedRefs(head, base string) (string, string, error) {
	sourceRef := ensureRefsFormat(head)
	targetRef := ensureRefsFormat(base)
	if sourceRef == "" || targetRef == "" {
		return "", "", errors.New("source and target branches are required for pull request creation")
	}
	return sourceRef, targetRef, nil
}
