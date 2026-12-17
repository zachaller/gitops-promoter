package fake

import (
	"context"
	"fmt"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// GitAuthenticationProvider implements scms.GitOperationsProvider for the fake SCM. It points git at the
// test git HTTP server run by the controller test suite.
type GitAuthenticationProvider struct {
	scmProvider v1alpha1.GenericScmProvider
	secret      *v1.Secret
}

var _ scms.GitOperationsProvider = &GitAuthenticationProvider{}

// NewFakeGitAuthenticationProvider returns a fake git authentication provider.
func NewFakeGitAuthenticationProvider(scmProvider v1alpha1.GenericScmProvider, secret *v1.Secret) GitAuthenticationProvider {
	return GitAuthenticationProvider{
		scmProvider: scmProvider,
		secret:      secret,
	}
}

// GetGitHttpsRepoUrl returns the URL of the repository on the test git server, regardless of spec.fake.domain.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepo v1alpha1.GitRepository) string {
	return gitServerURL(gitRepo)
}

// GetToken always returns an empty token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return "", nil
}

// GetUser always returns "git".
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// gitServerPort returns the port of the test git server for the current ginkgo parallel process.
func gitServerPort() int {
	return 5000 + ginkgo.GinkgoParallelProcess()
}

// gitServerURL returns the test git server URL of the given repository.
func gitServerURL(gitRepo v1alpha1.GitRepository) string {
	var owner, name string
	if gitRepo.Spec.Fake != nil {
		owner = gitRepo.Spec.Fake.Owner
		name = gitRepo.Spec.Fake.Name
	}
	return fmt.Sprintf("http://localhost:%d/%s/%s", gitServerPort(), owner, name)
}
