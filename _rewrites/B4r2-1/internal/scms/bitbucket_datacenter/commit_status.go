package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	corev1 "k8s.io/api/core/v1"
	k8sClient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatus implements the scms.CommitStatusProvider interface for Bitbucket DataCenter.
type CommitStatus struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// buildStatusRequest is the body of a repository build status.
type buildStatusRequest struct {
	State       string `json:"state"`
	Key         string `json:"key"`
	Parent      string `json:"parent"` // the key the Required Builds merge check matches
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

// clientForScmProvider creates a client for the SCM provider's Bitbucket DataCenter domain.
func clientForScmProvider(scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*Client, error) {
	spec := scmProvider.GetSpec()
	if spec == nil || spec.BitbucketDataCenter == nil {
		return nil, fmt.Errorf("scmProvider %q does not have BitbucketDataCenter configuration", scmProvider.GetName())
	}
	client, err := GetClient(spec.BitbucketDataCenter.Domain, secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: %w", err)
	}
	return client, nil
}

// NewBitbucketDataCenterCommitStatusProvider creates a new instance of CommitStatus for Bitbucket DataCenter.
func NewBitbucketDataCenterCommitStatusProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*CommitStatus, error) {
	client, err := clientForScmProvider(scmProvider, secret)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// createCommitURL returns the web URL of a commit.
func createCommitURL(baseURL string, repo *v1alpha1.GitRepository, sha string) string {
	return fmt.Sprintf("%s/projects/%s/repos/%s/commits/%s", baseURL,
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project), url.PathEscape(repo.Spec.BitbucketDataCenter.Name), sha)
}

// Set posts a build status for the commit to the repository builds resource, which the Required Builds merge
// check reads.
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, k8sClient.ObjectKey{
		Namespace: commitStatus.Namespace,
		Name:      commitStatus.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository: %w", err)
	}
	if repo.Spec.BitbucketDataCenter == nil {
		return nil, fmt.Errorf("GitRepository %q does not have BitbucketDataCenter configuration", repo.Name)
	}

	statusURL := commitStatus.Spec.Url
	if statusURL == "" {
		statusURL = createCommitURL(cs.client.baseURL, repo, commitStatus.Spec.Sha)
	}

	body := buildStatusRequest{
		State:       phaseToBuildState(commitStatus.Spec.Phase),
		Key:         commitStatus.Spec.Name,
		Parent:      commitStatus.Spec.Name,
		Name:        commitStatus.Spec.Name,
		URL:         statusURL,
		Description: commitStatus.Spec.Description,
	}
	path := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits/%s/builds",
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project),
		url.PathEscape(repo.Spec.BitbucketDataCenter.Name),
		url.PathEscape(commitStatus.Spec.Sha))

	start := time.Now()
	status, _, err := cs.client.do(ctx, http.MethodPost, path, body)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to set build status: %w", err)
	}
	if status != http.StatusNoContent && status != http.StatusCreated && status != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d when setting build status", status)
	}
	logger.V(4).Info("Set Bitbucket DataCenter build status", "sha", commitStatus.Spec.Sha, "key", commitStatus.Spec.Name, "status", status)

	commitStatus.Status.Phase = commitStatus.Spec.Phase
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	return commitStatus, nil
}
