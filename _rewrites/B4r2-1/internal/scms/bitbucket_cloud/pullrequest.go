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

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket Cloud.
type PullRequest struct {
	client    *bitbucket.Client
	k8sClient client.Client
	domain    string
}

var _ scms.PullRequestProvider = &PullRequest{}

// Bitbucket Cloud pull request states.
const (
	prStateMerged     = "MERGED"
	prStateDeclined   = "DECLINED"
	prStateSuperseded = "SUPERSEDED"
)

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

// getRepo resolves the GitRepository a pull request refers to. errPrefix wraps the lookup error.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest, errPrefix string) (*v1alpha1.GitRepository, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", errPrefix, err)
	}
	if repo.Spec.BitbucketCloud == nil {
		return nil, fmt.Errorf("GitRepository %q does not have BitbucketCloud configuration", repo.Name)
	}
	return repo, nil
}

// Create opens a pull request from head into base and returns its ID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, desc string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj, "failed to get GitRepository")
	if err != nil {
		return "", err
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
	response, err := pr.client.Repositories.PullRequests.Create(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, parseErrorStatusCode(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return "", wrapSDKError("failed to create pull request", err)
	}

	responseMap, ok := response.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected response type from Bitbucket API: %T", response)
	}
	rawID, ok := responseMap["id"]
	if !ok {
		return "", errors.New("pull request ID not found in Bitbucket API response")
	}
	id, ok := rawID.(float64)
	if !ok {
		return "", fmt.Errorf("pull request ID has unexpected type: %T (expected float64)", rawID)
	}

	prID := strconv.FormatInt(int64(id), 10)
	logger.V(4).Info("Created Bitbucket Cloud pull request", "id", prID)
	return prID, nil
}

// Update changes the title and description of a pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj, "failed to get repo")
	if err != nil {
		return err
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
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return wrapSDKError("failed to update pull request", err)
	}
	return nil
}

// Close declines a pull request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj, "failed to get repo")
	if err != nil {
		return err
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:       prObj.Status.ID,
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
	}).WithContext(ctx)

	start := time.Now()
	_, err = pr.client.Repositories.PullRequests.Decline(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return wrapSDKError("failed to close pull request", err)
	}
	return nil
}

// Merge merges a pull request. Bitbucket Cloud has no head SHA guard, so none is sent.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj, "failed to get repo")
	if err != nil {
		return scms.MergeResult{}, err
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
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		// A 202 Accepted with an empty body (asynchronous merge) surfaces as a JSON decode error; the
		// controller retries.
		return scms.MergeResult{}, wrapSDKError("failed to merge request", err)
	}

	hash := mergeCommitHash(result)
	if hash == "" {
		return scms.MergeResult{}, nil
	}
	fullHash, err := pr.resolveCommitHash(ctx, repo, hash)
	if err != nil {
		logger.Error(err, "failed to resolve the merge commit hash", "hash", hash)
		return scms.MergeResult{}, nil
	}
	return scms.MergeResult{CommitSHA: fullHash}, nil
}

// FindOpen looks for an open pull request from the source branch into the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest, "failed to get repo")
	if err != nil {
		return scms.FindOpenResult{}, err
	}

	query := fmt.Sprintf("source.branch.name=%s AND destination.branch.name=%s AND state=\"OPEN\"",
		strconv.Quote(pullRequest.Spec.SourceBranch), strconv.Quote(pullRequest.Spec.TargetBranch))
	opts := (&bitbucket.PullRequestsOptions{
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
		Query:    query,
	}).WithContext(ctx)

	start := time.Now()
	response, err := pr.client.Repositories.PullRequests.Gets(opts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, parseErrorStatusCode(err, http.StatusOK), time.Since(start), nil)
	if err != nil {
		return scms.FindOpenResult{}, wrapSDKError("failed to list pull requests", err)
	}

	responseMap, ok := response.(map[string]any)
	if !ok {
		return scms.FindOpenResult{}, fmt.Errorf("unexpected response type from Bitbucket API: %T", response)
	}
	values, ok := responseMap["values"].([]any)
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

// Get fetches a pull request by its ID and reports its state.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest, "failed to get repo")
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	opts := (&bitbucket.PullRequestsOptions{
		ID:       pullRequest.Status.ID,
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
	}).WithContext(ctx)

	start := time.Now()
	response, err := pr.client.Repositories.PullRequests.Get(opts)
	statusCode := parseErrorStatusCode(err, http.StatusOK)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
	if err != nil {
		if statusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, wrapSDKError("failed to get pull request", err)
	}

	result := scms.GetPullRequestResult{Found: true}
	state := ""
	if responseMap, ok := response.(map[string]any); ok {
		state, _ = responseMap["state"].(string)
	}
	switch state {
	case prStateMerged:
		result.State = v1alpha1.PullRequestMerged
		if hash := mergeCommitHash(response); hash != "" {
			fullHash, err := pr.resolveCommitHash(ctx, repo, hash)
			if err != nil {
				return scms.GetPullRequestResult{}, fmt.Errorf("failed to resolve merge commit hash %q: %w", hash, err)
			}
			result.MergedTargetSHA = fullHash
		}
	case prStateDeclined, prStateSuperseded:
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// resolveCommitHash expands an abbreviated commit hash (Bitbucket reports 12-character merge hashes) to the
// full hash. A full hash is returned as is without an API call.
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
	response, err := pr.client.Repositories.Commits.GetCommit(opts)
	statusCode := parseErrorStatusCode(err, http.StatusOK)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusCode, time.Since(start), nil)
	if err != nil {
		if statusCode == http.StatusNotFound {
			return "", fmt.Errorf("commit %q not found", hash)
		}
		return "", wrapSDKError("failed to get commit", err)
	}

	responseMap, ok := response.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected response type from Bitbucket commit API: %T", response)
	}
	fullHash, _ := responseMap["hash"].(string)
	if !isFullGitCommitHash(fullHash) {
		return "", fmt.Errorf("commit lookup returned non-full hash %q", fullHash)
	}
	return fullHash, nil
}

// GetUrl returns the web URL of a pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj, "failed to get repo")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/%s/%s/pull-requests/%s", webBaseURL(pr.domain), repo.Spec.BitbucketCloud.Owner, repo.Spec.BitbucketCloud.Name, prObj.Status.ID), nil
}

// AddLabels always fails: Bitbucket Cloud has no pull request labels.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}

// RemoveLabels always fails: Bitbucket Cloud has no pull request labels.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket cloud does not support pull request labels")
}
