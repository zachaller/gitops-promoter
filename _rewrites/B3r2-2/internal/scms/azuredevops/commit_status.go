package azuredevops

import (
	"context"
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

const azureDevopsDomain = "dev.azure.com"

// pullRequestStatusTimeout bounds best-effort pull request status mirroring.
const pullRequestStatusTimeout = 30 * time.Second

// promoterStatusGenre is the genre of every status the promoter posts.
const promoterStatusGenre = "promoter"

// azdoGitClient is the subset of git.Client used for statuses. The git.Client returned by git.NewClient satisfies
// it; tests implement it with a fake.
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
	conn, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{
		client:      conn,
		k8sClient:   k8sClient,
		settingsMgr: settingsMgr,
	}, nil
}

// Set sets the commit status for a given commit SHA in the specified repository, then mirrors it, best effort, onto
// the open pull requests whose latest matching iteration has the commit as its source.
func (cs CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Setting Azure DevOps commit status", "sha", commitStatus.Spec.Sha, "phase", commitStatus.Spec.Phase)

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, client.ObjectKey{
		Namespace: commitStatus.Namespace,
		Name:      commitStatus.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, cs.k8sClient, cs.settingsMgr, gitRepo, commitStatus)
	if err != nil {
		return nil, fmt.Errorf("failed to get SCM provider: %w", err)
	}

	gitClient, err := git.NewClient(ctx, cs.client)
	if err != nil {
		return nil, fmt.Errorf("failed to create Git client: %w", err)
	}

	var project, repoName string
	if gitRepo.Spec.AzureDevOps != nil {
		project = gitRepo.Spec.AzureDevOps.Project
		repoName = gitRepo.Spec.AzureDevOps.Name
	}

	if commitStatus.Spec.Url == "" {
		commitStatus.Spec.Url = createCommitURL(gitRepo, organization(scmProvider), commitStatus.Spec.Sha)
	}

	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	genre := promoterStatusGenre
	name := commitStatus.Spec.Name
	description := commitStatus.Spec.Description
	targetURL := commitStatus.Spec.Url
	sha := commitStatus.Spec.Sha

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
	statusCode := http.StatusCreated
	if err != nil {
		statusCode = http.StatusInternalServerError
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusCode, time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create commit status: %w", err)
	}

	commitStatus.Status.Id = strconv.Itoa(*created.Id)
	commitStatus.Status.Phase = mapAzureDevOpsStateToPhase(*created.State)
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	statusContext := *created.Context
	logger.V(4).Info("Created Azure DevOps commit status", "id", commitStatus.Status.Id, "context", derefString(statusContext.Name))

	prCtx, cancel := context.WithTimeout(ctx, pullRequestStatusTimeout)
	defer cancel()
	cs.setPullRequestStatusBestEffort(prCtx, gitClient, gitRepo, commitStatus)

	return commitStatus, nil
}

// setPullRequestStatusBestEffort mirrors the commit status onto every active pull request whose iteration has the
// status SHA as its source commit. Azure DevOps status policies only read pull request statuses. Failures are
// logged and otherwise ignored.
func (cs CommitStatus) setPullRequestStatusBestEffort(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus) {
	logger := log.FromContext(ctx)
	if gitClient == nil || gitRepo == nil || gitRepo.Spec.AzureDevOps == nil || commitStatus == nil {
		logger.V(4).Info("Skipping Azure DevOps pull request status: missing client, repository or commit status")
		return
	}

	prIDs, err := cs.openPullRequestIDs(ctx, gitClient, gitRepo)
	if err != nil {
		logger.Error(err, "failed to list Azure DevOps pull requests to mirror commit status, skipping", "sha", commitStatus.Spec.Sha)
		return
	}

	for _, prID := range prIDs {
		iterationID, err := cs.iterationIDForSHA(ctx, gitClient, gitRepo, prID, commitStatus.Spec.Sha)
		if err != nil {
			logger.Error(err, "failed to list Azure DevOps pull request iterations, skipping pull request", "pullRequestId", prID)
			continue
		}
		if iterationID == 0 {
			continue
		}
		if err := cs.createPullRequestStatus(ctx, gitClient, gitRepo, commitStatus, prID, iterationID); err != nil {
			logger.Error(err, "failed to create Azure DevOps pull request status", "pullRequestId", prID, "iterationId", iterationID)
			continue
		}
		logger.V(4).Info("Mirrored commit status onto Azure DevOps pull request", "pullRequestId", prID, "iterationId", iterationID)
	}
}

// openPullRequestIDs lists the IDs of the active pull requests of the repository, in list order.
func (cs CommitStatus) openPullRequestIDs(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository) ([]int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	status := git.PullRequestStatusValues.Active

	start := time.Now()
	prs, err := gitClient.GetPullRequests(ctx, git.GetPullRequestsArgs{
		RepositoryId:   &repoName,
		Project:        &project,
		SearchCriteria: &git.GitPullRequestSearchCriteria{Status: &status},
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeFor(err, http.StatusOK), time.Since(start), nil)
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

// iterationIDForSHA returns the highest iteration ID of the pull request whose source commit is sha, or 0 when none.
func (cs CommitStatus) iterationIDForSHA(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, prID int, sha string) (int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project

	start := time.Now()
	iterations, err := gitClient.GetPullRequestIterations(ctx, git.GetPullRequestIterationsArgs{
		RepositoryId:  &repoName,
		PullRequestId: &prID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeFor(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to list iterations of pull request %d: %w", prID, err)
	}
	if iterations == nil {
		return 0, nil
	}
	return iterationIDMatchingSHA(*iterations, sha), nil
}

// createPullRequestStatus posts the commit status onto the given pull request iteration.
func (cs CommitStatus) createPullRequestStatus(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus, prID int, iterationID int) error {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	genre := promoterStatusGenre
	name := commitStatus.Spec.Name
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusCodeFor(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to create status on pull request %d: %w", prID, err)
	}
	if created == nil || created.Id == nil {
		return fmt.Errorf("pull request %d status response has no id", prID)
	}
	return nil
}

// iterationIDMatchingSHA returns the highest iteration ID whose source commit equals sha (case-insensitively), or
// 0 when none matches. Iterations without an ID or source commit are ignored.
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

// createCommitURL returns the Azure DevOps web URL of a commit. It always uses dev.azure.com.
func createCommitURL(repo *v1alpha1.GitRepository, org string, sha string) string {
	var project, name string
	if repo != nil && repo.Spec.AzureDevOps != nil {
		project = repo.Spec.AzureDevOps.Project
		name = repo.Spec.AzureDevOps.Name
	}
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/commit/%s", azureDevopsDomain, org, project, name, sha)
}
