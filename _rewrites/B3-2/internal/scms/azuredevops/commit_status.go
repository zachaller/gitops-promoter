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

// pullRequestStatusTimeout bounds the best-effort mirroring of a commit status onto pull requests.
const pullRequestStatusTimeout = 30 * time.Second

// promoterStatusGenre is the genre of every status the promoter creates.
const promoterStatusGenre = "promoter"

// azdoGitClient is the subset of the Azure DevOps git client used to set statuses.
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
// the active pull requests whose latest iteration matches that SHA.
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

	scmProvider, err := utils.GetScmProviderFromGitRepository(ctx, cs.k8sClient, cs.settingsMgr, gitRepo, commitStatus)
	if err != nil {
		return nil, fmt.Errorf("failed to get SCM provider: %w", err)
	}

	gitClient, err := git.NewClient(ctx, cs.client)
	if err != nil {
		return nil, fmt.Errorf("failed to create Git client: %w", err)
	}

	if commitStatus.Spec.Url == "" {
		commitStatus.Spec.Url = createCommitURL(gitRepo, azureDevOpsOrganization(scmProvider), commitStatus.Spec.Sha)
	}

	state := mapPhaseToAzureDevOpsState(commitStatus.Spec.Phase)
	genre := promoterStatusGenre
	name := commitStatus.Spec.Name
	description := commitStatus.Spec.Description
	targetURL := commitStatus.Spec.Url
	sha := commitStatus.Spec.Sha
	project, repoName := repoCoordinates(gitRepo)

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

	if created != nil {
		if created.Id != nil {
			commitStatus.Status.Id = strconv.Itoa(*created.Id)
		}
		var createdState git.GitStatusState
		if created.State != nil {
			createdState = *created.State
		}
		commitStatus.Status.Phase = mapAzureDevOpsStateToPhase(createdState)
	}
	commitStatus.Status.Sha = commitStatus.Spec.Sha

	prCtx, cancel := context.WithTimeout(ctx, pullRequestStatusTimeout)
	defer cancel()
	cs.setPullRequestStatusBestEffort(prCtx, gitClient, gitRepo, commitStatus)

	return commitStatus, nil
}

// setPullRequestStatusBestEffort mirrors the commit status onto every active pull request with an iteration whose
// source commit is the status SHA. Azure DevOps status policies only read pull request statuses. All failures are
// logged and ignored.
func (cs CommitStatus) setPullRequestStatusBestEffort(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus) {
	logger := log.FromContext(ctx)
	if gitClient == nil || gitRepo == nil || gitRepo.Spec.AzureDevOps == nil || commitStatus == nil {
		return
	}

	prIDs, err := cs.openPullRequestIDs(ctx, gitClient, gitRepo)
	if err != nil {
		logger.Error(err, "failed to list active pull requests for pull request status; skipping")
		return
	}

	for _, prID := range prIDs {
		iterationID, err := cs.iterationIDForSHA(ctx, gitClient, gitRepo, prID, commitStatus.Spec.Sha)
		if err != nil {
			logger.Error(err, "failed to list pull request iterations for pull request status; skipping", "pullRequestId", prID)
			continue
		}
		if iterationID == 0 {
			continue
		}
		if err := cs.createPullRequestStatus(ctx, gitClient, gitRepo, commitStatus, prID, iterationID); err != nil {
			logger.Error(err, "failed to create pull request status; ignoring", "pullRequestId", prID, "iterationId", iterationID)
		}
	}
}

// openPullRequestIDs returns the IDs of the repository's active pull requests, in list order.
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

// iterationIDForSHA returns the highest iteration ID of the pull request whose source commit is sha, or 0 when none
// matches.
func (cs CommitStatus) iterationIDForSHA(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, prID int, sha string) (int, error) {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	pullRequestID := prID

	start := time.Now()
	iterations, err := gitClient.GetPullRequestIterations(ctx, git.GetPullRequestIterationsArgs{
		RepositoryId:  &repoName,
		PullRequestId: &pullRequestID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusCodeFor(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return 0, fmt.Errorf("failed to list pull request iterations: %w", err)
	}
	if iterations == nil {
		return 0, nil
	}
	return iterationIDMatchingSHA(*iterations, sha), nil
}

// createPullRequestStatus creates the pull request status for the given iteration.
func (cs CommitStatus) createPullRequestStatus(ctx context.Context, gitClient azdoGitClient, gitRepo *v1alpha1.GitRepository, commitStatus *v1alpha1.CommitStatus, prID int, iterationID int) error {
	repoName := gitRepo.Spec.AzureDevOps.Name
	project := gitRepo.Spec.AzureDevOps.Project
	pullRequestID := prID
	iteration := iterationID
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
			IterationId: &iteration,
		},
		RepositoryId:  &repoName,
		PullRequestId: &pullRequestID,
		Project:       &project,
	})
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusCodeFor(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to create pull request status: %w", err)
	}
	if created == nil || created.Id == nil {
		return fmt.Errorf("pull request status response for pull request %d has no id", prID)
	}
	return nil
}

// iterationIDMatchingSHA returns the highest ID among iterations whose source commit equals sha (case-insensitive),
// or 0 when none matches. Iterations without an ID or source commit are ignored.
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

// statusCodeFor returns the HTTP status code to record for an SDK call: the code carried by the error when known,
// 500 for any other error, and success otherwise.
func statusCodeFor(err error, success int) int {
	if err == nil {
		return success
	}
	if code, ok := azureDevOpsHTTPStatusCode(err); ok {
		return code
	}
	return http.StatusInternalServerError
}

// mapPhaseToAzureDevOpsState maps a promoter commit status phase to an Azure DevOps status state.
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

// mapAzureDevOpsStateToPhase maps an Azure DevOps status state to a promoter commit status phase.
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

// repoCoordinates returns the Azure DevOps project and repository name of the GitRepository, or empty strings when it
// has no Azure DevOps configuration.
func repoCoordinates(repo *v1alpha1.GitRepository) (project, name string) {
	if repo == nil || repo.Spec.AzureDevOps == nil {
		return "", ""
	}
	return repo.Spec.AzureDevOps.Project, repo.Spec.AzureDevOps.Name
}

// createCommitURL returns the web URL of a commit on Azure DevOps Services.
func createCommitURL(repo *v1alpha1.GitRepository, org string, sha string) string {
	project, name := repoCoordinates(repo)
	return fmt.Sprintf("https://%s/%s/%s/_git/%s/commit/%s", azureDevopsDomain, org, project, name, sha)
}
