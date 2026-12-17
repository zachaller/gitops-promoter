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

// CommitStatus implements the scms.CommitStatusProvider interface for Bitbucket DataCenter/Server.
type CommitStatus struct {
	client    *Client
	k8sClient k8sClient.Client
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// buildStatusRequest is the body of a repository build status request.
type buildStatusRequest struct {
	State       string `json:"state"`
	Key         string `json:"key"`
	Parent      string `json:"parent"` // the key the Required Builds merge check matches
	Name        string `json:"name"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

// newClientForProvider creates a Client from the provider's BitbucketDataCenter domain.
func newClientForProvider(scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*Client, error) {
	spec := scmProvider.GetSpec()
	if spec.BitbucketDataCenter == nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: scmProvider %q does not have BitbucketDataCenter configuration", scmProvider.GetName())
	}
	client, err := GetClient(spec.BitbucketDataCenter.Domain, secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: %w", err)
	}
	return client, nil
}

// NewBitbucketDataCenterCommitStatusProvider creates a new instance of CommitStatus for Bitbucket DataCenter/Server.
func NewBitbucketDataCenterCommitStatusProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*CommitStatus, error) {
	client, err := newClientForProvider(scmProvider, secret)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{
		client:    client,
		k8sClient: k8sClient,
	}, nil
}

// createCommitURL builds the web URL of a commit.
func createCommitURL(baseURL string, repo *v1alpha1.GitRepository, sha string) string {
	project, name := "", ""
	if repo != nil && repo.Spec.BitbucketDataCenter != nil {
		project = repo.Spec.BitbucketDataCenter.Project
		name = repo.Spec.BitbucketDataCenter.Name
	}
	return fmt.Sprintf("%s/projects/%s/repos/%s/commits/%s", baseURL, url.PathEscape(project), url.PathEscape(name), sha)
}

// Set creates a build status on the commit through the repository builds resource, so the Required Builds merge
// check sees it.
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)
	logger.Info("Setting Commit Phase")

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

	sha := commitStatus.Spec.Sha
	statusURL := commitStatus.Spec.Url
	if statusURL == "" {
		statusURL = createCommitURL(cs.client.baseURL, repo, sha)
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
		url.PathEscape(sha))

	start := time.Now()
	status, respBody, err := cs.client.do(ctx, http.MethodPost, path, body)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusForMetrics(status), time.Since(start), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to set build status: %w", err)
	}
	switch status {
	case http.StatusNoContent, http.StatusCreated, http.StatusOK:
	default:
		logger.V(4).Info("unexpected Bitbucket DataCenter build status response", "status", status, "body", string(respBody))
		return nil, fmt.Errorf("unexpected status code %d when setting build status", status)
	}

	commitStatus.Status.Phase = commitStatus.Spec.Phase
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	return commitStatus, nil
}
