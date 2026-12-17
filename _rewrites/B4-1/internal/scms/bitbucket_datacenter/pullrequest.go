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

// Bitbucket DataCenter pull request states and activity actions.
const (
	prStateMerged     = "MERGED"
	prStateDeclined   = "DECLINED"
	prStateSuperseded = "SUPERSEDED"
	activityMerged    = "MERGED"
)

// listPageLimit is the page size requested from paginated list endpoints.
const listPageLimit = 50

// maxPages bounds the pages read from paginated list endpoints.
const maxPages = 10

// PullRequest implements the scms.PullRequestProvider interface for Bitbucket DataCenter/Server.
type PullRequest struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewBitbucketDataCenterPullRequestProvider creates a new instance of PullRequest for Bitbucket DataCenter/Server.
func NewBitbucketDataCenterPullRequestProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*PullRequest, error) {
	client, err := newClientForProvider(scmProvider, secret)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// prResponseRef is a branch reference in a pull request response.
type prResponseRef struct {
	Repository   pullRequestRefRepository `json:"repository"`
	DisplayID    string                   `json:"displayId"`
	LatestCommit string                   `json:"latestCommit"`
}

// prResponseLinks holds the links of a pull request response.
type prResponseLinks struct {
	Self []prResponseSelfLink `json:"self"`
}

// prResponseSelfLink is one self link of a pull request.
type prResponseSelfLink struct {
	Href string `json:"href"`
}

// prResponse is a pull request as returned by the REST API.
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

// prResponseProps holds the properties of a pull request response.
type prResponseProps struct {
	MergeCommit *prResponseMergeCommit `json:"mergeCommit,omitempty"`
}

// prResponseMergeCommit identifies a commit.
type prResponseMergeCommit struct {
	ID string `json:"id"`
}

// prListResponse is one page of pull requests.
type prListResponse struct {
	Values        []prResponse `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

// prActivitiesResponse is one page of pull request activities.
type prActivitiesResponse struct {
	Values        []prActivity `json:"values"`
	IsLastPage    bool         `json:"isLastPage"`
	NextPageStart int          `json:"nextPageStart"`
}

// prActivity is one pull request activity.
type prActivity struct {
	Commit *prResponseMergeCommit `json:"commit,omitempty"`
	Action string                 `json:"action"`
}

// prPath returns the pull requests collection path of a repository.
func prPath(projectKey, repoSlug string) string {
	return "/rest/api/1.0/projects/" + url.PathEscape(projectKey) + "/repos/" + url.PathEscape(repoSlug) + "/pull-requests"
}

// getRepo resolves the GitRepository referenced by the PullRequest.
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

// parsePRID converts Status.ID to an int.
func parsePRID(id string) (int, error) {
	prID, err := strconv.Atoi(id)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID %q to int: %w", id, err)
	}
	return prID, nil
}

// getPR fetches one pull request. It returns the response status code in all cases (0 on a transport error).
func (pr *PullRequest) getPR(ctx context.Context, projectKey, repoSlug string, prID int) (int, *prResponse, error) {
	path := prPath(projectKey, repoSlug) + "/" + strconv.Itoa(prID)
	status, body, err := pr.client.do(ctx, http.MethodGet, path, nil)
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

// getPRRecorded calls getPR and records it as a "get" pull request call.
func (pr *PullRequest) getPRRecorded(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (int, *prResponse, error) {
	start := time.Now()
	status, current, err := pr.getPR(ctx, repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name, prID)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, statusForMetrics(status), time.Since(start), nil)
	return status, current, err //nolint:wrapcheck // getPR returns descriptive errors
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
	logger.V(4).Info("created Bitbucket DataCenter pull request", "id", id)
	return id, nil
}

// Update changes the title and description of an existing pull request, keeping its refs.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return err
	}
	prID, err := parsePRID(prObj.Status.ID)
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
	status, body, err := pr.client.do(ctx, http.MethodPut, prPath(projectKey, repoSlug)+"/"+strconv.Itoa(prID), payload)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return fmt.Errorf("failed to update pull request: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("unexpected status code %d when updating pull request: %s", status, string(body))
	}
	return nil
}

// Close declines an existing pull request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return err
	}
	prID, err := parsePRID(prObj.Status.ID)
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

// Merge merges an existing pull request with the no-ff strategy, after checking that its source branch still
// points at Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, err
	}
	prID, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return scms.MergeResult{}, err
	}
	projectKey := repo.Spec.BitbucketDataCenter.Project
	repoSlug := repo.Spec.BitbucketDataCenter.Name

	_, current, err := pr.getPRRecorded(ctx, repo, prID)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get pull request %d before merging: %w", prID, err)
	}

	latest := current.FromRef.LatestCommit
	if !strings.EqualFold(latest, prObj.Spec.MergeSha) {
		return scms.MergeResult{}, fmt.Errorf("source branch head %q of pull request %d does not match the expected merge SHA %q", latest, prID, prObj.Spec.MergeSha)
	}

	path := fmt.Sprintf("%s/%d/merge?version=%d", prPath(projectKey, repoSlug), prID, current.Version)
	reqBody := mergeRequest{
		StrategyID: mergeStrategyNoFastForward,
		Message:    prObj.Spec.Commit.Message,
	}
	start := time.Now()
	status, body, err := pr.client.do(ctx, http.MethodPost, path, reqBody)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, statusForMetrics(status), time.Since(start), nil)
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
		query.Set("state", "OPEN")
		query.Set("direction", "OUTGOING")
		query.Set("at", "refs/heads/"+pullRequest.Spec.SourceBranch)
		query.Set("limit", strconv.Itoa(listPageLimit))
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

// Get fetches a pull request by Status.ID and reports its state and, when merged, the merge time and commit.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	prID, err := parsePRID(pullRequest.Status.ID)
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

	res := scms.GetPullRequestResult{Found: true}
	switch current.State {
	case prStateMerged:
		res.State = v1alpha1.PullRequestMerged
		if current.ClosedDate > 0 {
			res.MergedAt = time.UnixMilli(current.ClosedDate)
		}
		if current.Properties.MergeCommit != nil && current.Properties.MergeCommit.ID != "" {
			res.MergedTargetSHA = current.Properties.MergeCommit.ID
		} else {
			sha, err := pr.mergeCommitFromActivities(ctx, repo, prID)
			if err != nil {
				return scms.GetPullRequestResult{}, err
			}
			res.MergedTargetSHA = sha
		}
	case prStateDeclined, prStateSuperseded:
		res.State = v1alpha1.PullRequestClosed
	default:
		res.State = v1alpha1.PullRequestOpen
	}
	return res, nil
}

// mergeCommitFromActivities returns the commit of the pull request's MERGED activity, or "" when none is found in
// the first maxPages pages. Bitbucket DataCenter omits properties.mergeCommit for squash merges.
func (pr *PullRequest) mergeCommitFromActivities(ctx context.Context, repo *v1alpha1.GitRepository, prID int) (string, error) {
	basePath := prPath(repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name) + "/" + strconv.Itoa(prID) + "/activities"

	start := 0
	for range maxPages {
		path := fmt.Sprintf("%s?start=%d&limit=%d", basePath, start, listPageLimit)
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

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s/projects/%s/repos/%s/pull-requests/%s",
		pr.client.baseURL,
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project),
		url.PathEscape(repo.Spec.BitbucketDataCenter.Name),
		url.PathEscape(prObj.Status.ID)), nil
}

// AddLabels is not supported: Bitbucket DataCenter has no pull request labels.
func (pr *PullRequest) AddLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}

// RemoveLabels is not supported: Bitbucket DataCenter has no pull request labels.
func (pr *PullRequest) RemoveLabels(_ context.Context, _ v1alpha1.PullRequest, _ []string) error {
	return errors.New("bitbucket datacenter does not support pull request labels")
}
