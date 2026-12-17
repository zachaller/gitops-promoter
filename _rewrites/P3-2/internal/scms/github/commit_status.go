package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/go-github/v93/github"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatus implements scms.CommitStatusProvider for GitHub using the Checks API.
type CommitStatus struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// Check run status values.
const (
	checkRunStatusQueued     = "queued"
	checkRunStatusInProgress = "in_progress"
	checkRunStatusCompleted  = "completed"
)

// NewGithubCommitStatusProvider creates a CommitStatus provider authenticated as the App installation for org.
func NewGithubCommitStatusProvider(ctx context.Context, k8sClient client.Client, scmProvider promoterv1alpha1.GenericScmProvider, secret v1.Secret, org string) (*CommitStatus, error) {
	ghClient, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub client: %w", err)
	}
	return &CommitStatus{client: ghClient, k8sClient: k8sClient}, nil
}

// Set creates or updates the check run representing the commit status.
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	statusPhase := commitStatus.Status.Phase
	transitionFromCompleted := statusPhase != commitStatus.Spec.Phase &&
		(statusPhase == promoterv1alpha1.CommitPhaseSuccess || statusPhase == promoterv1alpha1.CommitPhaseFailure)

	if commitStatus.Status.Sha == commitStatus.Spec.Sha && commitStatus.Status.Id != "" && !transitionFromCompleted {
		return cs.updateCheckRun(ctx, commitStatus)
	}
	return cs.createCheckRun(ctx, commitStatus)
}

// getGitRepository resolves the GitRepository referenced by the commit status.
func (cs *CommitStatus) getGitRepository(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, client.ObjectKey{
		Namespace: commitStatus.Namespace,
		Name:      commitStatus.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo == nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", errors.New("GitRepository not found"))
	}
	return gitRepo, nil
}

// buildCheckRunOutput returns the check run output, or nil unless both name and description are set.
func buildCheckRunOutput(ctx context.Context, name, description string) *github.CheckRunOutput {
	if name == "" || description == "" {
		log.FromContext(ctx).V(4).Info("omitting check run output", "name", name, "hasDescription", description != "")
		return nil
	}
	return &github.CheckRunOutput{
		Title:   github.Ptr(name),
		Summary: github.Ptr(description),
	}
}

// buildDetailsURL returns a pointer to url, or nil when it is empty.
func buildDetailsURL(url string) *string {
	if url == "" {
		return nil
	}
	return github.Ptr(url)
}

// createCheckRun creates a new check run for the commit status.
func (cs *CommitStatus) createCheckRun(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	gitRepo, err := cs.getGitRepository(ctx, commitStatus)
	if err != nil {
		return nil, err
	}
	owner, repo := repoCoordinates(gitRepo)

	status := phaseToCheckRunStatus(commitStatus.Spec.Phase)
	opts := github.CreateCheckRunOptions{
		Name:       commitStatus.Spec.Name,
		HeadSHA:    commitStatus.Spec.Sha,
		DetailsURL: buildDetailsURL(commitStatus.Spec.Url),
		Status:     github.Ptr(status),
		Output:     buildCheckRunOutput(ctx, commitStatus.Spec.Name, commitStatus.Spec.Description),
	}
	now := github.Timestamp{Time: time.Now()}
	switch status {
	case checkRunStatusCompleted:
		opts.Conclusion = github.Ptr(string(commitStatus.Spec.Phase))
		opts.StartedAt = &now
		opts.CompletedAt = &now
	case checkRunStatusInProgress:
		opts.StartedAt = &now
	}

	start := time.Now()
	checkRun, resp, err := cs.client.Checks.CreateCheckRun(ctx, owner, repo, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to create check run: %w", err)
	}

	return cs.handleCheckRunResponse(ctx, metrics.SCMOperationCreate, start, commitStatus, gitRepo, checkRun, resp)
}

// updateCheckRun updates the existing check run, falling back to creating one when it does not exist.
func (cs *CommitStatus) updateCheckRun(ctx context.Context, commitStatus *promoterv1alpha1.CommitStatus) (*promoterv1alpha1.CommitStatus, error) {
	gitRepo, err := cs.getGitRepository(ctx, commitStatus)
	if err != nil {
		return nil, err
	}
	owner, repo := repoCoordinates(gitRepo)

	checkRunID, err := strconv.ParseInt(commitStatus.Status.Id, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse check run ID %q: %w", commitStatus.Status.Id, err)
	}

	status := phaseToCheckRunStatus(commitStatus.Spec.Phase)
	opts := github.UpdateCheckRunOptions{
		Name:       commitStatus.Spec.Name,
		DetailsURL: buildDetailsURL(commitStatus.Spec.Url),
		Status:     github.Ptr(status),
		Output:     buildCheckRunOutput(ctx, commitStatus.Spec.Name, commitStatus.Spec.Description),
	}
	if status == checkRunStatusCompleted {
		now := github.Timestamp{Time: time.Now()}
		opts.Conclusion = github.Ptr(string(commitStatus.Spec.Phase))
		opts.CompletedAt = &now
	}

	start := time.Now()
	checkRun, resp, err := cs.client.Checks.UpdateCheckRun(ctx, owner, repo, checkRunID, opts)
	if err != nil {
		var errResp *github.ErrorResponse
		if errors.As(err, &errResp) && errResp.Response != nil && errResp.Response.StatusCode == http.StatusNotFound {
			log.FromContext(ctx).Info("check run not found, creating a new one", "checkRunID", checkRunID)
			return cs.createCheckRun(ctx, commitStatus)
		}
		return nil, fmt.Errorf("failed to update check run: %w", err)
	}

	return cs.handleCheckRunResponse(ctx, metrics.SCMOperationUpdate, start, commitStatus, gitRepo, checkRun, resp)
}

// handleCheckRunResponse records metrics and copies the check run result into the commit status.
func (cs *CommitStatus) handleCheckRunResponse(ctx context.Context, operation metrics.SCMOperation, startTime time.Time, commitStatus *promoterv1alpha1.CommitStatus, gitRepo *promoterv1alpha1.GitRepository, checkRun *github.CheckRun, response *github.Response) (*promoterv1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	if response != nil && response.Response != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPICommitStatus, operation, response.StatusCode, time.Since(startTime), getRateLimitMetrics(response.Rate))
		logger.Info("github rate limit",
			"limit", response.Rate.Limit,
			"remaining", response.Rate.Remaining,
			"reset", response.Rate.Reset)
	}

	if checkRun != nil && checkRun.ID != nil {
		commitStatus.Status.Id = strconv.FormatInt(checkRun.GetID(), 10)
		commitStatus.Status.Phase = commitStatus.Spec.Phase
		commitStatus.Status.Sha = commitStatus.Spec.Sha
	}

	return commitStatus, nil
}

// phaseToCheckRunStatus maps a commit status phase to a check run status.
func phaseToCheckRunStatus(phase promoterv1alpha1.CommitStatusPhase) string {
	switch phase {
	case promoterv1alpha1.CommitPhaseSuccess, promoterv1alpha1.CommitPhaseFailure:
		return checkRunStatusCompleted
	case promoterv1alpha1.CommitPhasePending:
		return checkRunStatusInProgress
	default:
		return checkRunStatusQueued
	}
}
