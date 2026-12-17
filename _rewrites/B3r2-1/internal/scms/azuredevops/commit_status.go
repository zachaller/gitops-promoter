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

// statusGenre is the genre of every status the promoter writes.
const statusGenre = "promoter"

// azdoGitClient is the subset of git.Client used for statuses. The client returned by git.NewClient satisfies
// it; tests implement it with a fake.
type azdoGitClient interface {
	CreateCommitStatus(context.Context, git.CreateCommitStatusArgs) (*git.GitStatus, error)
	CreatePullRequestStatus(context.Context, git.CreatePullRequestStatusArgs) (*git.GitPullRequestStatus, error)
	GetPullRequests(context.Context, git.GetPullRequestsArgs) (*[]git.GitPullRequest, error)
	GetPullRequestIterations(context.Context, git.GetPullRequestIterationsArgs) (*[]git.GitPullRequestIteration, error)
}

// CommitStatus implements scms.CommitStatusProvider for Azure DevOps.
type CommitStatus struct {
	client      *azuredevops.Connection
	k8sClient   client.Client
	settingsMgr *settings.Manager
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewAzureDevopsCommitStatusProvider creates a CommitStatus provider for Azure DevOps.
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

// Set creates a commit status on Azure DevOps and mirrors it, best effort, onto the open pull request whose
// iteration source commit is the status SHA.
func (cs CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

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

	if commitStatus.Spec.Url == "" {
		var org string
		if scmProvider.GetSpec().AzureDevOps != nil {
			org = scmProvider.GetSpec().AzureDevOps.Organization
		}
		commitStatus.Spec.Url = createCommitURL(gitRepo, org, commitStatus.Spec.Sha)
	}

	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	name := commitStatus.Spec.Name
	genre := statusGenre
	description := commitStatus.Spec.Description
	targetURL := commitStatus.Spec.Url
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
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

	logger.V(4).Info("Created Azure DevOps commit status", "id", *created.Id, "state", *created.State, "context", *created.Context)

	commitStatus.Status.Id = strconv.Itoa(*created.Id)
	commitStatus.Status.Phase = mapAzureDevOpsStateToPhase(*created.State)
	commitStatus.Status.Sha = commitStatus.Spec.Sha

	prCtx, cancel := context.WithTimeout(ctx, pullRequestStatusTimeout)
	defer cancel()
	cs.setPullRequestStatusBestEffort(prCtx, gitClient, gitRepo, commitStatus)

	return commitStatus, nil
}

// setPullRequestStatusBestEffort mirrors the commit status onto every active pull request with an iteration whose
// source commit is the status SHA, because Azure DevOps status policies only read pull request statuses. Failures
// are logged and otherwise ignored.
func (cs CommitStatus) setPullRequestStatusBestEffort(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus) {
	logger := log.FromContext(ctx)
	if gitClient == nil || gitRepo == nil || commitStatus == nil || gitRepo.Spec.AzureDevOps == nil {
		return
	}

	prIDs, err := cs.openPullRequestIDs(ctx, gitClient, gitRepo)
	if err != nil {
		logger.Error(err, "failed to list active pull requests for pull request status, skipping")
		return
	}

	for _, prID := range prIDs {
		iterationID, err := cs.iterationIDForSHA(ctx, gitClient, gitRepo, prID, commitStatus.Spec.Sha)
		if err != nil {
			logger.Error(err, "failed to get pull request iterations for pull request status, skipping", "pullRequestId", prID)
			continue
		}
		if iterationID == 0 {
			continue
		}
		if err := cs.createPullRequestStatus(ctx, gitClient, gitRepo, commitStatus, prID, iterationID); err != nil {
			logger.Error(err, "failed to create pull request status", "pullRequestId", prID, "iterationId", iterationID)
			continue
		}
		logger.V(4).Info("Created Azure DevOps pull request status", "pullRequestId", prID, "iterationId", iterationID)
	}
}

// openPullRequestIDs returns the IDs of the active pull requests of the repository, in list order.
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
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList,
		statusCodeFor(err, http.StatusOK, http.StatusInternalServerError), time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to list active pull requests: %w", err)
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

// iterationIDForSHA returns the highest iteration of the pull request whose source commit is sha, or 0 when none is.
func (cs CommitStatus) iterationIDForSHA(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, prID int, sha string) (int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	id := prID

	start := time.Now()
	iterations, err := gitClient.GetPullRequestIterations(ctx, git.GetPullRequestIterationsArgs{
		RepositoryId:  &repoName,
		PullRequestId: &id,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList,
		statusCodeFor(err, http.StatusOK, http.StatusInternalServerError), time.Since(start), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to get iterations of pull request %d: %w", prID, err)
	}
	if iterations == nil {
		return 0, nil
	}
	return iterationIDMatchingSHA(*iterations, sha), nil
}

// createPullRequestStatus creates the commit status as a status of the given pull request iteration.
func (cs CommitStatus) createPullRequestStatus(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus, prID int, iterationID int) error {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	id := prID
	iteration := iterationID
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
			IterationId: &iteration,
		},
		RepositoryId:  &repoName,
		PullRequestId: &id,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate,
		statusCodeFor(err, http.StatusCreated, http.StatusInternalServerError), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to create status on pull request %d: %w", prID, err)
	}
	if created == nil || created.Id == nil {
		return fmt.Errorf("creating a status on pull request %d returned no status id", prID)
	}
	return nil
}

// iterationIDMatchingSHA returns the highest iteration id whose source commit equals sha (case-insensitively), or
// 0 when none does. Iterations without an id or a source commit are ignored.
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
