package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/url"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements scms.GitOperationsProvider and scms.GitHTTPHeaderProvider for Bitbucket
// DataCenter/Server.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *corev1.Secret
}

var (
	_ scms.GitOperationsProvider = &GitAuthenticationProvider{}
	_ scms.GitHTTPHeaderProvider = &GitAuthenticationProvider{}
)

// NewBitbucketDataCenterGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for Bitbucket
// DataCenter/Server.
func NewBitbucketDataCenterGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *corev1.Secret) (*GitAuthenticationProvider, error) {
	if scmProvider.GetSpec().BitbucketDataCenter == nil {
		return nil, fmt.Errorf("scmProvider %q does not have BitbucketDataCenter configuration", scmProvider.GetName())
	}
	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
	}, nil
}

// domain returns the configured Bitbucket DataCenter domain.
func (g GitAuthenticationProvider) domain() string {
	if g.scmProvider == nil || g.scmProvider.GetSpec().BitbucketDataCenter == nil {
		return ""
	}
	return g.scmProvider.GetSpec().BitbucketDataCenter.Domain
}

// secretValue returns a key of the secret's data, or "" when the secret is missing.
func (g GitAuthenticationProvider) secretValue(key string) string {
	if g.secret == nil {
		return ""
	}
	return string(g.secret.Data[key])
}

// secretName returns the secret's name, or "" when the secret is missing.
func (g GitAuthenticationProvider) secretName() string {
	if g.secret == nil {
		return ""
	}
	return g.secret.Name
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL for a Bitbucket DataCenter repository.
func (g GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	project, name := "", ""
	if repo.Spec.BitbucketDataCenter != nil {
		project = repo.Spec.BitbucketDataCenter.Project
		name = repo.Spec.BitbucketDataCenter.Name
	}
	repoURL := fmt.Sprintf("https://%s/scm/%s/%s.git", g.domain(), project, name)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the access token, or the password when the secret uses username/password.
func (g GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if token := g.secretValue("token"); token != "" {
		return token, nil
	}
	if password := g.secretValue("password"); password != "" {
		return password, nil
	}
	return "", missingCredentialsError(g.secretName())
}

// GetUser returns the git user name: a placeholder when a token is used (git authenticates with the header from
// GetGitHTTPHeader), otherwise the secret's username.
func (g GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	if g.secretValue("token") != "" {
		return "x-token-auth", nil
	}
	if username := g.secretValue("username"); username != "" {
		return username, nil
	}
	return "", missingCredentialsError(g.secretName())
}

// GetGitHTTPHeader returns the Bearer Authorization header git must send when the secret holds a token. Bitbucket
// DataCenter rejects a token in basic auth unless it is paired with its owner's user name.
func (g GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	token := g.secretValue("token")
	if token == "" {
		return "", "", nil
	}
	return "https://" + g.domain() + "/", "Authorization: Bearer " + token, nil
}
