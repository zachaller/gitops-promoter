package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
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

// NewBitbucketDataCenterCommitStatusProvider creates a new CommitStatus provider for Bitbucket DataCenter.
func NewBitbucketDataCenterCommitStatusProvider(k8sClient k8sClient.Client, scmProvider v1alpha1.GenericScmProvider, secret corev1.Secret) (*CommitStatus, error) {
	client, err := GetClient(dataCenterDomain(scmProvider), secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket DataCenter client: %w", err)
	}
	return &CommitStatus{client: client, k8sClient: k8sClient}, nil
}

// dataCenterDomain returns the Bitbucket DataCenter domain of the provider, or "" when it is not configured.
func dataCenterDomain(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	if v := reflect.ValueOf(scmProvider); v.Kind() == reflect.Pointer && v.IsNil() {
		return ""
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.BitbucketDataCenter == nil {
		return ""
	}
	return spec.BitbucketDataCenter.Domain
}

// createCommitURL returns the web URL of a commit.
func createCommitURL(baseURL string, repo *v1alpha1.GitRepository, sha string) string {
	project, name := "", ""
	if repo != nil && repo.Spec.BitbucketDataCenter != nil {
		project = repo.Spec.BitbucketDataCenter.Project
		name = repo.Spec.BitbucketDataCenter.Name
	}
	return fmt.Sprintf("%s/projects/%s/repos/%s/commits/%s", baseURL, url.PathEscape(project), url.PathEscape(name), sha)
}

// Set creates or updates the repository build status of the commit.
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

	path := fmt.Sprintf("/rest/api/1.0/projects/%s/repos/%s/commits/%s/builds",
		url.PathEscape(repo.Spec.BitbucketDataCenter.Project),
		url.PathEscape(repo.Spec.BitbucketDataCenter.Name),
		url.PathEscape(commitStatus.Spec.Sha))
	body := buildStatusRequest{
		State:       phaseToBuildState(commitStatus.Spec.Phase),
		Key:         commitStatus.Spec.Name,
		Parent:      commitStatus.Spec.Name,
		Name:        commitStatus.Spec.Name,
		URL:         statusURL,
		Description: commitStatus.Spec.Description,
	}

	start := time.Now()
	status, respBody, err := cs.client.do(ctx, http.MethodPost, path, body)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, statusOr500(status), time.Since(start), nil)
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
