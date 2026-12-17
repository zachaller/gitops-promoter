package gitea

import (
	"context"
	"fmt"
	"net/url"

	"code.gitea.io/sdk/gitea"
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	k8sV1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements the scms.GitOperationsProvider interface for Gitea.
type GitAuthenticationProvider struct {
	scmProvider promoterv1alpha1.GenericScmProvider
	secret      *k8sV1.Secret
	client      *gitea.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewGiteaGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for Gitea.
func NewGiteaGitAuthenticationProvider(scmProvider promoterv1alpha1.GenericScmProvider, secret *k8sV1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(scmProvider.GetSpec().Gitea.Domain, *secret)
	if err != nil {
		return nil, fmt.Errorf("failed to create Gitea client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL of a Gitea repository.
func (gap GitAuthenticationProvider) GetGitHttpsRepoUrl(repo promoterv1alpha1.GitRepository) string {
	if repo.Spec.Gitea == nil {
		return ""
	}
	repoUrl := fmt.Sprintf("https://%s/%s/%s.git", gap.scmProvider.GetSpec().Gitea.Domain, repo.Spec.Gitea.Owner, repo.Spec.Gitea.Name)
	if _, err := url.Parse(repoUrl); err != nil {
		return ""
	}
	return repoUrl
}

// GetToken returns the Gitea token stored in the secret.
func (gap GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(gap.secret.Data["token"]), nil
}

// GetUser returns the git user name used with Gitea tokens.
func (gap GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "oauth2", nil
}
