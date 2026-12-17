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

// azureDevopsDomain is the domain of Azure DevOps Services.
const azureDevopsDomain = "dev.azure.com"

// pullRequestStatusTimeout bounds best-effort pull request status mirroring.
const pullRequestStatusTimeout = 30 * time.Second

// statusGenre is the genre of every status the promoter creates.
const statusGenre = "promoter"

// azdoGitClient is the subset of git.Client used for statuses.
type azdoGitClient interface {
	CreateCommitStatus(context.Context, git.CreateCommitStatusArgs) (*git.GitStatus, error)
	CreatePullRequestStatus(context.Context, git.CreatePullRequestStatusArgs) (*git.GitPullRequestStatus, error)
	GetPullRequests(context.Context, git.GetPullRequestsArgs) (*[]git.GitPullRequest, error)
	GetPullRequestIterations(context.Context, git.GetPullRequestIterationsArgs) (*[]git.GitPullRequestIteration, error)
}

// CommitStatus implements the scms.CommitStatusProvider interface for Azure DevOps.
type CommitStatus struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewAzureDevopsCommitStatusProvider creates a new instance of CommitStatus for Azure DevOps.
func NewAzureDevopsCommitStatusProvider(ctx context.Context, k8sClient client.Client, settingsMgr *settings.Manager, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*CommitStatus, error) {
	connection, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}

	return &CommitStatus{
		client:      connection,
		k8sClient:   k8sClient,
		settingsMgr: settingsMgr,
	}, nil
}

// Set sets the commit status for a given commit SHA in the specified repository, and mirrors it, best effort, onto
// the pull request iteration whose source commit is that SHA.
func (cs CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)
	logger.Info("Setting Commit Phase")

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, client.ObjectKey{
		Namespace: commitStatus.Namespace,
		Name:      commitStatus.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo.Spec.AzureDevOps == nil {
		return nil, fmt.Errorf("GitRepository %q has no Azure DevOps configuration", gitRepo.Name)
	}

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, cs.k8sClient, cs.settingsMgr, gitRepo, commitStatus)
	if err != nil {
		return nil, fmt.Errorf("failed to get SCM provider: %w", err)
	}
	providerSpec := scmProvider.GetSpec()
	if providerSpec == nil || providerSpec.AzureDevOps == nil {
		return nil, errors.New("SCM provider has no Azure DevOps configuration")
	}
	organization := providerSpec.AzureDevOps.Organization

	gitClient, err := git.NewClient(ctx, cs.client)
	if err != nil {
		return nil, fmt.Errorf("failed to create Git client: %w", err)
	}

	if commitStatus.Spec.Url == "" {
		commitStatus.Spec.Url = createCommitURL(gitRepo, organization, commitStatus.Spec.Sha)
	}

	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	name := commitStatus.Spec.Name
	genre := statusGenre
	description := commitStatus.Spec.Description
	targetURL := commitStatus.Spec.Url
	sha := commitStatus.Spec.Sha
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

	start := time.Now()
	created, err := gitClient.CreateCommitStatus(ctx, git.CreateCommitStatusArgs{
		GitCommitStatusToCreate: &git.GitStatus{
			Context: &git.GitStatusContext{
				Name:  &name,
				Genre: &genre,
			},
			State:       &state,
			Description: &description,
			TargetUrl:   &targetURL,
		},
		CommitId:     &sha,
		RepositoryId: &repoName,
		Project:      &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusCodeOrInternalError(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create commit status: %w", err)
	}

	if created != nil {
		if created.Id != nil {
			commitStatus.Status.Id = strconv.Itoa(*created.Id)
		}
		var createdState git.GitStatusState
		if created.State != nil {
			createdState = *created.State
		}
		commitStatus.Status.Phase = mapAzureDevOpsStateToPhase(createdState)
	} else {
		commitStatus.Status.Phase = mapAzureDevOpsStateToPhase("")
	}
	commitStatus.Status.Sha = commitStatus.Spec.Sha

	prCtx, cancel := context.WithTimeout(ctx, pullRequestStatusTimeout)
	defer cancel()
	cs.setPullRequestStatusBestEffort(prCtx, gitClient, gitRepo, commitStatus)

	return commitStatus, nil
}

// setPullRequestStatusBestEffort mirrors the commit status onto the latest iteration of every active pull request
// whose source commit is the status SHA. Azure DevOps status policies only read pull request statuses. Failures are
// only logged.
func (cs CommitStatus) setPullRequestStatusBestEffort(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus) {
	logger := log.FromContext(ctx)

	if gitClient == nil || gitRepo == nil || gitRepo.Spec.AzureDevOps == nil || commitStatus == nil {
		logger.V(4).Info("Skipping pull request status: missing client, repository or commit status")
		return
	}

	prIDs, err := cs.openPullRequestIDs(ctx, gitClient, gitRepo)
	if err != nil {
		logger.Error(err, "Failed to list active pull requests for pull request status, skipping",
			"sha", commitStatus.Spec.Sha)
		return
	}

	for _, prID := range prIDs {
		iterationID, err := cs.iterationIDForSHA(ctx, gitClient, gitRepo, prID, commitStatus.Spec.Sha)
		if err != nil {
			logger.Error(err, "Failed to list pull request iterations for pull request status, skipping pull request",
				"pullRequestId", prID)
			continue
		}
		if iterationID == 0 {
			continue
		}

		if err := cs.createPullRequestStatus(ctx, gitClient, gitRepo, commitStatus, prID, iterationID); err != nil {
			logger.Error(err, "Failed to set pull request status, ignoring",
				"pullRequestId", prID, "iterationId", iterationID)
			continue
		}
		logger.V(4).Info("Set pull request status", "pullRequestId", prID, "iterationId", iterationID)
	}
}

// openPullRequestIDs lists the IDs of the active pull requests of the repository, in list order.
func (cs CommitStatus) openPullRequestIDs(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository) ([]int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	status := git.PullRequestStatusValues.Active

	start := time.Now()
	prs, err := gitClient.GetPullRequests(ctx, git.GetPullRequestsArgs{
		RepositoryId: &repoName,
		Project:      &project,
		SearchCriteria: &git.GitPullRequestSearchCriteria{
			Status: &status,
		},
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeOrDefault(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list pull requests: %w", err)
	}
	if prs == nil {
		return nil, nil
	}

	ids := make([]int, 0, len(*prs))
	for _, pr := range *prs {
		if pr.PullRequestId == nil {
			continue
		}
		ids = append(ids, *pr.PullRequestId)
	}
	return ids, nil
}

// iterationIDForSHA returns the highest iteration ID of the pull request whose source commit is sha, or 0 when
// there is none.
func (cs CommitStatus) iterationIDForSHA(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, prID int, sha string) (int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

	start := time.Now()
	iterations, err := gitClient.GetPullRequestIterations(ctx, git.GetPullRequestIterationsArgs{
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeOrDefault(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to list iterations of pull request %d: %w", prID, err)
	}
	if iterations == nil {
		return 0, nil
	}
	return iterationIDMatchingSHA(*iterations, sha), nil
}

// createPullRequestStatus creates the pull request status for the commit status on the given iteration.
func (cs CommitStatus) createPullRequestStatus(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus, prID int, iterationID int) error {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	name := commitStatus.Spec.Name
	genre := statusGenre
	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	description := commitStatus.Spec.Description
	targetURL := commitStatus.Spec.Url

	start := time.Now()
	created, err := gitClient.CreatePullRequestStatus(ctx, git.CreatePullRequestStatusArgs{
		Status: &git.GitPullRequestStatus{
			Context: &git.GitStatusContext{
				Name:  &name,
				Genre: &genre,
			},
			State:       &state,
			Description: &description,
			TargetUrl:   &targetURL,
			IterationId: &iterationID,
		},
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusCodeOrDefault(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to create pull request status: %w", err)
	}
	if created == nil || created.Id == nil {
		return fmt.Errorf("pull request status for pull request %d was created without an id", prID)
	}
	return nil
}

// iterationIDMatchingSHA returns the highest iteration ID whose source commit equals sha (case-insensitively), or 0
// when no iteration matches. Iterations without an ID or source commit are ignored.
func iterationIDMatchingSHA(iterations []git.GitPullRequestIteration, sha string) int {
	best := 0
	for _, iteration := range iterations {
		if iteration.Id == nil || iteration.SourceRefCommit == nil || iteration.SourceRefCommit.CommitId == nil {
			continue
		}
		if !strings.EqualFold(*iteration.SourceRefCommit.CommitId, sha) {
			continue
		}
		if *iteration.Id > best {
			best = *iteration.Id
		}
	}
	return best
}

// mapPhaseToAzureDevOpsState maps a commit status phase to an Azure DevOps status state.
func mapPhaseToAzureDevOpsState(phase v1alpha1.CommitStatusPhase) git.GitStatusState {
	switch phase {
	case v1alpha1.CommitPhasePending:
		return git.GitStatusStateValues.Pending
	case v1alpha1.CommitPhaseSuccess:
		return git.GitStatusStateValues.Succeeded
	case v1alpha1.CommitPhaseFailure:
		return git.GitStatusStateValues.Failed
	default:
		return git.GitStatusStateValues.Pending
	}
}

// mapAzureDevOpsStateToPhase maps an Azure DevOps status state to a commit status phase.
func mapAzureDevOpsStateToPhase(state git.GitStatusState) v1alpha1.CommitStatusPhase {
	switch state {
	case git.GitStatusStateValues.Pending:
		return v1alpha1.CommitPhasePending
	case git.GitStatusStateValues.Succeeded:
		return v1alpha1.CommitPhaseSuccess
	case git.GitStatusStateValues.Failed, git.GitStatusStateValues.Error:
		return v1alpha1.CommitPhaseFailure
	default:
		return v1alpha1.CommitPhasePending
	}
}

// createCommitURL returns the web URL of a commit. It always uses dev.azure.com.
func createCommitURL(repo *v1alpha1.GitRepository, org string, sha string) string {
	var project, name string
	if repo != nil && repo.Spec.AzureDevOps != nil {
		project = repo.Spec.AzureDevOps.Project
		name = repo.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/commit/%s", azureDevopsDomain, org, project, name, sha)
}
