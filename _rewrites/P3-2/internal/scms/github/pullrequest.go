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

// PullRequest implements scms.PullRequestProvider for GitHub.
type PullRequest struct {
	client    *github.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGithubPullRequestProvider creates a PullRequest provider authenticated as the App installation for org.
func NewGithubPullRequestProvider(ctx context.Context, k8sClient client.Client, scmProvider v1alpha1.GenericScmProvider, secret v1.Secret, org string) (*PullRequest, error) {
	ghClient, _, err := GetClient(ctx, scmProvider, secret, org)
	if err != nil {
		return nil, err
	}
	return &PullRequest{client: ghClient, k8sClient: k8sClient}, nil
}

// gitRepository resolves the GitRepository referenced by the PullRequest.
func (pr *PullRequest) gitRepository(ctx context.Context, pullRequest v1alpha1.PullRequest) (*v1alpha1.GitRepository, string, string, error) {
	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{
		Namespace: pullRequest.Namespace,
		Name:      pullRequest.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if gitRepo == nil {
		return nil, "", "", fmt.Errorf("failed to get GitRepository: %w", errors.New("GitRepository not found"))
	}
	owner, repo := repoCoordinates(gitRepo)
	return gitRepo, owner, repo, nil
}

// repoCoordinates returns the GitHub owner and repository name of gitRepo.
func repoCoordinates(gitRepo *v1alpha1.GitRepository) (string, string) {
	if gitRepo == nil || gitRepo.Spec.GitHub == nil {
		return "", ""
	}
	return gitRepo.Spec.GitHub.Owner, gitRepo.Spec.GitHub.Name
}

// prNumber parses the PR number stored in status.id.
func prNumber(pullRequest v1alpha1.PullRequest) (int, error) {
	n, err := strconv.Atoi(pullRequest.Status.ID)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR number to int: %w", err)
	}
	return n, nil
}

// recordPRCall records a pull request API call when a response exists.
func recordPRCall(ctx context.Context, gitRepo *v1alpha1.GitRepository, op metrics.SCMOperation, start time.Time, resp *github.Response) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, op, resp.StatusCode, time.Since(start), getRateLimitMetrics(resp.Rate))
}

func responseStatus(resp *github.Response) int {
	if resp == nil || resp.Response == nil {
		return 0
	}
	return resp.StatusCode
}

// Create opens a pull request and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, pullRequest v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return "", err
	}

	start := time.Now()
	ghPR, resp, err := pr.client.PullRequests.Create(ctx, owner, repo, github.CreatePullRequest{
		Title: github.Ptr(title),
		Head:  head,
		Base:  base,
		Body:  github.Ptr(description),
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationCreate, start, resp)
	if err != nil {
		return "", err //nolint:wrapcheck // go-github's message is surfaced to callers as is
	}
	if ghPR == nil || ghPR.Number == nil {
		return "", errors.New("GitHub returned empty pull request response")
	}

	logger.V(4).Info("github pull request created", "number", ghPR.GetNumber())
	return strconv.Itoa(ghPR.GetNumber()), nil
}

// Update edits the title and body of a pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, pullRequest v1alpha1.PullRequest) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{
		Title: github.Ptr(title),
		Body:  github.Ptr(description),
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationUpdate, start, resp)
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
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.client.PullRequests.Edit(ctx, owner, repo, number, &github.PullRequest{
		State: github.Ptr("closed"),
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationClose, start, resp)
	if err != nil {
		return err //nolint:wrapcheck // go-github's message is surfaced to callers as is
	}
	return nil
}

// Merge merges a pull request with a merge commit.
func (pr *PullRequest) Merge(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.MergeResult, error) {
	number, err := prNumber(pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return scms.MergeResult{}, err
	}

	start := time.Now()
	result, resp, err := pr.client.PullRequests.Merge(ctx, owner, repo, number, pullRequest.Spec.Commit.Message, &github.PullRequestOptions{
		MergeMethod:        "merge",
		DontDefaultIfBlank: false,
		SHA:                pullRequest.Spec.MergeSha,
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationMerge, start, resp)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // go-github's message is surfaced to callers as is
	}
	return scms.MergeResult{CommitSHA: result.GetSHA()}, nil
}

// FindOpen finds the open pull request from the source branch to the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, err
	}

	start := time.Now()
	prs, resp, err := pr.client.PullRequests.List(ctx, owner, repo, &github.PullRequestListOptions{
		Base:  pullRequest.Spec.TargetBranch,
		Head:  owner + ":" + pullRequest.Spec.SourceBranch,
		State: "open",
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationList, start, resp)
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

// Get fetches a pull request by status.id.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	number, err := prNumber(pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, err
	}

	start := time.Now()
	ghPR, resp, err := pr.client.PullRequests.Get(ctx, owner, repo, number)
	recordPRCall(ctx, gitRepo, metrics.SCMOperationGet, start, resp)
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
	case ghPR.GetState() == "closed":
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest v1alpha1.PullRequest) (string, error) {
	_, owner, repo, err := pr.gitRepository(ctx, pullRequest)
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
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", host, owner, repo, number), nil
}

// AddLabels adds labels to a pull request, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}

	if err := pr.ensureRepositoryLabels(ctx, gitRepo, labels); err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.client.Issues.AddLabelsToIssue(ctx, owner, repo, number, labels)
	recordPRCall(ctx, gitRepo, metrics.SCMOperationAddLabels, start, resp)
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	return nil
}

// RemoveLabels removes labels from a pull request, ignoring labels that are not present.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest v1alpha1.PullRequest, labels []string) error {
	number, err := prNumber(pullRequest)
	if err != nil {
		return err
	}
	gitRepo, owner, repo, err := pr.gitRepository(ctx, pullRequest)
	if err != nil {
		return err
	}

	for _, name := range labels {
		start := time.Now()
		resp, err := pr.client.Issues.RemoveLabelForIssue(ctx, owner, repo, number, name)
		recordPRCall(ctx, gitRepo, metrics.SCMOperationRemoveLabels, start, resp)
		if err != nil {
			if responseStatus(resp) == http.StatusNotFound {
				continue
			}
			return fmt.Errorf("failed to remove label %q from pull request: %w", name, err)
		}
	}
	return nil
}

// ensureRepositoryLabels creates each label in labelNames that does not exist in the repository.
func (pr *PullRequest) ensureRepositoryLabels(ctx context.Context, gitRepo *v1alpha1.GitRepository, labelNames []string) error {
	owner, repo := repoCoordinates(gitRepo)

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

// createRepositoryLabel creates a repository label, tolerating a concurrent creation.
func (pr *PullRequest) createRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo, name string) error {
	start := time.Now()
	_, resp, err := pr.client.Issues.CreateLabel(ctx, owner, repo, github.CreateIssueLabelRequest{
		Name:  name,
		Color: github.Ptr(scms.AutoCreatedLabelColor),
	})
	recordPRCall(ctx, gitRepo, metrics.SCMOperationCreateLabel, start, resp)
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

// repositoryHasLabel reports whether the repository has a label named name.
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

// eachRepositoryLabel pages through the repository labels and calls visit for each until it returns true.
func (pr *PullRequest) eachRepositoryLabel(ctx context.Context, gitRepo *v1alpha1.GitRepository, owner, repo string, visit func(*github.Label) bool) error {
	opts := &github.ListOptions{PerPage: 100}
	for {
		start := time.Now()
		labels, resp, err := pr.client.Issues.ListLabels(ctx, owner, repo, opts)
		recordPRCall(ctx, gitRepo, metrics.SCMOperationListLabels, start, resp)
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
