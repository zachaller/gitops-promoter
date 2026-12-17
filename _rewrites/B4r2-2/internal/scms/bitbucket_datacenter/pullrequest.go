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

// maxPages bounds the pages read from paginated list endpoints.
const maxPages = 10

const (
	// pageLimit is the page size requested from paginated list endpoints.
	pageLimit = 50

	prStateMerged     = "MERGED"
	prStateDeclined   = "DECLINED"
	prStateSuperseded = "SUPERSEDED"

	activityActionMerged = "MERGED"
)

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket DataCenter.
type PullRequest struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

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

// NewBitbucketDataCenterPullRequestProvider creates a new PullRequest provider for Bitbucket DataCenter.
func NewBitbucketDataCenterPullRequestProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*PullRequest, error) {
	client, err := GetClient(dataCenterDomain(scmProvider), secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: %w", err)
	}
	return &PullRequest{client: client, k8sClient: k8sClient}, nil
}

// prPath returns the REST path of the repository's pull requests.
func prPath(projectKey, repoSlug string) string {
	return fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/pull-requests", url.PathEscape(projectKey), url.PathEscape(repoSlug))
}

// getRepo looks up the GitRepository the pull request refers to and returns it with its project key and slug.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, string, string, error) {
	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if repo.Spec.BitbucketDataCenter == nil {
		return nil, "", "", fmt.Errorf("GitRepository %q does not have BitbucketDataCenter configuration", repo.Name)
	}
	return repo, repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name, nil
}

// parsePRID parses the pull request ID from the status.
func parsePRID(id string) (int, error) {
	prID, err := strconv.Atoi(id)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID %q to int: %w", id, err)
	}
	return prID, nil
}

// Create opens a pull request from head into base and returns its ID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, projectKey, repoSlug, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", err
	}

	payload := pullRequestPayload{
		Title:       title,
		Description: description,
		FromRef:     newPullRequestRef(head, projectKey, repoSlug),
		ToRef:       newPullRequestRef(base, projectKey, repoSlug),
		Reviewers:   []any{},
	}

	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, prPath(projectKey, repoSlug), payload)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, statusOr500(status), time.Since(start), nil)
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
	logger.V(4).Info("bitbucket datacenter pull request created", "id", id)
	return id, nil
}

// getPR fetches one pull request. It returns the response status code in all cases.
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

// Update changes the title and description of the pull request, using its current version for optimistic locking.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, projectKey, repoSlug, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return err
	}
	prID, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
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
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusOr500(status), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when updating pull request: %s", status, string(body))
	}
	return nil
}

// Close declines the pull request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, projectKey, repoSlug, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return err
	}
	prID, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	if err != nil {
		return fmt.Errorf("failed to get pull request %d before declining: %w", prID, err)
	}

	path := fmt.Sprintf("%s/%d/decline?version=%d", prPath(projectKey, repoSlug), prID, current.Version)
	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, path, nil)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, statusOr500(status), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to decline pull request: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when declining pull request: %s", status, string(body))
	}
	return nil
}

// Merge merges the pull request with the no-ff strategy, after checking that its source branch still points at the
// expected merge SHA.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, projectKey, repoSlug, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, err
	}
	prID, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return scms.MergeResult{}, err
	}

	_, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get pull request %d before merging: %w", prID, err)
	}

	latest := current.FromRef.LatestCommit
	if !strings.EqualFold(latest, prObj.Spec.MergeSha) {
		return scms.MergeResult{}, fmt.Errorf("source branch head %q of pull request %d does not match the expected merge SHA %q",
			latest, prID, prObj.Spec.MergeSha)
	}

	path := fmt.Sprintf("%s/%d/merge?version=%d", prPath(projectKey, repoSlug), prID, current.Version)
	req := mergeRequest{
		StrategyID: mergeStrategyNoFastForward,
		Message:    prObj.Spec.Commit.Message,
	}
	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, path, req)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusOr500(status), time.Since(start), nil)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to send the merge request: %w", err)
	}
	if status != http.StatusOK {
		return scms.MergeResult{}, fmt.Errorf("unexpected status code %d when merging pull request: %s", status, string(body))
	}

	var merged prResponse
	if err := json.Unmarshal(body, &merged); err != nil {
		logger.V(4).Info("could not parse Bitbucket DataCenter merge response", "error", err.Error())
		return scms.MergeResult{}, nil
	}
	if merged.Properties.MergeCommit == nil || merged.Properties.MergeCommit.ID == "" {
		return scms.MergeResult{}, nil
	}
	return scms.MergeResult{CommitSHA: merged.Properties.MergeCommit.ID}, nil
}

// FindOpen looks for an open pull request from the source branch into the target branch of the same repository.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	repo, projectKey, repoSlug, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}

	basePath := prPath(projectKey, repoSlug)
	start := 0
	for page := 0; page < maxPages; page++ {
		query := url.Values{}
		query.Set("state", "OPEN")
		query.Set("direction", "OUTGOING")
		query.Set("at", "refs/heads/"+pullRequest.Spec.SourceBranch)
		query.Set("limit", strconv.Itoa(pageLimit))
		if page > 0 {
			query.Set("start", strconv.Itoa(start))
		}

		callStart := time.Now()
		status, body, err := pr.client.do(ctx, http.MethodGet, basePath+"?"+query.Encode(), nil)
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, statusOr500(status), time.Since(callStart), nil)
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

// Get fetches the pull request by its ID and reports its state and, when merged, its merge commit.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, projectKey, repoSlug, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	prID, err := parsePRID(pullRequest.Status.ID)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	callStart := time.Now()
	status, current, err := pr.getPR(ctx, projectKey, repoSlug, prID)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusOr500(status), time.Since(callStart), nil)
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
			sha, err := pr.mergeCommitFromActivities(ctx, repo, prID)
			if err != nil {
				return scms.GetPullRequestResult{}, err
			}
			result.MergedTargetSHA = sha
		}
	case prStateDeclined, prStateSuperseded:
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// mergeCommitFromActivities returns the commit of the pull request's MERGED activity, or "" when there is none in
// the pages read. Bitbucket DataCenter omits properties.mergeCommit for squash merges.
func (pr *PullRequest) mergeCommitFromActivities(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (string, error) {
	if repo == nil || repo.Spec.BitbucketDataCenter == nil {
		return "", errors.New("GitRepository does not have BitbucketDataCenter configuration")
	}
	basePath := fmt.Sprintf("%s/%d/activities", prPath(repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name), prID)

	start := 0
	for page := 0; page < maxPages; page++ {
		callStart := time.Now()
		status, body, err := pr.client.do(ctx, http.MethodGet, fmt.Sprintf("%s?start=%d&limit=%d", basePath, start, pageLimit), nil)
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusOr500(status), time.Since(callStart), nil)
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
			if activity.Action == activityActionMerged && activity.Commit != nil {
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

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	_, projectKey, repoSlug, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%s", pr.client.baseURL,
		url.PathEscape(projectKey), url.PathEscape(repoSlug), url.PathEscape(prObj.Status.ID)), nil
}

// AddLabels is not supported by Bitbucket DataCenter.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

// RemoveLabels is not supported by Bitbucket DataCenter.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}
