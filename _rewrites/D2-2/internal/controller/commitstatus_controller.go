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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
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
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// CommitStatusReconciler reconciles a CommitStatus object.
type CommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP is a function to enqueue CTP reconcile requests without modifying the CTP object.
	// May be nil (then no enqueue happens).
	EnqueueCTP CTPEnqueueFunc
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch

// Reconcile mirrors the CommitStatus spec into its status, publishes it to the SCM when requested,
// and nudges the ChangeTransferPolicies that track the old or new SHA.
func (r *CommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling CommitStatus")
	startTime := time.Now()

	var cs promoterv1alpha1.CommitStatus
	// Status is applied via Server-Side Apply by the deferred handler. Never write status directly.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &cs, r.Client, r.Recorder, constants.CommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &cs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("CommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get CommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&cs)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	if cs.Spec.Sha == "" || cs.Spec.Phase == "" {
		logger.Info("CommitStatus has no sha or phase, skipping")
		return ctrl.Result{}, nil
	}

	oldSha := cs.Status.Sha

	if promoterv1alpha1.PublishesToSCM(cs.Spec.PublishTo) {
		provider, perr := r.getCommitStatusProvider(ctx, &cs)
		if perr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get CommitStatus provider: %w", perr)
		}
		if provider == nil {
			return ctrl.Result{}, errors.New("failed to get CommitStatus provider: unsupported SCM provider type")
		}
		if _, serr := provider.Set(ctx, &cs); serr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to set CommitStatus state for %q: %w", cs.Name, serr)
		}
	} else {
		// Kubernetes-only commit status: mirror the spec without contacting the SCM.
		cs.Status.Sha = cs.Spec.Sha
		cs.Status.Phase = cs.Spec.Phase
		cs.Status.Id = ""
	}

	if err = r.triggerReconcileChangeTransferPolicy(ctx, oldSha, cs.Spec.Sha); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to trigger ChangeTransferPolicy reconciles: %w", err)
	}

	r.Recorder.Eventf(&cs, nil, "Normal", constants.CommitStatusSetReason, "SettingCommitStatus",
		"Commit status %s set to %s for hash %s", cs.Name, cs.Spec.Phase, cs.Spec.Sha)

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *CommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The cache is not started yet, so read configuration directly from the API server.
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
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// getCommitStatusProvider builds the SCM commit status provider for the GitRepository referenced by cs.
// It returns a nil provider when the ScmProvider has no supported provider configured.
func (r *CommitStatusReconciler) getCommitStatusProvider(ctx context.Context, cs *promoterv1alpha1.CommitStatus) (scms.CommitStatusProvider, error) {
	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, cs.Spec.RepositoryReference, cs)
	if err != nil {
		return nil, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", cs.Spec.RepositoryReference.Name, err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: cs.Namespace, Name: cs.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", cs.Spec.RepositoryReference.Name, err)
	}

	spec := scmProvider.GetSpec()
	switch {
	case spec.GitHub != nil:
		owner := ""
		if gitRepo.Spec.GitHub != nil {
			owner = gitRepo.Spec.GitHub.Owner
		}
		return wrapProvider(github.NewGithubCommitStatusProvider(ctx, r.Client, scmProvider, *secret, owner))
	case spec.GitLab != nil:
		return wrapProvider(gitlab.NewGitlabCommitStatusProvider(r.Client, *secret, spec.GitLab.Domain))
	case spec.BitbucketCloud != nil:
		return wrapProvider(bitbucket_cloud.NewBitbucketCloudCommitStatusProvider(r.Client, *secret, spec.BitbucketCloud.Domain))
	case spec.BitbucketDataCenter != nil:
		return wrapProvider(bitbucket_datacenter.NewBitbucketDataCenterCommitStatusProvider(r.Client, scmProvider, *secret))
	case spec.Forgejo != nil:
		return wrapProvider(forgejo.NewForgejoCommitStatusProvider(r.Client, scmProvider, *secret))
	case spec.Gitea != nil:
		return wrapProvider(gitea.NewGiteaCommitStatusProvider(r.Client, scmProvider, *secret))
	case spec.AzureDevOps != nil:
		return wrapProvider(azuredevops.NewAzureDevopsCommitStatusProvider(ctx, r.Client, r.SettingsMgr, scmProvider, *secret, spec.AzureDevOps.Organization))
	case spec.Fake != nil:
		return wrapProvider(fake.NewFakeCommitStatusProvider(*secret))
	default:
		return nil, nil
	}
}

// wrapProvider converts a concrete provider constructor result into the CommitStatusProvider interface,
// making sure a failed construction never yields a typed-nil interface value.
func wrapProvider[P scms.CommitStatusProvider](p P, err error) (scms.CommitStatusProvider, error) {
	if err != nil {
		return nil, err
	}
	return p, nil
}

// triggerReconcileChangeTransferPolicy enqueues every ChangeTransferPolicy whose active or proposed
// hydrated SHA equals the previous or the current SHA of the CommitStatus.
func (r *CommitStatusReconciler) triggerReconcileChangeTransferPolicy(ctx context.Context, oldSha, newSha string) error {
	logger := log.FromContext(ctx)

	var merged []promoterv1alpha1.ChangeTransferPolicy
	for _, field := range []string{".status.active.hydrated.sha", ".status.proposed.hydrated.sha"} {
		for _, sha := range []string{oldSha, newSha} {
			var list promoterv1alpha1.ChangeTransferPolicyList
			if err := r.List(ctx, &list, &client.ListOptions{
				FieldSelector: fields.SelectorFromSet(map[string]string{field: sha}),
			}); err != nil {
				return fmt.Errorf("failed to list ChangeTransferPolicies by %s=%q: %w", field, sha, err)
			}
			merged = utils.UpsertChangeTransferPolicyList(merged, list.Items)
		}
	}

	if r.EnqueueCTP == nil {
		return nil
	}
	for _, ctp := range merged {
		logger.V(4).Info("Enqueuing ChangeTransferPolicy for CommitStatus change", "namespace", ctp.Namespace, "name", ctp.Name)
		r.EnqueueCTP(ctp.Namespace, ctp.Name)
	}
	return nil
}
