package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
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

// labelsPerPage is the page size used when listing repository labels.
const labelsPerPage = 100

// PullRequest implements scms.PullRequestProvider for GitHub.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGithubPullRequestProvider returns a GitHub pull request provider authenticated as the App
// installation for org.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error) {
	ghClient, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &PullRequest{client: ghClient, k8sClient: k8sClient}, nil
}

// getGitRepository resolves the GitRepository referenced by the PullRequest.
func (pr *PullRequest) getGitRepository(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo == nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", errors.New("GitRepository is nil"))
	}
	if gitRepo.Spec.GitHub == nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", fmt.Errorf("GitRepository %s/%s has no GitHub configuration", gitRepo.Namespace, gitRepo.Name))
	}
	return gitRepo, nil
}

// prNumber parses Status.ID.
func prNumber(pullRequest v1alpha1.PullRequest) (int, error) {
	n, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR number to int: %w", err)
	}
	return n, nil
}

// recordPullRequestCall records an SCM call on the PullRequest API when a response exists.
func recordPullRequestCall(ctx context.Context, gitRepo *v1alpha1.GitRepository, op metrics.SCMOperation, start time.Time, resp *github.Response) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, op, resp.StatusCode, time.Since(start), getRateLimitMetrics(resp.Rate))
	log.FromContext(ctx).V(4).Info("GitHub rate limit",
		"limit", resp.Rate.Limit,
		"remaining", resp.Rate.Remaining,
		"reset", resp.Rate.Reset.Time,
		"operation", string(op),
	)
}

// Create opens a pull request and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	newPR := github.CreatePullRequest{
		Title: github.Ptr(title),
		Head:  head,
		Base:  base,
		Body:  github.Ptr(description),
	}

	start := time.Now()
	created, resp, err := pr.client.PullRequests.Create(ctx, owner, repo, newPR)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreate, start, resp)
	if err != nil {
		return "", err //nolint:wrapcheck // GitHub's message is surfaced as is
	}
	if created == nil || created.Number == nil {
		return "", errors.New("GitHub returned empty pull request response")
	}
	return strconv.Itoa(created.GetNumber()), nil
}

// Update edits the title and body of a pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	edit := &github.PullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(description),
	}

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, edit)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationUpdate, start, resp)
	if err != nil {
		return fmt.Errorf("failed to edit pull request: %w", err)
	}
	return nil
}

// Close closes a pull request.
func (pr *PullRequest) Close(ctx context.Context, pullRequest v1alpha1.PullRequest) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	edit := &github.PullRequest{State: github.Ptr("closed")}

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, edit)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationClose, start, resp)
	if err != nil {
		return err //nolint:wrapcheck // GitHub's message is surfaced as is
	}
	return nil
}

// Merge merges a pull request with a merge commit, requiring the head to be Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	number, err := prNumber(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	opts := &github.PullRequestOptions{
		MergeMethod:        "merge",
		DontDefaultIfBlank: false,
		SHA:                pullRequest.Spec.MergeSha,
	}

	start := time.Now()
	result, resp, err := pr.client.PullRequests.Merge(ctx, owner, repo, number, pullRequest.Spec.Commit.Message, opts)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationMerge, start, resp)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // GitHub's message is surfaced as is
	}
	return scms.MergeResult{CommitSHA: result.GetSHA()}, nil
}

// FindOpen looks for an open pull request from SourceBranch into TargetBranch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	opts := &github.PullRequestListOptions{
		Base:  pullRequest.Spec.TargetBranch,
		Head:  owner + ":" + pullRequest.Spec.SourceBranch,
		State: "open",
	}

	start := time.Now()
	prs, resp, err := pr.client.PullRequests.List(ctx, owner, repo, opts)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationList, start, resp)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", err)
	}
	if len(prs) == 0 || prs[0] == nil {
		return scms.FindOpenResult{}, nil
	}

	first := prs[0]
	labels := make([]string, 0, len(first.Labels))
	for _, l := range first.Labels {
		if l == nil || l.GetName() == "" {
			continue
		}
		labels = append(labels, l.GetName())
	}

	return scms.FindOpenResult{
		Found:          true,
		ID:             strconv.Itoa(first.GetNumber()),
		CreationTime:   first.GetCreatedAt().Time,
		SCMLabels:      labels,
		LabelsReported: true,
	}, nil
}

// Get fetches a pull request by Status.ID and reports whether it is open, closed or merged.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	number, err := prNumber(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	start := time.Now()
	ghPR, resp, err := pr.client.PullRequests.Get(ctx, owner, repo, number)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationGet, start, resp)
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
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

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
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", host, owner, repo, number), nil
}

// AddLabels ensures the repository labels exist and adds them to the pull request.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	if err := pr.ensureRepositoryLabels(ctx, gitRepo, labels); err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.client.Issues.AddLabelsToIssue(ctx, owner, repo, number, labels)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationAddLabels, start, resp)
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	return nil
}

// RemoveLabels removes each label from the pull request, ignoring labels that are not on it.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, err := pr.getGitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	for _, name := range labels {
		start := time.Now()
		resp, err := pr.client.Issues.RemoveLabelForIssue(ctx, owner, repo, number, name)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationRemoveLabels, start, resp)
		if err != nil {
			if isNotFound(resp) {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", name, err)
		}
	}
	return nil
}

// ensureRepositoryLabels lists all repository labels and creates each name in labelNames that is missing.
func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error {
	owner, repo := gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name

	existing := make(map[string]struct{})
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(l *github.Label) bool {
		if l != nil {
			existing[l.GetName()] = struct{}{}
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

// createRepositoryLabel creates a repository label with the auto-created color. A 422 for a label
// that already exists counts as success.
func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error {
	req := github.CreateIssueLabelRequest{
		Name:  name,
		Color: github.Ptr(scms.AutoCreatedLabelColor),
	}

	start := time.Now()
	_, resp, err := pr.client.Issues.CreateLabel(ctx, owner, repo, req)
	recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationCreateLabel, start, resp)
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
	return fmt.Errorf("failed to create repository label %q: %w", name, err)
}

// repositoryHasLabel pages through repository labels and stops as soon as name is seen.
func (pr *PullRequest) repositoryHasLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) (bool, error) {
	found := false
	err := pr.eachRepositoryLabel(ctx, gitRepo, owner, repo, func(l *github.Label) bool {
		if l != nil && l.GetName() == name {
			found = true
			return true
		}
		return false
	})
	return found, err
}

// eachRepositoryLabel pages through the repository labels, calling visit for each one until it returns true.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error {
	opts := &github.ListOptions{PerPage: labelsPerPage}
	for {
		start := time.Now()
		labels, resp, err := pr.client.Issues.ListLabels(ctx, owner, repo, opts)
		recordPullRequestCall(ctx, gitRepo, metrics.SCMOperationListLabels, start, resp)
		if err != nil {
			return fmt.Errorf("failed to list repository labels: %w", err)
		}
		for _, l := range labels {
			if visit(l) {
				return nil
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return nil
		}
		opts.Page = resp.NextPage
	}
}
