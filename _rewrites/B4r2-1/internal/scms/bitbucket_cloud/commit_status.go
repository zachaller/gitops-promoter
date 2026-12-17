package bitbucket_cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/ktrysmt/go-bitbucket"
	v1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatus implements the scms.CommitStatusProvider interface for Bitbucket Cloud.
type CommitStatus struct {
	client    *bitbucket.Client
	k8sClient client.Client
	domain    string
}

var _ scms.CommitStatusProvider = &CommitStatus{}

// maxKeyFieldLength is Bitbucket's limit for the build status key.
const maxKeyFieldLength = 40

// NewBitbucketCloudCommitStatusProvider creates a new instance of CommitStatus for Bitbucket Cloud.
func NewBitbucketCloudCommitStatusProvider(k8sClient client.Client, secret v1.Secret, domain string) (*CommitStatus, error) {
	bbClient, err := GetClient(secret, domain)
	if err != nil {
		return nil, err
	}
	return &CommitStatus{
		client:    bbClient,
		k8sClient: k8sClient,
		domain:    domain,
	}, nil
}

// Set creates a build status on the commit and records the resulting phase on the CommitStatus.
func (cs *CommitStatus) Set(ctx context.Context, commitStatus *v1alpha1.CommitStatus) (*v1alpha1.CommitStatus, error) {
	logger := log.FromContext(ctx)
	logger.V(4).Info("Setting Bitbucket Cloud build status", "sha", commitStatus.Spec.Sha, "name", commitStatus.Spec.Name)

	repo, err := utils.GetGitRepositoryFromObjectKey(ctx, cs.k8sClient, client.ObjectKey{
		Namespace: commitStatus.Namespace,
		Name:      commitStatus.Spec.RepositoryReference.Name,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get repo: %w", err)
	}
	if repo.Spec.BitbucketCloud == nil {
		return nil, fmt.Errorf("GitRepository %q does not have BitbucketCloud configuration", repo.Name)
	}

	statusURL := commitStatus.Spec.Url
	if statusURL == "" {
		statusURL = createCommitURL(cs.domain, repo, commitStatus.Spec.Sha)
	}

	commitOpts := (&bitbucket.CommitsOptions{
		Owner:    repo.Spec.BitbucketCloud.Owner,
		RepoSlug: repo.Spec.BitbucketCloud.Name,
		Revision: commitStatus.Spec.Sha,
	}).WithContext(ctx)
	statusOpts := &bitbucket.CommitStatusOptions{
		Key:         utils.TruncateString(commitStatus.Spec.Name, maxKeyFieldLength),
		Url:         statusURL,
		State:       phaseToBuildState(commitStatus.Spec.Phase),
		Description: commitStatus.Spec.Description,
	}

	start := time.Now()
	response, err := cs.client.Repositories.Commits.CreateCommitStatus(commitOpts, statusOpts)
	metrics.RecordSCMCall(ctx, repo, metrics.SCMAPICommitStatus, metrics.SCMOperationCreate, parseErrorStatusCode(err, http.StatusCreated), time.Since(start), nil)
	if err != nil {
		return nil, wrapSDKError("failed to create status", err)
	}

	responseMap, ok := response.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected response type from Bitbucket API: %T", response)
	}
	state, ok := responseMap["state"].(string)
	if !ok {
		return nil, errors.New("state field missing or invalid type in Bitbucket API response")
	}

	commitStatus.Status.Phase = buildStateToPhase(state)
	commitStatus.Status.Sha = commitStatus.Spec.Sha
	return commitStatus, nil
}
