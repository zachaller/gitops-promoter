package bitbucket_cloud

import (
	"context"
	"fmt"
	"net/url"

	"github.com/ktrysmt/go-bitbucket"
	v1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements the scms.GitOperationsProvider interface for Bitbucket Cloud.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
	client      *bitbucket.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewBitbucketCloudGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for Bitbucket Cloud.
func NewBitbucketCloudGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(*secret, domainFromScmProvider(scmProvider))
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket Cloud Client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL for a Bitbucket Cloud repository.
func (bb GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	repoURL := fmt.Sprintf("%s/%s/%s.git",
		webBaseURL(domainFromScmProvider(bb.scmProvider)),
		repo.Spec.BitbucketCloud.Owner,
		repo.Spec.BitbucketCloud.Name,
	)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the access token from the secret.
func (bb GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(bb.secret.Data["token"]), nil
}

// GetUser returns the fixed user name Bitbucket Cloud expects with access tokens.
func (GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "x-token-auth", nil
}
