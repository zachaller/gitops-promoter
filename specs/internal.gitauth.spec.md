---
specmd: 1
id: internal.gitauth
title: Git operations provider factory
package: github.com/argoproj-labs/gitops-promoter/internal/gitauth
dir: internal/gitauth
implements:
  - internal/gitauth/provider.go
generated: []
tests: []
test_cmd: go build ./internal/gitauth/
depends_on:
  - api.v1alpha1
  - internal.scms
  - internal.scms.fake
  - internal.scms.github
  - internal.scms.gitlab
  - internal.scms.forgejo
  - internal.scms.gitea
  - internal.scms.bitbucket_cloud
  - internal.scms.bitbucket_datacenter
  - internal.scms.azuredevops
---

## Purpose

One factory, shared by the ChangeTransferPolicy, ChangeTransferPolicyHistory, RestoreActiveCommit and
ArgoCDCommitStatus controllers, that turns an (Cluster)ScmProvider plus its secret into the
`scms.GitOperationsProvider` that [[internal.git]] uses for clone URLs and git credentials. The unit
has no tests of its own; it is exercised by the controller suites.

## API

```go
package gitauth

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
)

// CreateGitOperationsProvider returns the git operations provider for the SCM provider's type (B1).
// repoObjectKey is the namespace/name of the GitRepository (used by GitHub only).
func CreateGitOperationsProvider(
	ctx context.Context,
	k8sClient client.Client,
	scmProvider v1alpha1.GenericScmProvider,
	secret *corev1.Secret,
	repoObjectKey client.ObjectKey,
) (scms.GitOperationsProvider, error)
```

## Behavior

- **B1** With `spec := scmProvider.GetSpec()`, the first non-nil field in this order decides:

  | spec field | constructor | error wrapping |
  |---|---|---|
  | `Fake` | `fake.NewFakeGitAuthenticationProvider(scmProvider, secret)` (cannot fail) | — |
  | `GitHub` | `github.NewGithubGitAuthenticationProvider(ctx, k8sClient, scmProvider, secret, repoObjectKey)` | `failed to create GitHub Auth Provider: <err>` |
  | `GitLab` | `gitlab.NewGitlabGitAuthenticationProvider(scmProvider, secret)` | `failed to create GitLab Auth Provider: <err>` |
  | `Forgejo` | `forgejo.NewForgejoGitAuthenticationProvider(scmProvider, secret)` | `failed to create Forgejo Auth Provider: <err>` |
  | `Gitea` | `gitea.NewGiteaGitAuthenticationProvider(scmProvider, secret)` | `failed to create Gitea Auth Provider: <err>` |
  | `BitbucketCloud` | `bitbucket_cloud.NewBitbucketCloudGitAuthenticationProvider(scmProvider, secret)` | `failed to create Bitbucket Cloud Auth Provider: <err>` |
  | `BitbucketDataCenter` | `bitbucket_datacenter.NewBitbucketDataCenterGitAuthenticationProvider(scmProvider, secret)` | `failed to create Bitbucket DataCenter Auth Provider: <err>` |
  | `AzureDevOps` | `azuredevops.NewAzdoGitAuthenticationProvider(scmProvider, secret)` | `failed to create Azure DevOps Auth Provider: <err>` |
  | none | — | `no supported git authentication provider found` (plain error) |

  Errors are wrapped with `%w`. On error the provider return value MUST be a nil interface (not a
  typed nil pointer). On success the constructor's value is returned as-is (GitHub, Azure DevOps and
  Fake constructors return values, the others pointers; all satisfy `scms.GitOperationsProvider`).

## Freedom

- Logging (the original logs `Creating <X> git authentication provider` at V(4)).
- Code structure (switch vs. table).
