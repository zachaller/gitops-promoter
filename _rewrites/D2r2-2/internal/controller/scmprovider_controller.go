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
	"fmt"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// ScmProviderReconciler reconciles a ScmProvider object.
type ScmProviderReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;patch

// Reconcile keeps finalizers on the ScmProvider and on the Secret it references.
func (r *ScmProviderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ScmProvider")
	startTime := time.Now()

	var scmProvider promoterv1alpha1.ScmProvider
	// Status is applied via Server-Side Apply by this deferred handler. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &scmProvider, r.Client, r.Recorder, constants.ScmProviderControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &scmProvider); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ScmProvider not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider: %w", err)
	}

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	deleted, err := r.handleFinalizer(ctx, &scmProvider)
	if err != nil || deleted {
		return ctrl.Result{}, err
	}

	previousReady = utils.RemoveReadyCondition(&scmProvider)

	if err = r.ensureSecretFinalizer(ctx, &scmProvider); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to ensure Secret finalizer: %w", err)
	}

	if err = r.removeStaleSecretFinalizers(ctx, &scmProvider); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove stale Secret finalizers: %w", err)
	}

	return ctrl.Result{}, nil
}

// handleFinalizer runs the deletion/finalizer logic. It returns deleted=true when the provider is being deleted
// (blocked or completed).
func (r *ScmProviderReconciler) handleFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) (bool, error) {
	checkDependencies := func() ([]string, error) {
		var repos promoterv1alpha1.GitRepositoryList
		if err := r.List(ctx, &repos, client.InNamespace(scmProvider.Namespace)); err != nil {
			return nil, fmt.Errorf("failed to list GitRepositories: %w", err)
		}
		var dependents []string
		for i := range repos.Items {
			repo := &repos.Items[i]
			if repo.Spec.ScmProviderRef.Name == scmProvider.Name && repo.Spec.ScmProviderRef.Kind == promoterv1alpha1.ScmProviderKind {
				dependents = append(dependents, repo.Name)
			}
		}
		return dependents, nil
	}

	if !scmProvider.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(scmProvider, promoterv1alpha1.ScmProviderFinalizer) {
		dependents, err := checkDependencies()
		if err != nil {
			return false, fmt.Errorf("failed to check for dependent resources: %w", err)
		}
		if len(dependents) == 0 {
			// Release the Secret before the provider's own finalizer: once the provider is gone nothing would
			// retry the Secret cleanup.
			if err := r.removeSecretFinalizer(ctx, scmProvider); err != nil {
				return false, fmt.Errorf("failed to remove Secret finalizer: %w", err)
			}
		}
	}

	return handleResourceFinalizerWithDependencies(ctx, r.Client, r.Recorder, scmProvider,
		promoterv1alpha1.ScmProviderFinalizer, "ScmProvider", checkDependencies)
}

// ensureSecretFinalizer adds ScmProviderSecretFinalizer to the referenced Secret.
func (r *ScmProviderReconciler) ensureSecretFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error {
	if scmProvider.Spec.SecretRef == nil {
		return nil
	}
	return ensureSecretFinalizerForProvider(ctx, r.Client, scmProvider.Namespace, scmProvider.Spec.SecretRef.Name,
		promoterv1alpha1.ScmProviderSecretFinalizer)
}

// removeSecretFinalizer releases ScmProviderSecretFinalizer from the referenced Secret unless another ScmProvider in
// the namespace references the same Secret.
func (r *ScmProviderReconciler) removeSecretFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error {
	if scmProvider.Spec.SecretRef == nil {
		return nil
	}
	secretName := scmProvider.Spec.SecretRef.Name
	checkOtherProviders := func() (bool, error) {
		var providers promoterv1alpha1.ScmProviderList
		if err := r.List(ctx, &providers, client.InNamespace(scmProvider.Namespace)); err != nil {
			return false, fmt.Errorf("failed to list ScmProviders: %w", err)
		}
		for i := range providers.Items {
			other := &providers.Items[i]
			if other.Name == scmProvider.Name {
				continue
			}
			if other.Spec.SecretRef != nil && other.Spec.SecretRef.Name == secretName {
				return true, nil
			}
		}
		return false, nil
	}
	return removeSecretFinalizerForProvider(ctx, r.Client, scmProvider.Namespace, secretName,
		promoterv1alpha1.ScmProviderSecretFinalizer, checkOtherProviders)
}

// removeStaleSecretFinalizers releases the Secret finalizer from Secrets no ScmProvider in the namespace references
// any more.
func (r *ScmProviderReconciler) removeStaleSecretFinalizers(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error {
	var providers promoterv1alpha1.ScmProviderList
	if err := r.List(ctx, &providers, client.InNamespace(scmProvider.Namespace)); err != nil {
		return fmt.Errorf("failed to list ScmProviders: %w", err)
	}
	referenced := make(map[string]bool, len(providers.Items))
	for i := range providers.Items {
		if ref := providers.Items[i].Spec.SecretRef; ref != nil {
			referenced[ref.Name] = true
		}
	}
	return removeUnreferencedSecretFinalizers(ctx, r.Client, scmProvider.Namespace,
		promoterv1alpha1.ScmProviderSecretFinalizer, referenced)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ScmProviderReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ScmProvider{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.GitRepository{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueScmProviderForGitRepository),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc:  func(event.CreateEvent) bool { return false },
				UpdateFunc:  func(event.UpdateEvent) bool { return false },
				DeleteFunc:  func(event.DeleteEvent) bool { return true },
				GenericFunc: func(event.GenericEvent) bool { return false },
			})).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// enqueueScmProviderForGitRepository maps a (deleted) GitRepository to the ScmProvider it references.
func (r *ScmProviderReconciler) enqueueScmProviderForGitRepository(_ context.Context, obj client.Object) []reconcile.Request {
	repo, ok := obj.(*promoterv1alpha1.GitRepository)
	if !ok {
		return nil
	}
	if repo.Spec.ScmProviderRef.Name == "" || repo.Spec.ScmProviderRef.Kind != promoterv1alpha1.ScmProviderKind {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: repo.Namespace,
			Name:      repo.Spec.ScmProviderRef.Name,
		},
	}}
}
