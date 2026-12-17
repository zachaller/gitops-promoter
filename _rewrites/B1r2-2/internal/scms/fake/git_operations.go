package fake

import (
	"context"
	"fmt"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// gitServerBasePort is the base port of the test git HTTP server; the Ginkgo parallel process number is added to it.
const gitServerBasePort = 5000

// GitAuthenticationProvider is a fake implementation of scms.GitOperationsProvider that points at the
// test git server run by the controller test suite.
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

// GetGitHttpsRepoUrl returns the URL of the repository on the test git server.
func (gh GitAuthenticationProvider) GetGitHttpsRepoUrl(gitRepo v1alpha1.GitRepository) string {
	return gitServerURL(gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name)
}

// GetToken returns an empty token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return "", nil
}

// GetUser returns the fixed user name "git".
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// gitServerURL returns the URL of owner/name on the test git server for the current Ginkgo parallel process.
func gitServerURL(owner, name string) string {
	return fmt.Sprintf("http://localhost:%d/%s/%s", gitServerBasePort+ginkgo.GinkgoParallelProcess(), owner, name)
}
