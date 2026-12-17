// Package gitauth builds the git operations provider for an (Cluster)ScmProvider.
package gitauth

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_cloud"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_datacenter"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/fake"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/forgejo"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitea"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/github"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitlab"
)

// CreateGitOperationsProvider returns the git operations provider for the SCM provider's type.
// repoObjectKey is the namespace/name of the GitRepository (used by GitHub only).
func CreateGitOperationsProvider(
	ctx context.Context,
	k8sClient client.Client,
	scmProvider v1alpha1.GenericScmProvider,
	secret *corev1.Secret,
	repoObjectKey client.ObjectKey,
) (scms.GitOperationsProvider, error) {
	logger := log.FromContext(ctx)
	spec := scmProvider.GetSpec()

	switch {
	case spec.Fake != nil:
		logger.V(4).Info("Creating fake git authentication provider")
		return fake.NewFakeGitAuthenticationProvider(scmProvider, secret), nil

	case spec.GitHub != nil:
		logger.V(4).Info("Creating GitHub git authentication provider")
		p, err := github.NewGithubGitAuthenticationProvider(ctx, k8sClient, scmProvider, secret, repoObjectKey)
		if err != nil {
			return nil, fmt.Errorf("failed to create GitHub Auth Provider: %w", err)
		}
		return p, nil

	case spec.GitLab != nil:
		logger.V(4).Info("Creating GitLab git authentication provider")
		p, err := gitlab.NewGitlabGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create GitLab Auth Provider: %w", err)
		}
		return p, nil

	case spec.Forgejo != nil:
		logger.V(4).Info("Creating Forgejo git authentication provider")
		p, err := forgejo.NewForgejoGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create Forgejo Auth Provider: %w", err)
		}
		return p, nil

	case spec.Gitea != nil:
		logger.V(4).Info("Creating Gitea git authentication provider")
		p, err := gitea.NewGiteaGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create Gitea Auth Provider: %w", err)
		}
		return p, nil

	case spec.BitbucketCloud != nil:
		logger.V(4).Info("Creating Bitbucket Cloud git authentication provider")
		p, err := bitbucket_cloud.NewBitbucketCloudGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create Bitbucket Cloud Auth Provider: %w", err)
		}
		return p, nil

	case spec.BitbucketDataCenter != nil:
		logger.V(4).Info("Creating Bitbucket DataCenter git authentication provider")
		p, err := bitbucket_datacenter.NewBitbucketDataCenterGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create Bitbucket DataCenter Auth Provider: %w", err)
		}
		return p, nil

	case spec.AzureDevOps != nil:
		logger.V(4).Info("Creating Azure DevOps git authentication provider")
		p, err := azuredevops.NewAzdoGitAuthenticationProvider(scmProvider, secret)
		if err != nil {
			return nil, fmt.Errorf("failed to create Azure DevOps Auth Provider: %w", err)
		}
		return p, nil

	default:
		return nil, errors.New("no supported git authentication provider found")
	}
}
