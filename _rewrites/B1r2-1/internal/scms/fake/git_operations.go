package fake

import (
	"context"
	"fmt"

	"github.com/onsi/ginkgo/v2"
	v1 "k8s.io/api/core/v1"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// gitServerBasePort is the port of the controller test suite's git HTTP server for ginkgo process 0.
const gitServerBasePort = 5000

// GitAuthenticationProvider implements scms.GitOperationsProvider for the fake SCM.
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
	owner, name := fakeRepoOwnerAndName(&gitRepo)
	return gitServerURL(owner, name)
}

// GetToken returns an empty token.
func (gh GitAuthenticationProvider) GetToken(ctx context.Context) (string, error) {
	return "", nil
}

// GetUser returns the fixed user name "git".
func (gh GitAuthenticationProvider) GetUser(ctx context.Context) (string, error) {
	return "git", nil
}

// gitServerURL returns the URL of the repository on the per-process test git server.
func gitServerURL(owner, name string) string {
	return fmt.Sprintf("http://localhost:%d/%s/%s", gitServerBasePort+ginkgo.GinkgoParallelProcess(), owner, name)
}

// fakeRepoOwnerAndName returns the fake owner and name of the repository, or empty strings when unset.
func fakeRepoOwnerAndName(gitRepo *v1alpha1.GitRepository) (string, string) {
	if gitRepo == nil || gitRepo.Spec.Fake == nil {
		return "", ""
	}
	return gitRepo.Spec.Fake.Owner, gitRepo.Spec.Fake.Name
}
