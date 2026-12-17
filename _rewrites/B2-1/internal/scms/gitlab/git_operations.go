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

// GitAuthenticationProvider implements the scms.GitOperationsProvider interface for GitLab.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
	client      *gitlab.Client
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewGitlabGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for GitLab.
func NewGitlabGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) (*GitAuthenticationProvider, error) {
	client, err := GetClient(*secret, gitlabDomain(scmProvider))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitLab Client: %w", err)
	}

	return &GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
		client:      client,
	}, nil
}

// GetGitHttpsRepoUrl constructs the HTTPS clone URL of a GitLab repository.
func (gl GitAuthenticationProvider) GetGitHttpsRepoUrl(repo v1alpha1.GitRepository) string {
	if repo.Spec.GitLab == nil {
		return ""
	}
	domain := gitlabDomain(gl.scmProvider)
	if domain == "" {
		domain = "gitlab.com"
	}
	repoUrl := fmt.Sprintf("https://%s/%s/%s.git", domain, repo.Spec.GitLab.Namespace, repo.Spec.GitLab.Name)
	if _, err := url.Parse(repoUrl); err != nil {
		return ""
	}
	return repoUrl
}

// GetToken returns the GitLab token stored in the secret.
func (gl GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return string(gl.secret.Data["token"]), nil
}

// GetUser returns the git user name used with GitLab tokens.
func (gl GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "oauth2", nil
}

// gitlabDomain returns the configured GitLab domain of the SCM provider, or "" when none is set.
func gitlabDomain(scmProvider v1alpha1.GenericScmProvider) string {
	if scmProvider == nil {
		return ""
	}
	spec := scmProvider.GetSpec()
	if spec == nil || spec.GitLab == nil {
		return ""
	}
	return spec.GitLab.Domain
}
