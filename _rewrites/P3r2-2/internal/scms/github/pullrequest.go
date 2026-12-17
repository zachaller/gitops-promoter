package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// PullRequest implements scms.PullRequestProvider for GitHub.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// pullRequestStateOpen is the state GitHub reports for an open pull request.
const pullRequestStateOpen = "open"

// listPageSize is the page size of list calls.
const listPageSize = 100

// NewGithubPullRequestProvider creates a PullRequest provider authenticated as the App installation for org.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error) {
	ghClient, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &PullRequest{client: ghClient, k8sClient: k8sClient}, nil
}

// getGitRepository resolves the GitRepository referenced by pullRequest.
func (pr *PullRequest) getGitRepository(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo == nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", errors.New("GitRepository not found"))
	}
	return gitRepo, nil
}

// parsePRNumber parses the pull request number from status.id.
func parsePRNumber(pullRequest v1alpha1.PullRequest) (int, error) {
	number, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR number to int: %w", err)
	}
	return number, nil
}

// recordPullRequestCall records an API call that produced a response.
func recordPullRequestCall(ctx context.Context, gitRepo *v1alpha1.GitRepository, op metrics.SCMOperation, resp *github.Response, start time.Time) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, op, resp.StatusCode, time.Since(start), getRateLimitMetrics(resp.Rate))
	log.FromContext(ctx).V(4).Info("GitHub API call",
		"operation", string(op),
		"statusCode", resp.StatusCode,
		"rateLimit", resp.Rate.Limit,
		"rateLimitRemaining", resp.Rate.Remaining,
		"rateLimitReset", resp.Rate.Reset.Time)
}

// Create opens a pull request from head into base and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	created, resp, err := pr.client.PullRequests.Create(ctx, owner, repo, github.CreatePullRequest{
		Title: github.Ptr(title),
		Head:  head,
		Base:  base,
		Body:  github.Ptr(description),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreate, resp, start)
	if err != nil {
		return "", err //nolint:wrapcheck // GitHub's message reaches the caller unchanged
	}
	if created == nil || created.Number == nil {
		return "", errors.New("GitHub returned empty pull request response")
	}
	return strconv.Itoa(created.GetNumber()), nil
}

// Update edits the title and body of the pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(description),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationUpdate, resp, start)
	if err != nil {
		return fmt.Errorf("failed to edit pull request: %w", err)
	}
	return nil
}

// Close closes the pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{
		State: github.Ptr("closed"),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationClose, resp, start)
	if err != nil {
		return err //nolint:wrapcheck // GitHub's message reaches the caller unchanged
	}
	return nil
}

// Merge merges the pull request with a merge commit, requiring the head to be at Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	result, resp, err := pr.client.PullRequests.Merge(ctx, owner, repo, number, pullRequest.Spec.Commit.Message, &github.PullRequestOptions{
		MergeMethod:        "merge",
		DontDefaultIfBlank: false,
		SHA:                pullRequest.Spec.MergeSha,
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationMerge, resp, start)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // GitHub's message reaches the caller unchanged
	}
	return scms.MergeResult{CommitSHA: result.GetSHA()}, nil
}

// FindOpen finds the open pull request from Spec.SourceBranch of this repository into Spec.TargetBranch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	owner, repo := repoOwnerAndName(gitRepo)
	fullName := owner + "/" + repo
	source := pullRequest.Spec.SourceBranch
	match := func(candidate *github.PullRequest) bool {
		return isSameRepositoryHead(candidate, source, fullName)
	}

	narrow := &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		Head:        owner + ":" + source,
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: listPageSize},
	}
	candidate, found, err := pr.listOpenMatching(ctx, gitRepo, narrow, match)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if found {
		return toFindOpenResult(candidate), nil
	}

	scan := &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: listPageSize},
	}
	candidate, found, err = pr.listOpenMatching(ctx, gitRepo, scan, match)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if found {
		return toFindOpenResult(candidate), nil
	}
	return scms.FindOpenResult{}, nil
}

// listOpenMatching pages through PullRequests.List for opts and returns the first PR match accepts.
func (pr *PullRequest) listOpenMatching(ctx context.Context, gitRepo *v1alpha1.GitRepository, opts *github.PullRequestListOptions, match func(*github.PullRequest) bool) (*github.PullRequest, bool, error) {
	owner, repo := repoOwnerAndName(gitRepo)
	page := *opts
	page.Page = 0
	for {
		start := time.Now()
		prs, resp, err := pr.client.PullRequests.List(ctx, owner, repo, &page)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationList, resp, start)
		if err != nil {
			return nil, false, fmt.Errorf("failed to list pull requests: %w", err)
		}
		for _, candidate := range prs {
			if match(candidate) {
				return candidate, true, nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return nil, false, nil
		}
		page.Page = resp.NextPage
	}
}

// isSameRepositoryHead reports whether candidate's head is branch source of the repository itself (not a fork).
func isSameRepositoryHead(candidate *github.PullRequest, source, fullName string) bool {
	if candidate == nil || candidate.GetHead().GetRef() != source {
		return false
	}
	headRepo := candidate.GetHead().GetRepo()
	if headRepo == nil {
		return false
	}
	headID := headRepo.GetID()
	baseID := candidate.GetBase().GetRepo().GetID()
	if headID != 0 && baseID != 0 {
		return headID == baseID
	}
	return strings.EqualFold(headRepo.GetFullName(), fullName)
}

// toFindOpenResult builds the FindOpenResult of a matched PR (zero result for nil).
func toFindOpenResult(candidate *github.PullRequest) scms.FindOpenResult {
	if candidate == nil {
		return scms.FindOpenResult{}
	}
	labels := make([]string, 0, len(candidate.Labels))
	for _, label := range candidate.Labels {
		if label == nil || label.GetName() == "" {
			continue
		}
		labels = append(labels, label.GetName())
	}
	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.Itoa(candidate.GetNumber()),
		CreationTime:   candidate.GetCreatedAt().Time,
		SCMLabels:      labels,
		LabelsReported: true,
	}
}

// Get fetches the pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	ghPR, resp, err := pr.client.PullRequests.Get(ctx, owner, repo, number)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, resp, start)
	if err != nil {
		if isNotFound(resp) {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	if ghPR == nil {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{Found: true}
	switch {
	case ghPR.GetMerged():
		result.State = v1alpha1.PullRequestMerged
		result.MergedTargetSHA = ghPR.GetMergeCommitSHA()
		if ghPR.MergedAt != nil {
			result.MergedAt = ghPR.MergedAt.Time
		}
	case ghPR.GetState() == "closed":
		result.State = v1alpha1.PullRequestClosed
	case ghPR.GetBase().GetRepo().GetArchived():
		// An archived repository is read-only: the pull request can be neither merged nor closed.
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}
	number, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return "", fmt.Errorf("failed to convert PR number to int when generating pull request url: %w", err)
	}
	owner, repo := repoOwnerAndName(gitRepo)

	baseURL, err := url.Parse(pr.client.BaseURL())
	if err != nil {
		return "", fmt.Errorf("failed to parse GitHub base URL: %w", err)
	}

	host := baseURL.Host
	if host == "api.github.com" {
		host = "github.com"
	}
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", host, owner, repo, number), nil
}

// AddLabels adds labels to the pull request, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	if err := pr.ensureRepositoryLabels(ctx, gitRepo, labels); err != nil {
		return err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	start := time.Now()
	_, resp, err := pr.client.Issues.AddLabelsToIssue(ctx, owner, repo, number, labels)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationAddLabels, resp, start)
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	return nil
}

// RemoveLabels removes labels from the pull request; labels that are not on it are ignored.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := repoOwnerAndName(gitRepo)

	for _, name := range labels {
		start := time.Now()
		resp, err := pr.client.Issues.RemoveLabelForIssue(ctx, owner, repo, number, url.PathEscape(name))
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationRemoveLabels, resp, start)
		if err != nil {
			if isNotFound(resp) {
				continue
			}
			return fmt.Errorf("failed to remove label \"%s\" from pull request: %w", name, err)
		}
	}
	return nil
}

// ensureRepositoryLabels lists all repository labels and creates each name in labelNames that is missing.
func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error {
	owner, repo := repoOwnerAndName(gitRepo)

	existing := make(map[string]struct{})
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(label *github.Label) bool {
		if label != nil && label.GetName() != "" {
			existing[label.GetName()] = struct{}{}
		}
		return false
	})
	if err != nil {
		return err
	}

	for _, name := range labelNames {
		if _, ok := existing[name]; ok {
			continue
		}
		if err := pr.createRepositoryLabel(ctx, gitRepo, owner, repo, name); err != nil {
			return err
		}
		existing[name] = struct{}{}
	}
	return nil
}

// createRepositoryLabel creates repository label name. A 422 (e.g. created concurrently) is success when the label
// now exists.
func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error {
	start := time.Now()
	_, resp, err := pr.client.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{
		Name:  name,
		Color: github.Ptr(scms.AutoCreatedLabelColor),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreateLabel, resp, start)
	if err == nil {
		return nil
	}
	if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusUnprocessableEntity {
		found, hasErr := pr.repositoryHasLabel(ctx, gitRepo, owner, repo, name)
		if hasErr != nil {
			return hasErr
		}
		if found {
			return nil
		}
	}
	return fmt.Errorf("failed to create repository label \"%s\": %w", name, err)
}

// repositoryHasLabel pages through repository labels and stops as soon as name is seen.
func (pr *PullRequest) repositoryHasLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) (bool, error) {
	found := false
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(label *github.Label) bool {
		if label != nil && label.GetName() == name {
			found = true
			return true
		}
		return false
	})
	return found, err
}

// eachRepositoryLabel calls visit for every repository label, page by page, until visit returns true.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error {
	opts := &github.ListOptions{PerPage: listPageSize}
	for {
		start := time.Now()
		labels, resp, err := pr.client.Issues.ListLabels(ctx, owner, repo, opts)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationListLabels, resp, start)
		if err != nil {
			return fmt.Errorf("failed to list repository labels: %w", err)
		}
		for _, label := range labels {
			if visit(label) {
				return nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return nil
		}
		opts.Page = resp.NextPage
	}
}
