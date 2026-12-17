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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements the scms.PullRequestProvider interface for Azure DevOps.
type PullRequest struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewAzdoPullRequestProvider creates a new instance of PullRequest for Azure DevOps.
func NewAzdoPullRequestProvider(k8sClient client.Client, settingsMgr *settings.Manager, secret v1.Secret, scmProvider v1alpha1.GenericScmProvider, org string) (*PullRequest, error) {
	connection, _, err := GetClient(context.Background(), scmProvider, secret, org)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		client:      connection,
		k8sClient:   k8sClient,
		settingsMgr: settingsMgr,
	}, nil
}

// gitRepository resolves the GitRepository referenced by the pull request.
func (pr *PullRequest) gitRepository(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo.Spec.AzureDevOps == nil {
		return nil, fmt.Errorf("GitRepository %q has no Azure DevOps configuration", gitRepo.Name)
	}
	return gitRepo, nil
}

// repoAndClient resolves the GitRepository referenced by the pull request and creates a Git client.
func (pr *PullRequest) repoAndClient(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, git.Client, error) {
	gitRepo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return nil, nil, err
	}

	gitClient, err := git.NewClient(ctx, pr.client)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create Git client: %w", err)
	}
	return gitRepo, gitClient, nil
}

// parsePullRequestID parses status.id of the pull request.
func parsePullRequestID(pullRequest v1alpha1.PullRequest) (int, error) {
	prID, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}
	return prID, nil
}

// Create creates a new pull request with the specified title, head branch, base branch, and description.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	if title == "" {
		return "", errors.New("title is required for pull request creation")
	}

	sourceRef, targetRef, err := getFormattedRefs(head, base)
	if err != nil {
		return "", fmt.Errorf("failed to validate branch reference: %w", err)
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
	if err != nil {
		return "", err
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusCodeOrInternalError(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}
	if created == nil || created.PullRequestId == nil {
		return "", errors.New("failed to create pull request: response has no pull request id")
	}

	logger.V(4).Info("Created Azure DevOps pull request", "id", *created.PullRequestId)
	return strconv.Itoa(*created.PullRequestId), nil
}

// Update updates the title and description of an existing pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return err
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusCodeOrInternalError(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	return nil
}

// Close abandons an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return err
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusCodeOrInternalError(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to close pull request: %w", err)
	}
	return nil
}

// Merge completes an existing pull request. Completion is asynchronous in Azure DevOps, so the merge commit SHA is
// left to a later Get.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
			// Azure DevOps rejects the completion when the source branch moved past this commit.
			LastMergeSourceCommit: &git.GitCommitRef{
				CommitId: &mergeSha,
			},
		},
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusCodeOrInternalError(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to complete pull request: %w", err)
	}
	return scms.MergeResult{}, nil
}

// FindOpen looks for an active pull request from the source branch to the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeOrInternalError(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to search pull requests: %w", err)
	}
	if prs == nil {
		return scms.FindOpenResult{}, nil
	}

	for _, found := range *prs {
		if found.PullRequestId == nil {
			continue
		}
		prID := *found.PullRequestId

		url, err := pr.generatePullRequestUrl(ctx, pullRequest, prID)
		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to generate pull request URL: %w", err)
		}
		logger.V(4).Info("Found open Azure DevOps pull request", "id", prID, "url", url)

		result := scms.FindOpenResult{
			Found: true,
			ID:    strconv.Itoa(prID),
			// The list response carries no labels.
			LabelsReported: false,
		}
		if found.CreationDate != nil {
			result.CreationTime = found.CreationDate.Time
		}
		return result, nil
	}

	return scms.FindOpenResult{}, nil
}

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	project := gitRepo.Spec.AzureDevOps.Project

	start := time.Now()
	found, err := gitClient.GetPullRequestById(ctx, git.GetPullRequestByIdArgs{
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
	if found == nil {
		return scms.GetPullRequestResult{}, nil
	}

	var prStatus git.PullRequestStatus
	if found.Status != nil {
		prStatus = *found.Status
	}
	result := scms.GetPullRequestResult{
		Found: true,
		State: mapAzureDevOpsPRStatusToState(prStatus),
	}
	if result.State == v1alpha1.PullRequestMerged && found.LastMergeCommit != nil && found.LastMergeCommit.CommitId != nil {
		result.MergedTargetSHA = *found.LastMergeCommit.CommitId
	}
	if found.ClosedDate != nil {
		result.MergedAt = found.ClosedDate.Time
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

// generatePullRequestUrl builds the web URL of pull request prId. It needs only the SCM provider spec, not its
// Secret, which for a ClusterScmProvider lives in the controller namespace.
func (pr *PullRequest) generatePullRequestUrl(ctx context.Context, prObj v1alpha1.PullRequest, prId int) (string, error) {
	gitRepo, err := pr.gitRepository(ctx, prObj)
	if err != nil {
		return "", err
	}

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, pr.k8sClient, pr.settingsMgr, gitRepo, &prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get SCM provider: %w", err)
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.AzureDevOps == nil {
		return "", errors.New("SCM provider has no Azure DevOps configuration")
	}

	domain := spec.AzureDevOps.Domain
	if domain == "" {
		domain = azureDevopsDomain
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/pullrequest/%d",
		domain,
		spec.AzureDevOps.Organization,
		gitRepo.Spec.AzureDevOps.Project,
		gitRepo.Spec.AzureDevOps.Name,
		prId,
	), nil
}

// AddLabels adds labels (tags) to the pull request. Azure DevOps creates missing tags.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labelNames []string) error {
	prID, err := parsePullRequestID(pullRequest)
	if err != nil {
		return err
	}
	if len(labelNames) == 0 {
		return nil
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, statusCodeOrDefault(err, http.StatusOK), time.Since(start), nil)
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
	if len(labelNames) == 0 {
		return nil
	}

	gitRepo, gitClient, err := pr.repoAndClient(ctx, pullRequest)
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
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, statusCodeOrDefault(err, http.StatusOK), time.Since(start), nil)
		if err != nil {
			if isAzureDevOpsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", labelName, err)
		}
	}
	return nil
}

// mapAzureDevOpsPRStatusToState maps an Azure DevOps pull request status to a pull request state.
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

// ensureRefsFormat returns branchName as a full ref name: refs/heads/<name> unless it already starts with refs/.
func ensureRefsFormat(branchName string) string {
	if branchName == "" {
		return ""
	}
	if strings.HasPrefix(branchName, "refs/") {
		return branchName
	}
	return "refs/heads/" + branchName
}

// getFormattedRefs returns the source and target branches as full ref names.
func getFormattedRefs(head, base string) (string, string, error) {
	sourceRef := ensureRefsFormat(head)
	targetRef := ensureRefsFormat(base)
	if sourceRef == "" || targetRef == "" {
		return "", "", errors.New("source and target branches are required for pull request creation")
	}
	return sourceRef, targetRef, nil
}
