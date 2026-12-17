package forgejo

import (
	"context"
	"fmt"
	"net/url"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	k8sV1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// gitUser is the user name sent with the token for git over HTTPS.
const gitUser = "oauth2"

// GitAuthenticationProvider provides git credentials for Forgejo repositories.
type GitAuthenticationProvider struct {
	scmProvider promoterv1alpha1.GenericScmProvider
	secret      *k8sV1.Secret
	client      *forgejo.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewForgejoGitAuthenticationProvider creates a GitAuthenticationProvider for the given Forgejo ScmProvider and secret.
func NewForgejoGitAuthenticationProvider(scmProvider promoterv1alpha1.GenericScmProvider, secret *k8sV1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(domainOf(scmProvider), *secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Forgejo client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository, or "" when it cannot be parsed.
func (gap GitAuthenticationProvider) GetGitHttpsRepoUrl(repo promoterv1alpha1.GitRepository) string {
	owner, name := "", ""
	if repo.Spec.Forgejo != nil {
		owner, name = repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name
	}
	repoURL := fmt.Sprintf("https://%s/%s/%s.git", domainOf(gap.scmProvider), owner, name)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the token from the secret.
func (gap GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(gap.secret.Data[tokenSecretKey]), nil
}

// GetUser returns the user name used with the token.
func (gap GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return gitUser, nil
}

// domainOf returns the configured Forgejo domain of the ScmProvider.
func domainOf(scmProvider promoterv1alpha1.GenericScmProvider) string {
	if scmProvider == nil || scmProvider.GetSpec().Forgejo == nil {
		return ""
	}
	return scmProvider.GetSpec().Forgejo.Domain
}
