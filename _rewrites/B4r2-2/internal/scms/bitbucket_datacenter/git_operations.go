package bitbucket_datacenter

import (
	"context"
	"fmt"
	"net/url"
	"reflect"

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

// NewBitbucketDataCenterGitAuthenticationProvider creates a new GitAuthenticationProvider for Bitbucket DataCenter.
func NewBitbucketDataCenterGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *corev1.Secret) (*GitAuthenticationProvider, error) {
	if scmProvider == nil || (reflect.ValueOf(scmProvider).Kind() == reflect.Pointer && reflect.ValueOf(scmProvider).IsNil()) {
		return nil, fmt.Errorf("scmProvider %q does not have BitbucketDataCenter configuration", "")
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.BitbucketDataCenter == nil {
		return nil, fmt.Errorf("scmProvider %q does not have BitbucketDataCenter configuration", scmProvider.GetName())
	}
	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
	}, nil
}

// domain returns the Bitbucket DataCenter domain of the provider.
func (g GitAuthenticationProvider) domain() string {
	return dataCenterDomain(g.scmProvider)
}

// secretData returns the value of a key of the secret, or "" when there is no secret.
func (g GitAuthenticationProvider) secretData(key string) string {
	if g.secret == nil {
		return ""
	}
	return string(g.secret.Data[key])
}

// credentialsError is the error returned when the secret has no usable credentials.
func (g GitAuthenticationProvider) credentialsError() error {
	var s corev1.Secret
	if g.secret != nil {
		s = *g.secret
	}
	return missingCredentialsError(s)
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository.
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

// GetToken returns the access token, or the password when the secret has no token.
func (g GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	if token := g.secretData("token"); token != "" {
		return token, nil
	}
	if password := g.secretData("password"); password != "" {
		return password, nil
	}
	return "", g.credentialsError()
}

// GetUser returns a placeholder user when a token is used (git authenticates with the header from GetGitHTTPHeader),
// else the username.
func (g GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	if g.secretData("token") != "" {
		return "x-token-auth", nil
	}
	if username := g.secretData("username"); username != "" {
		return username, nil
	}
	return "", g.credentialsError()
}

// GetGitHTTPHeader returns a Bearer Authorization header scoped to the server when the secret has a token. Bitbucket
// DataCenter rejects a token in basic auth unless it is paired with its owner's user name.
func (g GitAuthenticationProvider) GetGitHTTPHeader(ctx context.Context) (string, string, error) {
	token := g.secretData("token")
	if token == "" {
		return "", "", nil
	}
	return "https://" + g.domain() + "/", "Authorization: Bearer " + token, nil
}
