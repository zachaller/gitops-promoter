package fake

import (
	"context"
	"fmt"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements the scms.GitOperationsProvider interface for the fake SCM provider.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewFakeGitAuthenticationProvider creates a new instance of GitAuthenticationProvider for the fake SCM provider.
func NewFakeGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) GitAuthenticationProvider {
	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
	}
}

// GetGitHttpsRepoUrl returns the URL of the repository on the test git server for the current Ginkgo process.
// The ScmProvider's fake domain is ignored.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepo v1alpha1.GitRepository) string {
	return gitServerURL(gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
}

// GetToken returns an empty token; the test git server does not require authentication.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return "", nil
}

// GetUser returns the user name used for authentication against the test git server.
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// gitServerURL returns the URL of a repository on the test git server for the current Ginkgo parallel process.
func gitServerURL(owner, name string) string {
	return fmt.Sprintf("http://localhost:%d/%s/%s", 5000+ginkgo.GinkgoParallelProcess(), owner, name)
}
