package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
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

// projectLabelsPageSize is the page size used when listing project labels.
const projectLabelsPageSize = 100

// PullRequest implements scms.PullRequestProvider for GitLab merge requests.
type PullRequest struct {
	client    *gitlab.Client
	k8sClient client.Client
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewGitlabPullRequestProvider creates a GitLab pull request (merge request) provider.
func NewGitlabPullRequestProvider(k8sClient client.Client, secret v1.Secret, domain string) (*PullRequest, error) {
	glClient, err := GetClient(secret, domain)
	if err != nil {
		return nil, err
	}
	return &PullRequest{
		client:    glClient,
		k8sClient: k8sClient,
	}, nil
}

// getRepo resolves the GitRepository referenced by obj.
func (pr *PullRequest) getRepo(ctx context.Context, prObj v1alpha1.PullRequest) (*v1alpha1.GitRepository, error) {
	return utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, client.ObjectKey{ //nolint:wrapcheck // callers wrap
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
}

// recordPullRequestCall records an SCM pull request API call when a response is available.
func recordPullRequestCall(ctx context.Context, repo *v1alpha1.GitRepository, op metrics.SCMOperation, resp *gitlab.Response, start time.Time) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, op, resp.StatusCode, time.Since(start), nil)
	logGitLabRateLimitsIfAvailable(log.FromContext(ctx), repo.Spec.ScmProviderRef.Name, resp)
}

// parseMRID parses a merge request IID for Update, Close and the label methods.
func parseMRID(id string) (int64, error) {
	iid, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to convert MR ID %q to int64: %w", id, err)
	}
	return iid, nil
}

// Create opens a merge request from head into base and returns its IID.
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
	recordPullRequestCall(ctx, repo, metrics.SCMOperationCreate, resp, start)
	if err != nil {
		return "", err //nolint:wrapcheck // GitLab's error reaches the caller unchanged
	}
	if mr == nil {
		return "", errors.New("received nil merge request from GitLab API")
	}

	logger.V(4).Info("gitlab response status", "status", responseStatus(resp))
	return strconv.FormatInt(mr.IID, 10), nil
}

// Update changes the title and description of the merge request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}
	iid, err := parseMRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	opts := &gitlab.UpdateMergeRequestOptions{
		Title:       gitlab.Ptr(title),
		Description: gitlab.Ptr(description),
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, iid, opts, gitlab.WithContext(ctx))
	recordPullRequestCall(ctx, repo, metrics.SCMOperationUpdate, resp, start)
	if err != nil {
		return fmt.Errorf("failed to update merge request: %w", err)
	}
	return nil
}

// Close closes the merge request.
func (pr *PullRequest) Close(ctx context.Context, prObj v1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}
	iid, err := parseMRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	opts := &gitlab.UpdateMergeRequestOptions{
		StateEvent: gitlab.Ptr("close"),
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, iid, opts, gitlab.WithContext(ctx))
	recordPullRequestCall(ctx, repo, metrics.SCMOperationClose, resp, start)
	if err != nil {
		return fmt.Errorf("failed to close merge request: %w", err)
	}
	return nil
}

// Merge accepts the merge request at Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, prObj v1alpha1.PullRequest) (scms.MergeResult, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get repo: %w", err)
	}
	iid, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert MR number to int64: %w", err)
	}

	opts := &gitlab.AcceptMergeRequestOptions{
		AutoMerge:                gitlab.Ptr(false),
		ShouldRemoveSourceBranch: gitlab.Ptr(false),
		Squash:                   gitlab.Ptr(false),
		// Always sent: GitLab refuses the merge when the source branch head moved past it.
		SHA: gitlab.Ptr(prObj.Spec.MergeSha),
	}
	// GitLab rejects an empty merge commit message.
	if prObj.Spec.Commit.Message != "" {
		opts.MergeCommitMessage = gitlab.Ptr(prObj.Spec.Commit.Message)
	}

	start := time.Now()
	mr, resp, err := pr.client.MergeRequests.AcceptMergeRequest(repo.Spec.GitLab.ProjectID, iid, opts, gitlab.WithContext(ctx))
	recordPullRequestCall(ctx, repo, metrics.SCMOperationMerge, resp, start)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // GitLab's status and message reach the caller unchanged
	}

	return scms.MergeResult{CommitSHA: mergedTargetSHA(mr)}, nil
}

// mergedTargetSHA returns the commit the target branch points at after mr was merged.
func mergedTargetSHA(mr *gitlab.MergeRequest) string {
	if mr == nil {
		return ""
	}
	if mr.MergeCommitSHA != "" {
		return mr.MergeCommitSHA
	}
	return mr.SquashCommitSHA
}

// FindOpen looks for an open merge request from Spec.SourceBranch into Spec.TargetBranch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.FindOpenResult, error) {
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
	if resp == nil || resp.Response == nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, -1, time.Since(start), nil)
		return scms.FindOpenResult{}, fmt.Errorf("received nil response from GitLab API: %w", err)
	}
	recordPullRequestCall(ctx, repo, metrics.SCMOperationList, resp, start)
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

// Get fetches the merge request by Status.ID and maps its state.
func (pr *PullRequest) Get(ctx context.Context, pullRequest v1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get repo: %w", err)
	}
	iid, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert MR number to int64: %w", err)
	}

	start := time.Now()
	mr, resp, err := pr.client.MergeRequests.GetMergeRequest(repo.Spec.GitLab.ProjectID, iid, nil, gitlab.WithContext(ctx))
	recordPullRequestCall(ctx, repo, metrics.SCMOperationGet, resp, start)
	if err != nil {
		if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusNotFound {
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
		// GitLab refuses to close a merge request in an archived project, so report it closed and let the
		// controller finish deletion without calling Close.
		archived, err := pr.projectArchived(ctx, repo)
		if err != nil {
			return scms.GetPullRequestResult{}, err
		}
		if archived {
			result.State = v1alpha1.PullRequestClosed
		} else {
			result.State = v1alpha1.PullRequestOpen
		}
	}
	return result, nil
}

// projectArchived reports whether the repository's project (or a group above it) is archived.
func (pr *PullRequest) projectArchived(ctx context.Context, repo *v1alpha1.GitRepository) (bool, error) {
	start := time.Now()
	project, resp, err := pr.client.Projects.GetProject(repo.Spec.GitLab.ProjectID, nil, gitlab.WithContext(ctx))
	if resp != nil && resp.Response != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIProvider, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return false, fmt.Errorf("failed to get project: %w", err)
	}
	return project != nil && project.Archived, nil
}

// GetUrl returns the web URL of the merge request.
func (pr *PullRequest) GetUrl(ctx context.Context, prObj v1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get repo: %w", err)
	}
	return FormatMergeRequestUrl(pr.client, repo.Spec.GitLab, prObj.Status.ID), nil
}

// AddLabels adds labels to the merge request, creating missing project labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error {
	return pr.updateMergeRequestLabels(ctx, prObj, labelNames, true)
}

// RemoveLabels removes labels from the merge request. Labels the merge request does not have are ignored by GitLab.
func (pr *PullRequest) RemoveLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string) error {
	return pr.updateMergeRequestLabels(ctx, prObj, labelNames, false)
}

// updateMergeRequestLabels adds (add=true) or removes labels on the merge request.
func (pr *PullRequest) updateMergeRequestLabels(ctx context.Context, prObj v1alpha1.PullRequest, labelNames []string, add bool) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get repo: %w", err)
	}
	iid, err := parseMRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	labels := gitlab.LabelOptions(slices.Clone(labelNames))
	opts := &gitlab.UpdateMergeRequestOptions{}
	op := metrics.SCMOperationRemoveLabels
	if add {
		if err := pr.ensureProjectLabels(ctx, repo, labelNames); err != nil {
			return err
		}
		opts.AddLabels = &labels
		op = metrics.SCMOperationAddLabels
	} else {
		opts.RemoveLabels = &labels
	}

	start := time.Now()
	_, resp, err := pr.client.MergeRequests.UpdateMergeRequest(repo.Spec.GitLab.ProjectID, iid, opts, gitlab.WithContext(ctx))
	recordPullRequestCall(ctx, repo, op, resp, start)
	if err != nil {
		if add {
			return fmt.Errorf("failed to add labels to merge request: %w", err)
		}
		return fmt.Errorf("failed to remove labels from merge request: %w", err)
	}
	return nil
}

// ensureProjectLabels creates the project labels in labelNames that do not exist yet.
func (pr *PullRequest) ensureProjectLabels(ctx context.Context, repo *v1alpha1.GitRepository, labelNames []string) error {
	projectID := repo.Spec.GitLab.ProjectID

	existing := make(map[string]struct{})
	page := int64(1)
	for {
		labels, resp, err := pr.client.Labels.ListLabels(projectID, &gitlab.ListLabelsOptions{
			ListOptions: gitlab.ListOptions{Page: page, PerPage: projectLabelsPageSize},
		}, gitlab.WithContext(ctx))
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
		start := time.Now()
		_, resp, err := pr.client.Labels.CreateLabel(projectID, &gitlab.CreateLabelOptions{
			Name:  gitlab.Ptr(name),
			Color: gitlab.Ptr(scms.AutoCreatedLabelColorHex),
		}, gitlab.WithContext(ctx))
		recordPullRequestCall(ctx, repo, metrics.SCMOperationCreateLabel, resp, start)
		if err != nil {
			if resp != nil && resp.Response != nil && resp.StatusCode == http.StatusConflict {
				existing[name] = struct{}{}
				continue
			}
			return fmt.Errorf("failed to create project label %q: %w", name, err)
		}
		existing[name] = struct{}{}
	}
	return nil
}

// responseStatus returns the HTTP status line of resp, or "" when there is none.
func responseStatus(resp *gitlab.Response) string {
	if resp == nil || resp.Response == nil {
		return ""
	}
	return strings.TrimSpace(resp.Status)
}
