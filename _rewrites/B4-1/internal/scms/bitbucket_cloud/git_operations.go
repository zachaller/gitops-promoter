package bitbucket_cloud

import (
	"context"
	"errors"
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
	var s v1.Secret
	if secret != nil {
		s = *secret
	}
	client, err := GetClient(s, domainFromScmProvider(scmProvider))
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
	owner, name := "", ""
	if repo.Spec.BitbucketCloud != nil {
		owner = repo.Spec.BitbucketCloud.Owner
		name = repo.Spec.BitbucketCloud.Name
	}
	repoURL := fmt.Sprintf("%s/%s/%s.git", webBaseURL(domainFromScmProvider(bb.scmProvider)), owner, name)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the access token from the secret.
func (bb GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if bb.secret == nil {
		return "", nil
	}
	return string(bb.secret.Data["token"]), nil
}

// GetUser returns the fixed user name Bitbucket Cloud expects with access tokens.
func (GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "x-token-auth", nil
}

// GetClient creates a Bitbucket Cloud SDK client authenticated with the secret's bearer token. A non-empty domain
// sends API requests to https://<domain>/2.0 instead of https://api.bitbucket.org/2.0.
func GetClient(secret v1.Secret, domain string) (*bitbucket.Client, error) {
	token := string(secret.Data["token"])
	if token == "" {
		return nil, errors.New("secret \"" + secret.Name + "\" is missing required data key 'token'")
	}

	var (
		client *bitbucket.Client
		err    error
	)
	if domain == "" {
		client, err = bitbucket.NewOAuthbearerToken(token)
	} else {
		client, err = bitbucket.NewOAuthbearerTokenWithBaseUrlStr(token, apiBaseURL(domain))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create Bitbucket client: %w", err)
	}
	// The SDK creates a plain http.Client whose nil Transport resolves to http.DefaultTransport at request time.
	return client, nil
}
