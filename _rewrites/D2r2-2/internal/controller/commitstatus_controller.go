/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_cloud"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_datacenter"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/fake"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/forgejo"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitea"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/github"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitlab"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatusReconciler reconciles a CommitStatus object.
type CommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch

// Reconcile mirrors the CommitStatus spec into its status and, when the CommitStatus publishes to the SCM,
// posts it to the SCM provider of the referenced GitRepository.
func (r *CommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling CommitStatus")
	startTime := time.Now()

	var cs promoterv1alpha1.CommitStatus
	// Status is applied via Server-Side Apply by this deferred handler. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &cs, r.Client, r.Recorder, constants.CommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &cs, &client.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("CommitStatus not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get CommitStatus")
		return ctrl.Result{}, fmt.Errorf("failed to get CommitStatus %q: %w", req.Name, err)
	}

	// Must be computed before removing the Ready condition, because the check reads it.
	alreadyPublished := commitStatusAlreadyPublished(&cs)

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&cs)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	if cs.Spec.Sha == "" || cs.Spec.Phase == "" {
		logger.Info("CommitStatus has no sha or phase, skipping")
		return ctrl.Result{}, nil
	}

	if alreadyPublished {
		logger.V(4).Info("CommitStatus already published for current generation, skipping")
		return ctrl.Result{}, nil
	}

	if !promoterv1alpha1.PublishesToSCM(cs.Spec.PublishTo) {
		cs.Status.Sha = cs.Spec.Sha
		cs.Status.Phase = cs.Spec.Phase
		cs.Status.Id = ""
	} else {
		var provider scms.CommitStatusProvider
		provider, err = r.getCommitStatusProvider(ctx, &cs)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get CommitStatus provider: %w", err)
		}
		if provider == nil {
			return ctrl.Result{}, errors.New("failed to get CommitStatus provider: unsupported SCM provider type")
		}

		// The provider updates cs.Status in place.
		if _, err = provider.Set(ctx, &cs); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to set CommitStatus state for %q: %w", req.Name, err)
		}
	}

	r.Recorder.Eventf(&cs, nil, "Normal", constants.CommitStatusSetReason, "SettingCommitStatus",
		"Commit status %s set to %s for hash %s", cs.Name, cs.Spec.Phase, cs.Spec.Sha)

	return ctrl.Result{}, nil
}

// commitStatusAlreadyPublished reports whether the last successful reconcile already published exactly the
// current spec.
func commitStatusAlreadyPublished(cs *promoterv1alpha1.CommitStatus) bool {
	if cs.Status.ObservedGeneration != cs.Generation {
		return false
	}
	if cs.Status.Sha != cs.Spec.Sha || cs.Status.Phase != cs.Spec.Phase {
		return false
	}
	ready := meta.FindStatusCondition(cs.Status.Conditions, string(promoterConditions.Ready))
	return ready != nil && ready.Status == metav1.ConditionTrue
}

// SetupWithManager sets up the controller with the Manager.
func (r *CommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods to read configuration from the API server without cache during setup.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.CommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get CommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.CommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get CommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.CommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: maxConcurrentReconciles,
			RateLimiter:             rateLimiter,
		}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// getCommitStatusProvider builds the commit status provider for the SCM of the CommitStatus's GitRepository.
// It returns a nil provider and nil error when the SCM provider type is not supported.
func (r *CommitStatusReconciler) getCommitStatusProvider(ctx context.Context, cs *promoterv1alpha1.CommitStatus) (scms.CommitStatusProvider, error) {
	repoName := cs.Spec.RepositoryReference.Name

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, cs.Spec.RepositoryReference, cs)
	if err != nil {
		return nil, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", repoName, err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: cs.Namespace, Name: repoName})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository for repo %q: %w", repoName, err)
	}

	spec := scmProvider.GetSpec()
	switch {
	case spec.GitHub != nil:
		if gitRepo.Spec.GitHub == nil {
			return nil, fmt.Errorf("GitRepository %q has no github configuration for GitHub ScmProvider %q", repoName, scmProvider.GetName())
		}
		p, err := github.NewGithubCommitStatusProvider(ctx, r.Client, scmProvider, *secret, gitRepo.Spec.GitHub.Owner)
		if err != nil {
			return nil, fmt.Errorf("failed to get GitHub provider for domain %q with secret %q: %w", spec.GitHub.Domain, secret.Name, err)
		}
		return p, nil
	case spec.GitLab != nil:
		p, err := gitlab.NewGitlabCommitStatusProvider(r.Client, *secret, spec.GitLab.Domain)
		if err != nil {
			return nil, fmt.Errorf("failed to get GitLab provider for domain %q with secret %q: %w", spec.GitLab.Domain, secret.Name, err)
		}
		return p, nil
	case spec.BitbucketCloud != nil:
		p, err := bitbucket_cloud.NewBitbucketCloudCommitStatusProvider(r.Client, *secret, spec.BitbucketCloud.Domain)
		if err != nil {
			return nil, fmt.Errorf("failed to get Bitbucket Cloud provider with secret %q: %w", secret.Name, err)
		}
		return p, nil
	case spec.BitbucketDataCenter != nil:
		p, err := bitbucket_datacenter.NewBitbucketDataCenterCommitStatusProvider(r.Client, scmProvider, *secret)
		if err != nil {
			return nil, fmt.Errorf("failed to get Bitbucket DataCenter provider for domain %q with secret %q: %w", spec.BitbucketDataCenter.Domain, secret.Name, err)
		}
		return p, nil
	case spec.Forgejo != nil:
		p, err := forgejo.NewForgejoCommitStatusProvider(r.Client, scmProvider, *secret)
		if err != nil {
			return nil, fmt.Errorf("failed to get Forgejo provider for domain %q with secret %q: %w", spec.Forgejo.Domain, secret.Name, err)
		}
		return p, nil
	case spec.Gitea != nil:
		p, err := gitea.NewGiteaCommitStatusProvider(r.Client, scmProvider, *secret)
		if err != nil {
			return nil, fmt.Errorf("failed to get Gitea provider for domain %q with secret %q: %w", spec.Gitea.Domain, secret.Name, err)
		}
		return p, nil
	case spec.AzureDevOps != nil:
		p, err := azuredevops.NewAzureDevopsCommitStatusProvider(ctx, r.Client, r.SettingsMgr, scmProvider, *secret, spec.AzureDevOps.Organization)
		if err != nil {
			return nil, fmt.Errorf("failed to get Azure DevOps provider for organization %q with secret %q: %w", spec.AzureDevOps.Organization, secret.Name, err)
		}
		return p, nil
	case spec.Fake != nil:
		p, err := fake.NewFakeCommitStatusProvider(*secret)
		if err != nil {
			return nil, err //nolint:wrapcheck // returned unwrapped by design
		}
		return p, nil
	default:
		return nil, nil
	}
}
