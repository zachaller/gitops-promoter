package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// gitlabTransitionErrRe matches GitLab's refusal to apply a commit status transition and captures the current state.
var gitlabTransitionErrRe = regexp.MustCompile(`Cannot transition status via :\w+ from :(\w+)`)

// CommitStatus implements scms.CommitStatusProvider for GitLab.
type CommitStatus struct {
	client    *gitlab.Client
	k8sClient client.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// NewGitlabCommitStatusProvider creates a GitLab commit status provider.
func NewGitlabCommitStatusProvider(k8sClient client.Client, secret v1.Secret, domain string) (*CommitStatus, error) {
	gl, err := GetClient(secret, domain)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{client: gl, k8sClient: k8sClient}, nil
}

// Set creates or updates the commit status on GitLab.
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, client.ObjectKey{Namespace: commitStatus.Namespace, Name: commitStatus.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get repo: %w", err)
	}

	state := phaseToBuildState(commitStatus.Spec.Phase)
	opts := &gitlab.SetCommitStatusOptions{
		State:       state,
		TargetURL:   gitlab.Ptr(commitStatus.Spec.Url),
		Name:        gitlab.Ptr(commitStatus.Spec.Name),
		Description: gitlab.Ptr(commitStatus.Spec.Description),
	}

	start := time.Now()
	status, resp, err := cs.client.Commits.SetCommitStatus(repo.Spec.GitLab.ProjectID, commitStatus.Spec.Sha, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, repo.Spec.ScmProviderRef.Name, resp)
	}
	if err != nil {
		if isAlreadyInDesiredState(resp, err, commitStatus.Spec.Phase) {
			logger.V(4).Info("gitlab commit status already in desired state", "sha", commitStatus.Spec.Sha, "state", state)
			commitStatus.Status.Phase = commitStatus.Spec.Phase
			commitStatus.Status.Sha = commitStatus.Spec.Sha
			return commitStatus, nil
		}
		return nil, fmt.Errorf("failed to create status: %w", err)
	}

	if status != nil {
		commitStatus.Status.Id = strconv.FormatInt(status.ID, 10)
		commitStatus.Status.Phase = buildStateToPhase(gitlab.BuildStateValue(status.Status))
	}
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	return commitStatus, nil
}

// isAlreadyInDesiredState reports whether GitLab refused the status because the commit status is already in the
// requested state (GitLab does not allow re-posting the current state, e.g. a repeated pending).
func isAlreadyInDesiredState(resp *gitlab.Response, err error, phase v1alpha1.CommitStatusPhase) bool {
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadRequest {
		return false
	}
	match := gitlabTransitionErrRe.FindStringSubmatch(err.Error())
	if match == nil {
		return false
	}
	return match[1] == string(phaseToBuildState(phase))
}

// phaseToBuildState maps a CommitStatus phase to the GitLab commit status state.
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) gitlab.BuildStateValue {
	switch phase {
	case v1alpha1.CommitPhaseSuccess:
		return gitlab.Success
	case v1alpha1.CommitPhasePending:
		return gitlab.Pending
	default:
		return gitlab.Failed
	}
}

// buildStateToPhase maps a GitLab commit status state to a CommitStatus phase.
func buildStateToPhase(buildState gitlab.BuildStateValue) v1alpha1.CommitStatusPhase {
	switch buildState {
	case gitlab.Success:
		return v1alpha1.CommitPhaseSuccess
	case gitlab.Pending:
		return v1alpha1.CommitPhasePending
	default:
		return v1alpha1.CommitPhaseFailure
	}
}
