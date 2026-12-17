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

// GitAuthenticationProvider implements the scms.GitOperationsProvider interface for Forgejo.
type GitAuthenticationProvider struct {
	scmProvider promoterv1alpha1.GenericScmProvider
	secret      *k8sV1.Secret
	client      *forgejo.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewForgejoGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for Forgejo.
func NewForgejoGitAuthenticationProvider(scmProvider promoterv1alpha1.GenericScmProvider, secret *k8sV1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(scmProvider.GetSpec().Forgejo.Domain, *secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Forgejo client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL of a Forgejo repository.
func (gap GitAuthenticationProvider) GetGitHttpsRepoUrl(repo promoterv1alpha1.GitRepository) string {
	if repo.Spec.Forgejo == nil {
		return ""
	}
	repoUrl := fmt.Sprintf("https://%s/%s/%s.git", gap.scmProvider.GetSpec().Forgejo.Domain, repo.Spec.Forgejo.Owner, repo.Spec.Forgejo.Name)
	if _, err := url.Parse(repoUrl); err != nil {
		return ""
	}
	return repoUrl
}

// GetToken returns the Forgejo token stored in the secret.
func (gap GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(gap.secret.Data["token"]), nil
}

// GetUser returns the git user name used with Forgejo tokens.
func (gap GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "oauth2", nil
}
