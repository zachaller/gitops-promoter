package gitlab

import (
	"context"
	"fmt"
	"net/url"

	gitlab "gitlab.com/gitlab-org/api/client-go"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// gitUser is the user name GitLab accepts together with an access token for git over HTTPS.
const gitUser = "oauth2"

// GitAuthenticationProvider provides git credentials for GitLab repositories.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
	client      *gitlab.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewGitlabGitAuthenticationProvider creates a GitAuthenticationProvider for the given GitLab ScmProvider and secret.
func NewGitlabGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(*secret, domainOf(scmProvider))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitLab Client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl returns the HTTPS clone URL of the repository, or "" when it cannot be parsed.
func (gl GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	namespace, name := "", ""
	if repo.Spec.GitLab != nil {
		namespace, name = repo.Spec.GitLab.Namespace, repo.Spec.GitLab.Name
	}

	host := "gitlab.com"
	if domain := domainOf(gl.scmProvider); domain != "" {
		host = domain
	}

	repoURL := fmt.Sprintf("https://%s/%s/%s.git", host, namespace, name)
	if _, err := url.Parse(repoURL); err != nil {
		return ""
	}
	return repoURL
}

// GetToken returns the access token from the secret.
func (gl GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(gl.secret.Data[tokenSecretKey]), nil
}

// GetUser returns the user name used with the access token.
func (gl GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return gitUser, nil
}

// domainOf returns the configured GitLab domain of the ScmProvider, or "" for gitlab.com.
func domainOf(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil || scmProvider.GetSpec().GitLab == nil {
		return ""
	}
	return scmProvider.GetSpec().GitLab.Domain
}
