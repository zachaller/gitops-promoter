package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// labelsPerPage is the page size used when listing project labels.
const labelsPerPage = 100

// PullRequest implements the scms.PullRequestProvider interface for GitLab merge requests.
type PullRequest struct {
	client    *gitlab.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGitlabPullRequestProvider creates a new instance of PullRequest for GitLab.
func NewGitlabPullRequestProvider(k8sClient client.Client, secret v1.Secret, domain string) (*PullRequest, error) {
	client, err := GetClient(secret, domain)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// getRepo resolves the GitRepository referenced by the PullRequest.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	//nolint:wrapcheck // callers wrap with their own context
	return utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{Namespace: prObj.Namespace, Name: prObj.Spec.RepositoryReference.Name})
}

// Create opens a new merge request and returns its IID.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, desc string, prObj v1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	opts := &gitlab.CreateMergeRequestOptions{
		Title:        gitlab.Ptr(title),
		SourceBranch: gitlab.Ptr(head),
		TargetBranch: gitlab.Ptr(base),
		Description:  gitlab.Ptr(desc),
	}

	start := time.Now()
	mr, resp, err := pr.client.MergeRequests.CreateMergeRequest(repo.Spec.GitLab.ProjectID, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		return "", err //nolint:wrapcheck // returned unwrapped so the SCM message reaches the caller
	}

	return strconv.FormatInt(mr.IID, 10), nil
}

// Update changes the title and description of a merge request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}

	mrIID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert MR ID %q to int64: %w", prObj.Status.ID, err)
	}

	opts := &gitlab.UpdateMergeRequestOptions{
		Title:       gitlab.Ptr(title),
		Description: gitlab.Ptr(description),
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, mrIID, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		return fmt.Errorf("failed to update merge request: %w", err)
	}

	return nil
}

// Close closes a merge request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}

	mrIID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert MR ID %q to int64: %w", prObj.Status.ID, err)
	}

	opts := &gitlab.UpdateMergeRequestOptions{
		StateEvent: gitlab.Ptr("close"),
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, mrIID, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		return fmt.Errorf("failed to close merge request: %w", err)
	}

	return nil
}

// Merge accepts a merge request, requiring its source branch head to equal Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	mrIID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert MR number to int64: %w", err)
	}

	opts := &gitlab.AcceptMergeRequestOptions{
		AutoMerge:                gitlab.Ptr(false),
		ShouldRemoveSourceBranch: gitlab.Ptr(false),
		Squash:                   gitlab.Ptr(false),
		// Always sent, even when empty: GitLab then refuses the merge instead of merging an unexpected head.
		SHA: gitlab.Ptr(prObj.Spec.MergeSha),
	}
	if prObj.Spec.Commit.Message != "" {
		// GitLab rejects an empty merge commit message, so it is only sent when set.
		opts.MergeCommitMessage = gitlab.Ptr(prObj.Spec.Commit.Message)
	}

	start := time.Now()
	mr, resp, err := pr.client.MergeRequests.AcceptMergeRequest(repo.Spec.GitLab.ProjectID, mrIID, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // returned unwrapped so the SCM status and message reach the caller
	}

	return scms.MergeResult{CommitSHA: mergedTargetSHA(mr)}, nil
}

// mergedTargetSHA returns the SHA the target branch points at after the merge request was merged.
func mergedTargetSHA(mr *gitlab.MergeRequest) string {
	if mr == nil {
		return ""
	}
	if mr.MergeCommitSHA != "" {
		return mr.MergeCommitSHA
	}
	return mr.SquashCommitSHA
}

// FindOpen looks for an open merge request from the source branch into the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Finding Open Pull Request")

	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	opts := &gitlab.ListProjectMergeRequestsOptions{
		SourceBranch: gitlab.Ptr(pullRequest.Spec.SourceBranch),
		TargetBranch: gitlab.Ptr(pullRequest.Spec.TargetBranch),
		State:        gitlab.Ptr("opened"),
	}

	start := time.Now()
	mrs, resp, err := pr.client.MergeRequests.ListProjectMergeRequests(repo.Spec.GitLab.ProjectID, opts, gitlab.WithContext(ctx))
	if resp == nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, -1, time.Since(start), nil)
		return scms.FindOpenResult{}, fmt.Errorf("received nil response from GitLab API: %w", err)
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, resp.StatusCode, time.Since(start), nil)
	logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", err)
	}

	if len(mrs) == 0 || mrs[0] == nil {
		return scms.FindOpenResult{}, nil
	}

	mr := mrs[0]
	result := scms.FindOpenResult{
		Found:          true,
		ID:             strconv.FormatInt(mr.IID, 10),
		SCMLabels:      slices.Clone([]string(mr.Labels)),
		LabelsReported: true,
	}
	if mr.CreatedAt != nil {
		result.CreationTime = *mr.CreatedAt
	}
	return result, nil
}

// Get fetches a merge request by its IID and reports whether it is open, closed or merged.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Getting merge request by ID")

	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get repo: %w", err)
	}

	mrIID, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert MR number to int64: %w", err)
	}

	start := time.Now()
	mr, resp, err := pr.client.MergeRequests.GetMergeRequest(repo.Spec.GitLab.ProjectID, mrIID, nil, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get merge request: %w", err)
	}
	if mr == nil {
		return scms.GetPullRequestResult{}, nil
	}

	result := scms.GetPullRequestResult{Found: true}
	switch mr.State {
	case "merged":
		result.State = v1alpha1.PullRequestMerged
		result.MergedTargetSHA = mergedTargetSHA(mr)
		if mr.MergedAt != nil {
			result.MergedAt = *mr.MergedAt
		}
	case "closed":
		result.State = v1alpha1.PullRequestClosed
	default:
		result.State = v1alpha1.PullRequestOpen
	}
	return result, nil
}

// GetUrl returns the web URL of the merge request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get repo: %w", err)
	}

	return FormatMergeRequestUrl(pr.client, repo.Spec.GitLab, prObj.Status.ID), nil
}

// AddLabels adds labels to a merge request, creating missing project labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error {
	return pr.updateMergeRequestLabels(ctx, prObj, labelNames, true)
}

// RemoveLabels removes labels from a merge request. Labels the merge request does not carry are ignored by GitLab.
func (pr *PullRequest) RemoveLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error {
	return pr.updateMergeRequestLabels(ctx, prObj, labelNames, false)
}

// updateMergeRequestLabels adds (add=true) or removes (add=false) labels on a merge request.
func (pr *PullRequest) updateMergeRequestLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string, add bool) error {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}

	mrIID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert MR ID %q to int64: %w", prObj.Status.ID, err)
	}

	labels := gitlab.LabelOptions(slices.Clone(labelNames))
	opts := &gitlab.UpdateMergeRequestOptions{}
	operation := metrics.SCMOperationRemoveLabels
	if add {
		if err := pr.ensureProjectLabels(ctx, repo, labelNames); err != nil {
			return err
		}
		opts.AddLabels = &labels
		operation = metrics.SCMOperationAddLabels
	} else {
		opts.RemoveLabels = &labels
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, mrIID, opts, gitlab.WithContext(ctx))
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, operation, resp.StatusCode, time.Since(start), nil)
		logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
	}
	if err != nil {
		if add {
			return fmt.Errorf("failed to add labels to merge request: %w", err)
		}
		return fmt.Errorf("failed to remove labels from merge request: %w", err)
	}

	return nil
}

// ensureProjectLabels creates the project labels among labelNames that do not exist yet.
func (pr *PullRequest) ensureProjectLabels(ctx context.Context, repo *v1alpha1.GitRepository, labelNames []string) error {
	logger := log.FromContext(ctx)
	projectID := repo.Spec.GitLab.ProjectID

	existing := map[string]struct{}{}
	page := int64(1)
	for {
		opts := &gitlab.ListLabelsOptions{ListOptions: gitlab.ListOptions{Page: page, PerPage: labelsPerPage}}
		labels, resp, err := pr.client.Labels.ListLabels(projectID, opts, gitlab.WithContext(ctx))
		if err != nil {
			return fmt.Errorf("failed to list project labels: %w", err)
		}
		for _, l := range labels {
			if l != nil {
				existing[l.Name] = struct{}{}
			}
		}
		if resp == nil || resp.CurrentPage >= resp.TotalPages || resp.NextPage == 0 {
			break
		}
		page = resp.NextPage
	}

	for _, name := range labelNames {
		if _, ok := existing[name]; ok {
			continue
		}
		opts := &gitlab.CreateLabelOptions{
			Name:  gitlab.Ptr(name),
			Color: gitlab.Ptr(scms.AutoCreatedLabelColorHex),
		}
		start := time.Now()
		_, resp, err := pr.client.Labels.CreateLabel(projectID, opts, gitlab.WithContext(ctx))
		if resp != nil {
			metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreateLabel, resp.StatusCode, time.Since(start), nil)
			logGitLabRateLimitsIfAvailable(logger, "gitlab", resp)
		}
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusConflict {
				existing[name] = struct{}{}
				continue
			}
			return fmt.Errorf("failed to create project label %q: %w", name, err)
		}
		existing[name] = struct{}{}
	}

	return nil
}
