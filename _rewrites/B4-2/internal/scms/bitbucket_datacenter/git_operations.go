package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/url"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements the scms.GitOperationsProvider and scms.GitHTTPHeaderProvider interfaces
// for Bitbucket DataCenter.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *corev1.Secret
}

var (
	_ scms.GitOperationsProvider = &GitAuthenticationProvider{}
	_ scms.GitHTTPHeaderProvider = &GitAuthenticationProvider{}
)

// NewBitbucketDataCenterGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for
// Bitbucket DataCenter.
func NewBitbucketDataCenterGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *corev1.Secret) (*GitAuthenticationProvider, error) {
	if scmProvider.GetSpec().BitbucketDataCenter == nil {
		return nil, fmt.Errorf("scmProvider %q does not have BitbucketDataCenter configuration", scmProvider.GetName())
	}
	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
	}, nil
}

// domain returns the Bitbucket DataCenter domain of the SCM provider.
func (g GitAuthenticationProvider) domain() string {
	return g.scmProvider.GetSpec().BitbucketDataCenter.Domain
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL for a Bitbucket DataCenter repository.
func (g GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	repoURL := fmt.Sprintf("https://%s/scm/%s/%s.git",
		g.domain(),
		repo.Spec.BitbucketDataCenter.Project,
		repo.Spec.BitbucketDataCenter.Name,
	)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the token from the secret, or the password when there is no token.
func (g GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if token := string(g.secret.Data["token"]); token != "" {
		return token, nil
	}
	if password := string(g.secret.Data["password"]); password != "" {
		return password, nil
	}
	return "", missingCredentialsError(*g.secret)
}

// GetUser returns the user name for git authentication. With a token it is a placeholder: git then authenticates
// with the header from GetGitHTTPHeader.
func (g GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	if token := string(g.secret.Data["token"]); token != "" {
		return "x-token-auth", nil
	}
	if username := string(g.secret.Data["username"]); username != "" {
		return username, nil
	}
	return "", missingCredentialsError(*g.secret)
}

// GetGitHTTPHeader returns a Bearer Authorization header scoped to the Bitbucket DataCenter domain when the secret
// holds a token. Bitbucket DataCenter rejects a token sent with basic auth unless it is paired with the user name of
// its owner, so tokens are sent as a header instead.
func (g GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	token := string(g.secret.Data["token"])
	if token == "" {
		return "", "", nil
	}
	return "https://" + g.domain() + "/", "Authorization: Bearer " + token, nil
}
