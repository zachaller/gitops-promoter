package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/url"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements scms.GitOperationsProvider and scms.GitHTTPHeaderProvider for
// Bitbucket DataCenter.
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

// domain returns the configured Bitbucket DataCenter domain.
func (g GitAuthenticationProvider) domain() string {
	if g.scmProvider == nil || g.scmProvider.GetSpec().BitbucketDataCenter == nil {
		return ""
	}
	return g.scmProvider.GetSpec().BitbucketDataCenter.Domain
}

// secretData returns the value of a key of the secret, "" when absent.
func (g GitAuthenticationProvider) secretData(key string) string {
	if g.secret == nil {
		return ""
	}
	return string(g.secret.Data[key])
}

// secretName returns the secret's name for error messages.
func (g GitAuthenticationProvider) secretName() string {
	if g.secret == nil {
		return ""
	}
	return g.secret.Name
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of a Bitbucket DataCenter repository.
func (g GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	if repo.Spec.BitbucketDataCenter == nil {
		return ""
	}
	repoURL := fmt.Sprintf("https://%s/scm/%s/%s.git", g.domain(), repo.Spec.BitbucketDataCenter.Project, repo.Spec.BitbucketDataCenter.Name)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the access token, or the password when no token is set.
func (g GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if token := g.secretData("token"); token != "" {
		return token, nil
	}
	if password := g.secretData("password"); password != "" {
		return password, nil
	}
	return "", missingCredentialsError(g.secretName())
}

// GetUser returns a placeholder user when a token is used (git sends the token in a header, see
// GetGitHTTPHeader), else the username.
func (g GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	if g.secretData("token") != "" {
		return "x-token-auth", nil
	}
	if username := g.secretData("username"); username != "" {
		return username, nil
	}
	return "", missingCredentialsError(g.secretName())
}

// GetGitHTTPHeader returns a bearer Authorization header scoped to the Bitbucket DataCenter host when a token is
// used. Bitbucket DataCenter rejects a token sent with basic auth unless it is paired with its owner's user name.
func (g GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	token := g.secretData("token")
	if token == "" {
		return "", "", nil
	}
	return "https://" + g.domain() + "/", "Authorization: Bearer " + token, nil
}
