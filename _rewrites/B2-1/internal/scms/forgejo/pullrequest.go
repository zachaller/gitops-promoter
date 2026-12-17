package forgejo

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	k8sV1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// labelPageSize is the page size used when listing repository labels. Forgejo's labels endpoint sends no Link
// header, so a page shorter than this ends the listing.
const labelPageSize = 50

// PullRequest implements the scms.PullRequestProvider interface for Forgejo.
type PullRequest struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
	domain         string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewForgejoPullRequestProvider creates a new instance of PullRequest for Forgejo.
func NewForgejoPullRequestProvider(k8sClient k8sClient.Client, secret k8sV1.Secret, domain string) (*PullRequest, error) {
	client, err := GetClient(domain, secret)
	if err != nil {
		return nil, err
	}

	return &PullRequest{
		foregejoClient: client,
		k8sClient:      k8sClient,
		domain:         domain,
	}, nil
}

// getRepo resolves the GitRepository referenced by the PullRequest.
func (pr *PullRequest) getRepo(ctx context.Context, prObj promoterv1alpha1.PullRequest) (*promoterv1alpha1.GitRepository, error) {
	//nolint:wrapcheck // callers wrap with their own context
	return utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{Namespace: prObj.Namespace, Name: prObj.Spec.RepositoryReference.Name})
}

// Create opens a new pull request and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj promoterv1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return "", fmt.Errorf("failed to get git repository from object: %w", err)
	}

	start := time.Now()
	created, resp, err := pr.foregejoClient.CreatePullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, forgejo.CreatePullRequestOption{
		Head:  head,
		Base:  base,
		Title: title,
		Body:  description,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreate, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return "", err //nolint:wrapcheck // returned unwrapped so the SCM message reaches the caller
	}

	return strconv.FormatInt(created.Index, 10), nil
}

// Update changes the title and body of a pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj promoterv1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, forgejo.EditPullRequestOption{
		Title: title,
		Body:  description,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationUpdate, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // returned unwrapped so the SCM message reaches the caller
	}

	return nil
}

// checkOpenPR fetches the pull request and reports whether the caller should stop because it is not open.
// On a lookup error it returns (true, err).
func checkOpenPR(ctx context.Context, pr PullRequest, repo *promoterv1alpha1.GitRepository, prID int64) (bool, error) {
	start := time.Now()
	existing, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return true, fmt.Errorf("failed to get pull request: %w", err)
	}
	if existing == nil {
		return true, nil
	}
	return existing.State != forgejo.StateOpen, nil
}

// Close closes a pull request. Closing a pull request that is no longer open is a successful no-op.
func (pr *PullRequest) Close(ctx context.Context, prObj promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	stop, err := checkOpenPR(ctx, *pr, repo, prID)
	if stop {
		if err == nil {
			logger.V(4).Info("Pull request is not open, nothing to close", "id", prID)
		}
		return err
	}

	closed := forgejo.StateClosed
	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, forgejo.EditPullRequestOption{
		State: &closed,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationClose, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return err //nolint:wrapcheck // returned unwrapped so the SCM message reaches the caller
	}

	return nil
}

// Merge merges an open pull request with a merge commit, requiring its head to equal Spec.MergeSha.
// A pull request that is no longer open is left alone.
func (pr *PullRequest) Merge(ctx context.Context, prObj promoterv1alpha1.PullRequest) (scms.MergeResult, error) {
	logger := log.FromContext(ctx)

	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}

	prID, err := strconv.ParseInt(prObj.Status.ID, 10, 64)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to convert PR ID %q to int: %w", prObj.Status.ID, err)
	}

	stop, err := checkOpenPR(ctx, *pr, repo, prID)
	if stop {
		if err == nil {
			logger.V(4).Info("Pull request is not open, not merging", "id", prID)
		}
		return scms.MergeResult{}, err
	}

	start := time.Now()
	merged, resp, err := pr.foregejoClient.MergePullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID, forgejo.MergePullRequestOption{
		Style:        forgejo.MergeStyleMerge,
		Message:      prObj.Spec.Commit.Message,
		HeadCommitId: prObj.Spec.MergeSha,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationMerge, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // returned unwrapped so the SCM message reaches the caller
	}
	if !merged {
		status := ""
		if resp != nil {
			status = resp.Status
		}
		return scms.MergeResult{}, fmt.Errorf("forgejo refused to merge pull request %d: %s", prID, status)
	}

	// The merge endpoint returns no body, so the merge commit SHA is recovered later through Get.
	return scms.MergeResult{}, nil
}

// FindOpen looks for an open pull request from the source branch into the target branch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.FindOpenResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Finding Open Pull Request")

	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}

	start := time.Now()
	prs, resp, err := pr.foregejoClient.ListRepoPullRequests(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, forgejo.ListPullRequestsOptions{
		State: forgejo.StateOpen,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationList, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests: %w", err)
	}

	for _, p := range prs {
		if p == nil || p.Head == nil || p.Base == nil {
			continue
		}
		if p.Head.Name != pullRequest.Spec.SourceBranch || p.Base.Name != pullRequest.Spec.TargetBranch {
			continue
		}
		labels := make([]string, 0, len(p.Labels))
		for _, l := range p.Labels {
			if l != nil {
				labels = append(labels, l.Name)
			}
		}
		result := scms.FindOpenResult{
			Found:          true,
			ID:             strconv.FormatInt(p.Index, 10),
			SCMLabels:      labels,
			LabelsReported: true,
		}
		if p.Created != nil {
			result.CreationTime = *p.Created
		}
		return result, nil
	}

	return scms.FindOpenResult{}, nil
}

// Get fetches a pull request by number and reports whether it is open, closed or merged.
func (pr *PullRequest) Get(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Getting pull request by ID")

	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prID, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	start := time.Now()
	existing, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID)
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationGet, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	if existing == nil {
		return scms.GetPullRequestResult{}, nil
	}

	return mapForgejoPullRequestToGetResult(existing), nil
}

// mapForgejoPullRequestToGetResult converts a Forgejo pull request to the provider-neutral Get result.
func mapForgejoPullRequestToGetResult(existingPR *forgejo.PullRequest) scms.GetPullRequestResult {
	result := scms.GetPullRequestResult{Found: true}
	switch {
	case existingPR.HasMerged:
		result.State = promoterv1alpha1.PullRequestMerged
		if existingPR.MergedCommitID != nil {
			result.MergedTargetSHA = *existingPR.MergedCommitID
		}
		if existingPR.Merged != nil {
			result.MergedAt = *existingPR.Merged
		}
	case existingPR.State == forgejo.StateClosed:
		result.State = promoterv1alpha1.PullRequestClosed
	default:
		result.State = promoterv1alpha1.PullRequestOpen
	}
	return result
}

// GetUrl returns the web URL of the pull request.
func (pr *PullRequest) GetUrl(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (string, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return "", fmt.Errorf("failed to get GitRepository: %w", err)
	}

	return fmt.Sprintf("https://%s/%s/%s/pulls/%s", pr.domain, repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, pullRequest.Status.ID), nil
}

// AddLabels adds labels to a pull request, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prID, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	owner, name := repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name
	ids, err := pr.labelIDsForNames(ctx, repo, owner, name, labelNames, true)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.AddIssueLabels(owner, name, prID, forgejo.IssueLabelsOption{Labels: ids})
	if resp != nil {
		metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationAddLabels, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}

	return nil
}

// RemoveLabels removes labels from a pull request. Names unknown to the repository are skipped.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}

	prID, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	owner, name := repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name
	ids, err := pr.labelIDsForNames(ctx, repo, owner, name, labelNames, false)
	if err != nil {
		return err
	}

	for _, id := range ids {
		start := time.Now()
		resp, err := pr.foregejoClient.DeleteIssueLabel(owner, name, prID, id)
		if resp != nil {
			metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, metrics.SCMOperationRemoveLabels, resp.StatusCode, time.Since(start), nil)
		}
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				continue
			}
			return fmt.Errorf("failed to remove label from pull request: %w", err)
		}
	}

	return nil
}

// labelIDsForNames resolves label names to repository label IDs, in order. With createMissing, labels the
// repository does not have yet are created; otherwise they are skipped.
func (pr *PullRequest) labelIDsForNames(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo string, labelNames []string, createMissing bool) ([]int64, error) {
	nameToID, err := pr.repoLabelNameToID(owner, repo)
	if err != nil {
		return nil, err
	}

	ids := make([]int64, 0, len(labelNames))
	for _, name := range labelNames {
		if id, ok := nameToID[name]; ok {
			ids = append(ids, id)
			continue
		}
		if !createMissing {
			continue
		}
		id, err := pr.createRepoLabelID(ctx, gitRepo, owner, repo, name)
		if err != nil {
			return nil, err
		}
		nameToID[name] = id
		ids = append(ids, id)
	}
	return ids, nil
}

// createRepoLabelID creates a repository label and returns its ID. When the label already exists (422), the
// existing label's ID is returned instead.
func (pr *PullRequest) createRepoLabelID(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo, name string) (int64, error) {
	start := time.Now()
	label, resp, err := pr.foregejoClient.CreateLabel(owner, repo, forgejo.CreateLabelOption{
		Name:  name,
		Color: scms.AutoCreatedLabelColor,
	})
	if resp != nil {
		metrics.RecordSCMCall(ctx, gitRepo, metrics.SCMAPIPullRequest, metrics.SCMOperationCreateLabel, resp.StatusCode, time.Since(start), nil)
	}
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity {
			nameToID, listErr := pr.repoLabelNameToID(owner, repo)
			if listErr == nil {
				if id, ok := nameToID[name]; ok {
					return id, nil
				}
			}
		}
		return 0, fmt.Errorf("failed to create repository label %q: %w", name, err)
	}
	if label == nil {
		return 0, fmt.Errorf("failed to create repository label %q: empty response", name)
	}
	return label.ID, nil
}

// repoLabelNameToID maps every repository label name to its ID.
func (pr *PullRequest) repoLabelNameToID(owner, repo string) (map[string]int64, error) {
	labels, err := pr.listAllRepoLabels(owner, repo)
	if err != nil {
		return nil, err
	}
	nameToID := make(map[string]int64, len(labels))
	for _, l := range labels {
		if l != nil {
			nameToID[l.Name] = l.ID
		}
	}
	return nameToID, nil
}

// listAllRepoLabels lists every label of the repository. Forgejo sends no Link header on label lists, so the
// listing stops on a page shorter than labelPageSize (or on the last page when the SDK knows it).
func (pr *PullRequest) listAllRepoLabels(owner, repo string) ([]*forgejo.Label, error) {
	var all []*forgejo.Label
	for page := 1; ; page++ {
		labels, resp, err := pr.foregejoClient.ListRepoLabels(owner, repo, forgejo.ListLabelsOptions{
			ListOptions: forgejo.ListOptions{Page: page, PageSize: labelPageSize},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to list repository labels: %w", err)
		}
		all = append(all, labels...)
		if len(labels) < labelPageSize {
			break
		}
		if resp != nil && resp.LastPage > 0 && page >= resp.LastPage {
			break
		}
	}
	return all, nil
}
