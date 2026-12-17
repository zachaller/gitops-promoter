package bitbucket_cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/ktrysmt/go-bitbucket"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	prStateMerged     = "MERGED"
	prStateDeclined   = "DECLINED"
	prStateSuperseded = "SUPERSEDED"
)

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket Cloud.
type PullRequest struct {
	client    *bitbucket.Client
	k8sClient client.Client
	domain    string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewBitbucketCloudPullRequestProvider creates a new instance of PullRequest for Bitbucket Cloud.
func NewBitbucketCloudPullRequestProvider(k8sClient client.Client, secret v1.Secret, domain string) (*PullRequest, error) {
	bbClient, err := GetClient(secret, domain)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		client:    bbClient,
		k8sClient: k8sClient,
		domain:    domain,
	}, nil
}

// getRepo looks up the GitRepository the pull request refers to.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // callers wrap with their own prefix
	}
	if repo.Spec.BitbucketCloud == nil {
		return nil, fmt.Errorf("GitRepository %q does not have BitbucketCloud configuration", repo.Name)
	}
	return repo, nil
}

// Create opens a pull request from head into base and returns its ID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, desc string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	opts := (&bitbucket.PullRequestsOptions{
		Owner:             repo.Spec.BitbucketCloud.Owner,
		RepoSlug:          repo.Spec.BitbucketCloud.Name,
		Title:             title,
		Description:       desc,
		SourceBranch:      head,
		DestinationBranch: base,
		CloseSourceBranch: false,
	}).WithContext(ctx)

	start := time.Now()
	result, err := pr.client.Repositories.PullRequests.Create(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate,
		parseErrorStatusCode(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", sdkError(err))
	}

	response, ok := result.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected response type from Bitbucket API: %T", result)
	}
	rawID, ok := response["id"]
	if !ok {
		return "", errors.New("pull request ID not found in Bitbucket API response")
	}
	id, ok := rawID.(float64)
	if !ok {
		return "", fmt.Errorf("pull request ID has unexpected type: %T (expected float64)", rawID)
	}
	prID := strconv.FormatInt(int64(id), 10)
	logger.V(4).Info("bitbucket cloud pull request created", "id", prID)
	return prID, nil
}

// Update changes the title and description of the pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:          prObj.Status.ID,
		Owner:       repo.Spec.BitbucketCloud.Owner,
		RepoSlug:    repo.Spec.BitbucketCloud.Name,
		Title:       title,
		Description: description,
	}).WithContext(ctx)

	start := time.Now()
	_, err = pr.client.Repositories.PullRequests.Update(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate,
		parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", sdkError(err))
	}
	return nil
}

// Close declines the pull request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:       prObj.Status.ID,
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
	}).WithContext(ctx)

	start := time.Now()
	_, err = pr.client.Repositories.PullRequests.Decline(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose,
		parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to close pull request: %w", sdkError(err))
	}
	return nil
}

// Merge merges the pull request with the configured commit message. Bitbucket Cloud has no expected head SHA guard.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:                prObj.Status.ID,
		Owner:             repo.Spec.BitbucketCloud.Owner,
		RepoSlug:          repo.Spec.BitbucketCloud.Name,
		Message:           prObj.Spec.Commit.Message,
		CloseSourceBranch: false,
	}).WithContext(ctx)

	start := time.Now()
	result, err := pr.client.Repositories.PullRequests.Merge(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge,
		parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to merge request: %w", sdkError(err))
	}

	hash := mergeCommitHash(result)
	if hash == "" {
		return scms.MergeResult{}, nil
	}
	fullHash, err := pr.resolveCommitHash(ctx, repo, hash)
	if err != nil {
		logger.Error(err, "failed to resolve Bitbucket Cloud merge commit hash", "hash", hash, "id", prObj.Status.ID)
		return scms.MergeResult{}, nil
	}
	return scms.MergeResult{CommitSHA: fullHash}, nil
}

// FindOpen looks for an open pull request from the source branch into the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	query := fmt.Sprintf("source.branch.name=%s AND destination.branch.name=%s AND state=\"OPEN\"",
		strconv.Quote(pullRequest.Spec.SourceBranch), strconv.Quote(pullRequest.Spec.TargetBranch))
	opts := (&bitbucket.PullRequestsOptions{
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
		Query:    query,
	}).WithContext(ctx)

	start := time.Now()
	result, err := pr.client.Repositories.PullRequests.Gets(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList,
		parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", sdkError(err))
	}

	response, ok := result.(map[string]any)
	if !ok {
		return scms.FindOpenResult{}, fmt.Errorf("unexpected response type from Bitbucket API: %T", result)
	}
	values, ok := response["values"].([]any)
	if !ok || len(values) == 0 {
		return scms.FindOpenResult{}, nil
	}

	first, ok := values[0].(map[string]any)
	if !ok {
		return scms.FindOpenResult{}, errors.New("unexpected PR format in response")
	}
	rawID, ok := first["id"]
	if !ok {
		return scms.FindOpenResult{}, errors.New("PR ID not found in response")
	}
	id, ok := rawID.(float64)
	if !ok {
		return scms.FindOpenResult{}, fmt.Errorf("PR ID has unexpected type: %T", rawID)
	}
	rawCreatedOn, ok := first["created_on"]
	if !ok {
		return scms.FindOpenResult{}, errors.New("created_on not found in response")
	}
	createdOn, ok := rawCreatedOn.(string)
	if !ok {
		return scms.FindOpenResult{}, fmt.Errorf("created_on has unexpected type: %T", rawCreatedOn)
	}
	creationTime, err := time.Parse(time.RFC3339, createdOn)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to parse created_on timestamp: %w", err)
	}

	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.FormatInt(int64(id), 10),
		CreationTime:   creationTime,
		LabelsReported: false,
	}, nil
}

// Get fetches the pull request by its ID and reports its state.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:       pullRequest.Status.ID,
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
	}).WithContext(ctx)

	start := time.Now()
	result, err := pr.client.Repositories.PullRequests.Get(opts)
	statusCode := parseErrorStatusCode(err, http.StatusOK)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
	if err != nil {
		if statusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", sdkError(err))
	}

	res := scms.GetPullRequestResult{Found: true}
	state := ""
	if response, ok := result.(map[string]any); ok {
		state, _ = response["state"].(string)
	}
	switch state {
	case prStateMerged:
		res.State = v1alpha1.PullRequestMerged
		if hash := mergeCommitHash(result); hash != "" {
			fullHash, err := pr.resolveCommitHash(ctx, repo, hash)
			if err != nil {
				return scms.GetPullRequestResult{}, fmt.Errorf("failed to resolve merge commit hash %q: %w", hash, err)
			}
			res.MergedTargetSHA = fullHash
		}
	case prStateDeclined, prStateSuperseded:
		res.State = v1alpha1.PullRequestClosed
	default:
		res.State = v1alpha1.PullRequestOpen
	}
	return res, nil
}

// resolveCommitHash expands a possibly abbreviated commit hash to the full hash.
func (pr *PullRequest) resolveCommitHash(ctx context.Context, repo *v1alpha1.GitRepository, hash string) (string, error) {
	if isFullGitCommitHash(hash) {
		return hash, nil
	}

	opts := (&bitbucket.CommitsOptions{
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
		Revision: hash,
	}).WithContext(ctx)

	start := time.Now()
	result, err := pr.client.Repositories.Commits.GetCommit(opts)
	statusCode := parseErrorStatusCode(err, http.StatusOK)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
	if err != nil {
		if statusCode == http.StatusNotFound {
			return "", fmt.Errorf("commit %q not found", hash)
		}
		return "", fmt.Errorf("failed to get commit: %w", sdkError(err))
	}

	response, ok := result.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected response type from Bitbucket commit API: %T", result)
	}
	fullHash, _ := response["hash"].(string)
	if !isFullGitCommitHash(fullHash) {
		return "", fmt.Errorf("commit lookup returned non-full hash %q", fullHash)
	}
	return fullHash, nil
}

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get repo: %w", err)
	}
	return fmt.Sprintf("%s/%s/%s/pull-requests/%s", webBaseURL(pr.domain),
		repo.Spec.BitbucketCloud.Owner, repo.Spec.BitbucketCloud.Name, prObj.Status.ID), nil
}

// AddLabels is not supported by Bitbucket Cloud.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}

// RemoveLabels is not supported by Bitbucket Cloud.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}
