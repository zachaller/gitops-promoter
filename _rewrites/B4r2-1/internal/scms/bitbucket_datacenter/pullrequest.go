package bitbucket_datacenter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket DataCenter.
type PullRequest struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// maxPages bounds the pages read from paginated list endpoints.
const maxPages = 10

// pageLimit is the page size requested from paginated list endpoints.
const pageLimit = 50

// mergeStrategyNoFastForward always creates a merge commit.
const mergeStrategyNoFastForward = "no-ff"

// Bitbucket DataCenter pull request states and activity actions.
const (
	prStateOpen       = "OPEN"
	prStateMerged     = "MERGED"
	prStateDeclined   = "DECLINED"
	prStateSuperseded = "SUPERSEDED"
	activityMerged    = "MERGED"
)

// Request shapes.

type pullRequestRefProject struct {
	Key string `json:"key"`
}

type pullRequestRefRepository struct {
	Project pullRequestRefProject `json:"project"`
	Slug    string                `json:"slug"`
}

type pullRequestRef struct {
	Repository pullRequestRefRepository `json:"repository"`
	ID         string                   `json:"id"` // "refs/heads/<branch>"
}

type pullRequestPayload struct {
	Version     *int           `json:"version,omitempty"` // nil on create, current version on update
	FromRef     pullRequestRef `json:"fromRef"`
	ToRef       pullRequestRef `json:"toRef"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Reviewers   []any          `json:"reviewers"` // always [] (not null)
	ID          int            `json:"id,omitempty"`
}

type mergeRequest struct {
	StrategyID string `json:"strategyId"`
	Message    string `json:"message,omitempty"`
}

// newPullRequestRef returns a branch ref of the repository.
func newPullRequestRef(branch, projectKey, repoSlug string) pullRequestRef {
	return pullRequestRef{
		ID: "refs/heads/" + branch,
		Repository: pullRequestRefRepository{
			Slug:    repoSlug,
			Project: pullRequestRefProject{Key: projectKey},
		},
	}
}

// Response shapes.

type prResponseRef struct {
	Repository   pullRequestRefRepository `json:"repository"`
	DisplayID    string                   `json:"displayId"`
	LatestCommit string                   `json:"latestCommit"`
}

type prResponseLinks struct {
	Self []prResponseSelfLink `json:"self"`
}

type prResponseSelfLink struct {
	Href string `json:"href"`
}

type prResponse struct {
	Properties  prResponseProps `json:"properties"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	State       string          `json:"state"`
	FromRef     prResponseRef   `json:"fromRef"`
	ToRef       prResponseRef   `json:"toRef"`
	Links       prResponseLinks `json:"links"`
	CreatedDate int64           `json:"createdDate"` // ms since epoch
	ClosedDate  int64           `json:"closedDate"`  // ms since epoch
	ID          int             `json:"id"`
	Version     int             `json:"version"`
}

type prResponseProps struct {
	MergeCommit *prResponseMergeCommit `json:"mergeCommit,omitempty"`
}

type prResponseMergeCommit struct {
	ID string `json:"id"`
}

type prListResponse struct {
	Values        []prResponse `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

type prActivitiesResponse struct {
	Values        []prActivity `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

type prActivity struct {
	Commit *prResponseMergeCommit `json:"commit,omitempty"`
	Action string                 `json:"action"`
}

// NewBitbucketDataCenterPullRequestProvider creates a new instance of PullRequest for Bitbucket DataCenter.
func NewBitbucketDataCenterPullRequestProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*PullRequest, error) {
	client, err := clientForScmProvider(scmProvider, secret)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// prPath returns the path of the repository's pull requests resource.
func prPath(projectKey, repoSlug string) string {
	return fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests", url.PathEscape(projectKey), url.PathEscape(repoSlug))
}

// getRepo resolves the GitRepository a pull request refers to.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if repo.Spec.BitbucketDataCenter == nil {
		return nil, fmt.Errorf("GitRepository %q does not have BitbucketDataCenter configuration", repo.Name)
	}
	return repo, nil
}

// getRepoAndID resolves the GitRepository, then parses the pull request ID.
func (pr *PullRequest) getRepoAndID(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, int, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return nil, 0, err
	}
	prID, err := strconv.Atoi(prObj.Status.ID)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}
	return repo, prID, nil
}

// getPR fetches one pull request. The status code is returned in all cases.
func (pr *PullRequest) getPR(ctx context.Context, projectKey, repoSlug string, prID int) (int, *prResponse, error) {
	status, body, err := pr.client.do(ctx, http.MethodGet, fmt.Sprintf("%s/%d", prPath(projectKey, repoSlug), prID), nil)
	if err != nil {
		return status, nil, fmt.Errorf("failed to get pull request: %w", err)
	}
	if status != http.StatusOK {
		return status, nil, fmt.Errorf("unexpected status code %d when getting pull request: %s", status, string(body))
	}
	var current prResponse
	if err := json.Unmarshal(body, &current); err != nil {
		return status, nil, fmt.Errorf("failed to parse pull request response: %w", err)
	}
	return status, &current, nil
}

// getPRRecorded calls getPR and records it in the SCM call metrics as a get.
func (pr *PullRequest) getPRRecorded(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (int, *prResponse, error) {
	start := time.Now()
	status, current, err := pr.getPR(ctx, repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name, prID)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusForMetrics(status), time.Since(start), nil)
	return status, current, err
}

// Create opens a pull request from head into base and returns its ID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	payload := pullRequestPayload{
		Title:       title,
		Description: description,
		FromRef:     newPullRequestRef(head, projectKey, repoSlug),
		ToRef:       newPullRequestRef(base, projectKey, repoSlug),
		Reviewers:   []any{},
	}

	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, prPath(projectKey, repoSlug), payload)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return "", fmt.Errorf("failed to create pull request: %w", err)
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("unexpected status code %d when creating pull request: %s", status, string(body))
	}

	var created prResponse
	if err := json.Unmarshal(body, &created); err != nil {
		return "", fmt.Errorf("failed to parse create pull request response: %w", err)
	}
	id := strconv.Itoa(created.ID)
	logger.V(4).Info("Created Bitbucket DataCenter pull request", "id", id)
	return id, nil
}

// Update changes the title and description of a pull request, using its current version.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, prID, err := pr.getRepoAndID(ctx, prObj)
	if err != nil {
		return err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	_, current, err := pr.getPRRecorded(ctx, repo, prID)
	if err != nil {
		return fmt.Errorf("failed to get pull request %d for update: %w", prID, err)
	}

	version := current.Version
	payload := pullRequestPayload{
		ID:          prID,
		Version:     &version,
		Title:       title,
		Description: description,
		FromRef:     newPullRequestRef(current.FromRef.DisplayID, projectKey, repoSlug),
		ToRef:       newPullRequestRef(current.ToRef.DisplayID, projectKey, repoSlug),
		Reviewers:   []any{},
	}

	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPut, fmt.Sprintf("%s/%d", prPath(projectKey, repoSlug), prID), payload)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when updating pull request: %s", status, string(body))
	}
	return nil
}

// Close declines a pull request at its current version.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, prID, err := pr.getRepoAndID(ctx, prObj)
	if err != nil {
		return err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	_, current, err := pr.getPRRecorded(ctx, repo, prID)
	if err != nil {
		return fmt.Errorf("failed to get pull request %d before declining: %w", prID, err)
	}

	path := fmt.Sprintf("%s/%d/decline?version=%d", prPath(projectKey, repoSlug), prID, current.Version)
	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, path, nil)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to decline pull request: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when declining pull request: %s", status, string(body))
	}
	return nil
}

// Merge merges a pull request with the no-ff strategy, refusing when its source branch head is not the
// expected merge SHA.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, prID, err := pr.getRepoAndID(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	_, current, err := pr.getPRRecorded(ctx, repo, prID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get pull request %d before merging: %w", prID, err)
	}

	// Bitbucket DataCenter's merge endpoint has no expected-head guard, so check it here.
	if !strings.EqualFold(current.FromRef.LatestCommit, prObj.Spec.MergeSha) {
		return scms.MergeResult{}, fmt.Errorf("source branch head %q of pull request %d does not match the expected merge SHA %q",
			current.FromRef.LatestCommit, prID, prObj.Spec.MergeSha)
	}

	path := fmt.Sprintf("%s/%d/merge?version=%d", prPath(projectKey, repoSlug), prID, current.Version)
	body := mergeRequest{
		StrategyID: mergeStrategyNoFastForward,
		Message:    prObj.Spec.Commit.Message,
	}

	start := time.Now()
	status, respBody, err := pr.client.do(ctx, http.MethodPost, path, body)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to send the merge request: %w", err)
	}
	if status != http.StatusOK {
		return scms.MergeResult{}, fmt.Errorf("unexpected status code %d when merging pull request: %s", status, string(respBody))
	}

	var merged prResponse
	if err := json.Unmarshal(respBody, &merged); err != nil {
		logger.V(4).Info("Could not parse the merge response", "error", err.Error())
		return scms.MergeResult{}, nil
	}
	if merged.Properties.MergeCommit == nil || merged.Properties.MergeCommit.ID == "" {
		return scms.MergeResult{}, nil
	}
	return scms.MergeResult{CommitSHA: merged.Properties.MergeCommit.ID}, nil
}

// FindOpen looks for an open pull request from the source branch into the target branch of this repository.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name
	basePath := prPath(projectKey, repoSlug)

	start := 0
	for page := 0; page < maxPages; page++ {
		query := url.Values{}
		query.Set("state", prStateOpen)
		query.Set("direction", "OUTGOING")
		query.Set("at", "refs/heads/"+pullRequest.Spec.SourceBranch)
		query.Set("limit", strconv.Itoa(pageLimit))
		if page > 0 {
			query.Set("start", strconv.Itoa(start))
		}

		callStart := time.Now()
		status, body, err := pr.client.do(ctx, http.MethodGet, basePath+"?"+query.Encode(), nil)
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusForMetrics(status), time.Since(callStart), nil)
		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", err)
		}
		if status != http.StatusOK {
			return scms.FindOpenResult{}, fmt.Errorf("unexpected status code %d when listing pull requests: %s", status, string(body))
		}

		var list prListResponse
		if err := json.Unmarshal(body, &list); err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to parse pull request list response: %w", err)
		}

		for _, value := range list.Values {
			if value.FromRef.DisplayID != pullRequest.Spec.SourceBranch ||
				value.ToRef.DisplayID != pullRequest.Spec.TargetBranch ||
				!strings.EqualFold(value.ToRef.Repository.Project.Key, projectKey) ||
				!strings.EqualFold(value.ToRef.Repository.Slug, repoSlug) {
				continue
			}
			return scms.FindOpenResult{
				Found:          true,
				ID:             strconv.Itoa(value.ID),
				CreationTime:   time.UnixMilli(value.CreatedDate),
				LabelsReported: false,
			}, nil
		}

		if list.IsLastPage {
			return scms.FindOpenResult{}, nil
		}
		start = list.NextPageStart
	}

	return scms.FindOpenResult{}, fmt.Errorf("no matching open pull request in the first %d pages of %s", maxPages, basePath)
}

// Get fetches a pull request by its ID and reports its state.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, prID, err := pr.getRepoAndID(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	status, current, err := pr.getPRRecorded(ctx, repo, prID)
	if status == http.StatusNotFound {
		return scms.GetPullRequestResult{}, nil
	}
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	result := scms.GetPullRequestResult{Found: true}
	switch current.State {
	case prStateMerged:
		result.State = v1alpha1.PullRequestMerged
		if current.ClosedDate > 0 {
			result.MergedAt = time.UnixMilli(current.ClosedDate)
		}
		if current.Properties.MergeCommit != nil && current.Properties.MergeCommit.ID != "" {
			result.MergedTargetSHA = current.Properties.MergeCommit.ID
		} else {
			mergeCommit, err := pr.mergeCommitFromActivities(ctx, repo, prID)
			if err != nil {
				return scms.GetPullRequestResult{}, err
			}
			result.MergedTargetSHA = mergeCommit
		}
	case prStateDeclined, prStateSuperseded:
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// mergeCommitFromActivities finds the merge commit in the pull request's activities. Bitbucket DataCenter omits
// properties.mergeCommit for squash merges.
func (pr *PullRequest) mergeCommitFromActivities(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (string, error) {
	basePath := fmt.Sprintf("%s/%d/activities", prPath(repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name), prID)

	start := 0
	for page := 0; page < maxPages; page++ {
		path := fmt.Sprintf("%s?start=%d&limit=%d", basePath, start, pageLimit)

		callStart := time.Now()
		status, body, err := pr.client.do(ctx, http.MethodGet, path, nil)
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusForMetrics(status), time.Since(callStart), nil)
		if err != nil {
			return "", fmt.Errorf("failed to list pull request activities: %w", err)
		}
		if status != http.StatusOK {
			return "", fmt.Errorf("unexpected status code %d when listing pull request activities: %s", status, string(body))
		}

		var activities prActivitiesResponse
		if err := json.Unmarshal(body, &activities); err != nil {
			return "", fmt.Errorf("failed to parse pull request activities response: %w", err)
		}

		for _, activity := range activities.Values {
			if activity.Action == activityMerged && activity.Commit != nil {
				return activity.Commit.ID, nil
			}
		}

		if activities.IsLastPage {
			return "", nil
		}
		start = activities.NextPageStart
	}
	return "", nil
}

// GetUrl returns the web URL of a pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%s", pr.client.baseURL,
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project),
		url.PathEscape(repo.Spec.BitbucketDataCenter.Name),
		url.PathEscape(prObj.Status.ID)), nil
}

// AddLabels always fails: Bitbucket DataCenter has no pull request labels.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

// RemoveLabels always fails: Bitbucket DataCenter has no pull request labels.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}
