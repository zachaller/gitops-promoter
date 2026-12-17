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

// pullRequestStateOpen is the state GitHub reports for an open pull request.
const pullRequestStateOpen = "open"

// pullRequestStateClosed is the state GitHub reports for a closed pull request.
const pullRequestStateClosed = "closed"

// listPerPage is the page size used for list calls.
const listPerPage = 100

// PullRequest implements scms.PullRequestProvider for GitHub.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGithubPullRequestProvider returns a GitHub pull request provider authenticated as the App installation of org.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error) {
	ghClient, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &PullRequest{client: ghClient, k8sClient: k8sClient}, nil
}

// getGitRepository resolves the GitRepository referenced by the pull request.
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
	if gitRepo.Spec.GitHub == nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", fmt.Errorf("GitRepository %s/%s has no GitHub configuration", gitRepo.Namespace, gitRepo.Name))
	}
	return gitRepo, nil
}

// parsePRNumber parses the pull request number from Status.ID.
func parsePRNumber(pullRequest v1alpha1.PullRequest) (int, error) {
	number, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR number to int: %w", err)
	}
	return number, nil
}

// recordPullRequestCall records a pull request API call that produced a response.
func recordPullRequestCall(ctx context.Context, gitRepo *v1alpha1.GitRepository, operation metrics.SCMOperation, start time.Time, resp *github.Response) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, operation, resp.StatusCode, time.Since(start), getRateLimitMetrics(resp.Rate))
	log.FromContext(ctx).V(4).Info("GitHub rate limit",
		"limit", resp.Rate.Limit, "remaining", resp.Rate.Remaining, "reset", resp.Rate.Reset.Time)
}

func responseStatus(resp *github.Response) int {
	if resp == nil || resp.Response == nil {
		return 0
	}
	return resp.StatusCode
}

// Create opens a pull request and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}

	start := time.Now()
	created, resp, err := pr.client.PullRequests.Create(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, github.CreatePullRequest{
		Title: github.Ptr(title),
		Head:  head,
		Base:  base,
		Body:  github.Ptr(description),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreate, start, resp)
	if err != nil {
		return "", err //nolint:wrapcheck // GitHub's message is returned as is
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

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number, &github.PullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(description),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationUpdate, start, resp)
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

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number, &github.PullRequest{
		State: github.Ptr(pullRequestStateClosed),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationClose, start, resp)
	if err != nil {
		return err //nolint:wrapcheck // GitHub's message is returned as is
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

	start := time.Now()
	result, resp, err := pr.client.PullRequests.Merge(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number,
		pullRequest.Spec.Commit.Message, &github.PullRequestOptions{
			MergeMethod:        "merge",
			DontDefaultIfBlank: false,
			SHA:                pullRequest.Spec.MergeSha,
		})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationMerge, start, resp)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // GitHub's message is returned as is
	}
	return scms.MergeResult{CommitSHA: result.GetSHA()}, nil
}

// FindOpen locates the open pull request from Spec.SourceBranch (of the same repository) to Spec.TargetBranch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}

	owner := gitRepo.Spec.GitHub.Owner
	fullName := owner + "/" + gitRepo.Spec.GitHub.Name
	source := pullRequest.Spec.SourceBranch
	match := func(candidate *github.PullRequest) bool {
		return isSameRepositoryHead(candidate, source, fullName)
	}

	// Narrow walk: GitHub's head filter, verified.
	found, ok, err := pr.listOpenMatching(ctx, gitRepo, &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		Head:        owner + ":" + source,
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: listPerPage},
	}, match)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if ok {
		return toFindOpenResult(found), nil
	}

	// Scan walk: every open PR on the target branch.
	found, ok, err = pr.listOpenMatching(ctx, gitRepo, &github.PullRequestListOptions{
		Base:        pullRequest.Spec.TargetBranch,
		State:       pullRequestStateOpen,
		ListOptions: github.ListOptions{PerPage: listPerPage},
	}, match)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	if ok {
		return toFindOpenResult(found), nil
	}
	return scms.FindOpenResult{}, nil
}

// listOpenMatching pages through PullRequests.List for opts and returns the first PR match accepts.
func (pr *PullRequest) listOpenMatching(ctx context.Context, gitRepo *v1alpha1.GitRepository, opts *github.PullRequestListOptions, match func(*github.PullRequest) bool) (*github.PullRequest, bool, error) {
	listOpts := *opts
	listOpts.Page = 0
	for {
		start := time.Now()
		prs, resp, err := pr.client.PullRequests.List(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, &listOpts)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationList, start, resp)
		if err != nil {
			return nil, false, fmt.Errorf("failed to list pull requests: %w", err)
		}
		for _, candidate := range prs {
			if candidate != nil && match(candidate) {
				return candidate, true, nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return nil, false, nil
		}
		listOpts.Page = resp.NextPage
	}
}

// isSameRepositoryHead reports whether candidate's head is branch source of the repository fullName.
func isSameRepositoryHead(candidate *github.PullRequest, source, fullName string) bool {
	if candidate == nil || candidate.Head == nil {
		return false
	}
	head := candidate.Head
	if head.GetRef() != source {
		return false
	}
	if head.Repo == nil {
		return false
	}
	headID := head.Repo.GetID()
	baseID := candidate.GetBase().GetRepo().GetID()
	if headID != 0 && baseID != 0 {
		return headID == baseID
	}
	return strings.EqualFold(head.Repo.GetFullName(), fullName)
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

// Get fetches the pull request by Status.ID.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	start := time.Now()
	ghPR, resp, err := pr.client.PullRequests.Get(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, start, resp)
	if err != nil {
		if responseStatus(resp) == http.StatusNotFound {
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
	case ghPR.GetState() == pullRequestStateClosed:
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

	baseURL, err := url.Parse(pr.client.BaseURL())
	if err != nil {
		return "", fmt.Errorf("failed to parse GitHub base URL: %w", err)
	}
	host := baseURL.Host
	if host == "api.github.com" {
		host = "github.com"
	}
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", host, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number), nil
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

	start := time.Now()
	_, resp, err := pr.client.Issues.AddLabelsToIssue(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number, labels)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationAddLabels, start, resp)
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	return nil
}

// RemoveLabels removes labels from the pull request, ignoring labels it does not carry.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := parsePRNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}

	for _, name := range labels {
		start := time.Now()
		resp, err := pr.client.Issues.RemoveLabelForIssue(ctx, gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name, number, name)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationRemoveLabels, start, resp)
		if err != nil {
			if responseStatus(resp) == http.StatusNotFound {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", name, err)
		}
	}
	return nil
}

// ensureRepositoryLabels lists all repository labels and creates each name in labelNames that is missing.
func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error {
	if len(labelNames) == 0 {
		return nil
	}
	owner := gitRepo.Spec.GitHub.Owner
	repo := gitRepo.Spec.GitHub.Name

	existing := make(map[string]struct{})
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(label *github.Label) bool {
		if label != nil {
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

// createRepositoryLabel creates a repository label, tolerating a concurrent creation of the same label.
func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error {
	start := time.Now()
	_, resp, err := pr.client.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{
		Name:  name,
		Color: github.Ptr(scms.AutoCreatedLabelColor),
	})
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreateLabel, start, resp)
	if err == nil {
		return nil
	}
	if responseStatus(resp) == http.StatusUnprocessableEntity {
		found, hasErr := pr.repositoryHasLabel(ctx, gitRepo, owner, repo, name)
		if hasErr != nil {
			return hasErr
		}
		if found {
			return nil
		}
	}
	return fmt.Errorf("failed to create repository label %q: %w", name, err)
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

// eachRepositoryLabel pages through the repository labels, calling visit for each until it returns true.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error {
	opts := &github.ListOptions{PerPage: listPerPage}
	for {
		start := time.Now()
		labels, resp, err := pr.client.Issues.ListLabels(ctx, owner, repo, opts)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationListLabels, start, resp)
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
