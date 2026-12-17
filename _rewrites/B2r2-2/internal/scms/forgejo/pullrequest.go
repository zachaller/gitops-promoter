package forgejo

import (
	"context"
	"errors"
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

// labelPageSize is the page size used when listing repository labels.
const labelPageSize = 50

const (
	// pullRequestPageSize is the page size FindOpen requests.
	pullRequestPageSize = 50
	// maxPullRequestPages bounds FindOpen's walk through the open pull requests.
	maxPullRequestPages = 200
)

// PullRequest implements scms.PullRequestProvider for Forgejo.
type PullRequest struct {
	foregejoClient *forgejo.Client
	k8sClient      k8sClient.Client
	domain         string
}

var _ scms.PullRequestProvider = &PullRequest{}

// NewForgejoPullRequestProvider creates a Forgejo pull request provider.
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

// getRepo resolves the GitRepository referenced by prObj.
func (pr *PullRequest) getRepo(ctx context.Context, prObj promoterv1alpha1.PullRequest) (*promoterv1alpha1.GitRepository, error) {
	return utils.GetGitRepositoryFromObjectKey(ctx, pr.k8sClient, k8sClient.ObjectKey{ //nolint:wrapcheck // callers wrap
		Namespace: prObj.Namespace,
		Name:      prObj.Spec.RepositoryReference.Name,
	})
}

// recordCall records a pull request API call when a response is available.
func recordCall(ctx context.Context, repo *promoterv1alpha1.GitRepository, op metrics.SCMOperation, resp *forgejo.Response, start time.Time) {
	if resp == nil || resp.Response == nil {
		return
	}
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPIPullRequest, op, resp.StatusCode, time.Since(start), nil)
}

// isStatus reports whether resp carries the HTTP status code.
func isStatus(resp *forgejo.Response, code int) bool {
	return resp != nil && resp.Response != nil && resp.StatusCode == code
}

// parsePRID parses a pull request index for Update, Close and Merge.
func parsePRID(id string) (int64, error) {
	index, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to convert PR ID %q to int: %w", id, err)
	}
	return index, nil
}

// Create opens a pull request from head into base and returns its number.
func (pr *PullRequest) Create(ctx context.Context, title, head, base, description string, prObj promoterv1alpha1.PullRequest) (string, error) {
	logger := log.FromContext(ctx)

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
	recordCall(ctx, repo, metrics.SCMOperationCreate, resp, start)
	if err != nil {
		return "", err //nolint:wrapcheck // the SDK error reaches the caller unchanged
	}
	if created == nil {
		return "", errors.New("received nil pull request from Forgejo API")
	}

	logger.V(4).Info("forgejo pull request created", "number", created.Index)
	return strconv.FormatInt(created.Index, 10), nil
}

// Update changes the title and body of the pull request.
func (pr *PullRequest) Update(ctx context.Context, title, description string, prObj promoterv1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}
	index, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, index, forgejo.EditPullRequestOption{
		Title: title,
		Body:  description,
	})
	recordCall(ctx, repo, metrics.SCMOperationUpdate, resp, start)
	if err != nil {
		return err //nolint:wrapcheck // the SDK error reaches the caller unchanged
	}
	return nil
}

// checkOpenPR fetches the pull request and reports whether the caller should stop because it is not open
// (nil error) or could not be read (non-nil error).
func checkOpenPR(ctx context.Context, pr PullRequest, repo *promoterv1alpha1.GitRepository, prID int64) (bool, error) {
	start := time.Now()
	existing, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, prID)
	recordCall(ctx, repo, metrics.SCMOperationGet, resp, start)
	if err != nil {
		return true, fmt.Errorf("failed to get pull request: %w", err)
	}
	if existing == nil {
		return true, errors.New("failed to get pull request: received nil pull request from Forgejo API")
	}
	return existing.State != forgejo.StateOpen, nil
}

// Close closes the pull request. Closing a pull request that is no longer open is a successful no-op.
func (pr *PullRequest) Close(ctx context.Context, prObj promoterv1alpha1.PullRequest) error {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return fmt.Errorf("failed to get git repository from object: %w", err)
	}
	index, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return err
	}

	if stop, err := checkOpenPR(ctx, *pr, repo, index); stop {
		return err
	}

	closed := forgejo.StateClosed
	start := time.Now()
	_, resp, err := pr.foregejoClient.EditPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, index, forgejo.EditPullRequestOption{
		State: &closed,
	})
	recordCall(ctx, repo, metrics.SCMOperationClose, resp, start)
	if err != nil {
		return err //nolint:wrapcheck // the SDK error reaches the caller unchanged
	}
	return nil
}

// Merge merges the pull request with a merge commit at Spec.MergeSha.
func (pr *PullRequest) Merge(ctx context.Context, prObj promoterv1alpha1.PullRequest) (scms.MergeResult, error) {
	repo, err := pr.getRepo(ctx, prObj)
	if err != nil {
		return scms.MergeResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}
	index, err := parsePRID(prObj.Status.ID)
	if err != nil {
		return scms.MergeResult{}, err
	}

	if stop, err := checkOpenPR(ctx, *pr, repo, index); stop {
		return scms.MergeResult{}, err
	}

	start := time.Now()
	merged, resp, err := pr.foregejoClient.MergePullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, index, forgejo.MergePullRequestOption{
		Style:        forgejo.MergeStyleMerge,
		Message:      prObj.Spec.Commit.Message,
		HeadCommitId: prObj.Spec.MergeSha,
	})
	recordCall(ctx, repo, metrics.SCMOperationMerge, resp, start)
	if err != nil {
		return scms.MergeResult{}, err //nolint:wrapcheck // the SDK error reaches the caller unchanged
	}
	if !merged {
		status := ""
		if resp != nil && resp.Response != nil {
			status = resp.Status
		}
		return scms.MergeResult{}, fmt.Errorf("forgejo refused to merge pull request %d: %s", index, status)
	}

	// The merge endpoint returns no body, so the merge commit SHA is not known here.
	return scms.MergeResult{}, nil
}

// FindOpen pages through the open pull requests looking for one from Spec.SourceBranch into Spec.TargetBranch.
func (pr *PullRequest) FindOpen(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.FindOpenResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.FindOpenResult{}, fmt.Errorf("failed to get git repository from object: %w", err)
	}

	for page := 1; ; page++ {
		start := time.Now()
		prs, resp, err := pr.foregejoClient.ListRepoPullRequests(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, forgejo.ListPullRequestsOptions{
			ListOptions: forgejo.ListOptions{Page: page, PageSize: pullRequestPageSize},
			State:       forgejo.StateOpen,
		})
		recordCall(ctx, repo, metrics.SCMOperationList, resp, start)
		if err != nil {
			return scms.FindOpenResult{}, fmt.Errorf("failed to list pull requests (page %d): %w", page, err)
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

		if !hasNextPullRequestPage(resp, len(prs)) {
			return scms.FindOpenResult{}, nil
		}
		if page >= maxPullRequestPages {
			return scms.FindOpenResult{}, fmt.Errorf("no open pull request from %q to %q in the first %d pages of open pull requests",
				pullRequest.Spec.SourceBranch, pullRequest.Spec.TargetBranch, maxPullRequestPages)
		}
	}
}

// hasNextPullRequestPage reports whether another page of open pull requests may follow a page of count items.
func hasNextPullRequestPage(resp *forgejo.Response, count int) bool {
	if count == 0 {
		return false
	}
	if resp != nil && (resp.FirstPage > 0 || resp.PrevPage > 0 || resp.NextPage > 0 || resp.LastPage > 0) {
		return resp.NextPage > 0
	}
	return count >= pullRequestPageSize
}

// Get fetches the pull request by Status.ID and maps its state.
func (pr *PullRequest) Get(ctx context.Context, pullRequest promoterv1alpha1.PullRequest) (scms.GetPullRequestResult, error) {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	index, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to convert PR ID to int: %w", err)
	}

	start := time.Now()
	existing, resp, err := pr.foregejoClient.GetPullRequest(repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name, index)
	recordCall(ctx, repo, metrics.SCMOperationGet, resp, start)
	if err != nil {
		if isStatus(resp, http.StatusNotFound) {
			return scms.GetPullRequestResult{}, nil
		}
		return scms.GetPullRequestResult{}, fmt.Errorf("failed to get pull request: %w", err)
	}
	if existing == nil {
		return scms.GetPullRequestResult{}, nil
	}
	return mapForgejoPullRequestToGetResult(existing), nil
}

// mapForgejoPullRequestToGetResult maps a Forgejo pull request to a GetPullRequestResult.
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

// AddLabels adds labels to the pull request, creating missing repository labels first.
func (pr *PullRequest) AddLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}
	index, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
	if err != nil {
		return fmt.Errorf("failed to convert PR ID to int: %w", err)
	}
	owner, name := repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name

	ids, err := pr.labelIDsForNames(ctx, repo, owner, name, labelNames, true)
	if err != nil {
		return err
	}

	start := time.Now()
	_, resp, err := pr.foregejoClient.AddIssueLabels(owner, name, index, forgejo.IssueLabelsOption{Labels: ids})
	recordCall(ctx, repo, metrics.SCMOperationAddLabels, resp, start)
	if err != nil {
		return fmt.Errorf("failed to add labels to pull request: %w", err)
	}
	return nil
}

// RemoveLabels removes labels from the pull request. Labels unknown to the repository or not on the pull
// request are ignored.
func (pr *PullRequest) RemoveLabels(ctx context.Context, pullRequest promoterv1alpha1.PullRequest, labelNames []string) error {
	repo, err := pr.getRepo(ctx, pullRequest)
	if err != nil {
		return fmt.Errorf("failed to get GitRepository: %w", err)
	}
	index, err := strconv.ParseInt(pullRequest.Status.ID, 10, 64)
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
		resp, err := pr.foregejoClient.DeleteIssueLabel(owner, name, index, id)
		recordCall(ctx, repo, metrics.SCMOperationRemoveLabels, resp, start)
		if err != nil {
			if isStatus(resp, http.StatusNotFound) {
				continue
			}
			return fmt.Errorf("failed to remove label from pull request: %w", err)
		}
	}
	return nil
}

// labelIDsForNames maps label names to repository label IDs, in order. Unknown names are created when
// createMissing is set and skipped otherwise.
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

// createRepoLabelID creates a repository label and returns its ID. When the label already exists (422) the
// existing label's ID is returned.
func (pr *PullRequest) createRepoLabelID(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, owner, repo, name string) (int64, error) {
	start := time.Now()
	label, resp, err := pr.foregejoClient.CreateLabel(owner, repo, forgejo.CreateLabelOption{
		Name:  name,
		Color: scms.AutoCreatedLabelColor,
	})
	recordCall(ctx, gitRepo, metrics.SCMOperationCreateLabel, resp, start)
	if err != nil {
		if isStatus(resp, http.StatusUnprocessableEntity) {
			nameToID, listErr := pr.repoLabelNameToID(owner, repo)
			if listErr != nil {
				return 0, listErr
			}
			if id, ok := nameToID[name]; ok {
				return id, nil
			}
		}
		return 0, fmt.Errorf("failed to create repository label %q: %w", name, err)
	}
	if label == nil {
		return 0, fmt.Errorf("failed to create repository label %q: %w", name, errors.New("received nil label from Forgejo API"))
	}
	return label.ID, nil
}

// repoLabelNameToID returns the repository's labels keyed by name.
func (pr *PullRequest) repoLabelNameToID(owner, repo string) (map[string]int64, error) {
	labels, err := pr.listAllRepoLabels(owner, repo)
	if err != nil {
		return nil, err
	}
	nameToID := make(map[string]int64, len(labels))
	for _, l := range labels {
		if l == nil {
			continue
		}
		if _, ok := nameToID[l.Name]; !ok {
			nameToID[l.Name] = l.ID
		}
	}
	return nameToID, nil
}

// listAllRepoLabels lists every repository label. The labels endpoint sends no Link header, so paging stops
// on a short page.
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
