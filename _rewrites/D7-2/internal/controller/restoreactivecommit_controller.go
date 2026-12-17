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
	"k8s.io/apimachinery/pkg/runtime"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// RestoreActiveCommitReconciler reconciles a RestoreActiveCommit object.
type RestoreActiveCommitReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile restores the active branch of the referenced environment to spec.sha once, holds the
// environment blocked while spec.blockEnvironment is true, and stamps the unblock trailer and deletes
// the object once it is set to false.
func (r *RestoreActiveCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling RestoreActiveCommit")
	startTime := time.Now()

	var rc promoterv1alpha1.RestoreActiveCommit
	// Status is persisted via Server-Side Apply by the deferred handler. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &rc, r.Client, r.Recorder, constants.RestoreActiveCommitControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &rc); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("RestoreActiveCommit not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get RestoreActiveCommit: %w", err)
	}

	if stop, ferr := r.handleFinalizer(ctx, &rc); ferr != nil || stop {
		return ctrl.Result{}, ferr
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&rc)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	ctp, err := r.resolveChangeTransferPolicy(ctx, &rc)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.ensureOwnerReference(ctx, &rc, ctp); err != nil {
		return ctrl.Result{}, err
	}

	if rc.Status.RestoredFrom == rc.Spec.Sha {
		if rc.Spec.BlocksEnvironment() {
			logger.V(4).Info("Restore already recorded and environment still blocked", "activeSha", rc.Status.ActiveSha)
			return r.requeueResult(ctx)
		}

		// Stamp the note before deleting so a CTP reconcile in between never sees a blocked note
		// without a RestoreActiveCommit.
		if err := r.unblock(ctx, &rc); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Delete(ctx, &rc); err != nil && !k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("failed to delete RestoreActiveCommit %q: %w", rc.Name, err)
		}
		logger.Info("Unblocked environment and deleted RestoreActiveCommit")
		return ctrl.Result{}, nil
	}

	return r.restore(ctx, &rc, ctp)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreActiveCommitReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The cache is not started during SetupWithManager, so read configuration directly from the API server.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.RestoreActiveCommitConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get RestoreActiveCommit rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.RestoreActiveCommitConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get RestoreActiveCommit max concurrent reconciles: %w", err)
	}

	deletionRequested := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			return e.ObjectOld.GetDeletionTimestamp() == nil && e.ObjectNew.GetDeletionTimestamp() != nil
		},
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.RestoreActiveCommit{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, deletionRequested))).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// handleFinalizer adds the finalizer to live objects and, for terminating objects, optionally
// stamps the unblock trailer before removing it. The first result is true when the object is
// terminating and Reconcile must stop.
func (r *RestoreActiveCommitReconciler) handleFinalizer(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) (bool, error) {
	finalizer := promoterv1alpha1.RestoreActiveCommitFinalizer

	if rc.DeletionTimestamp.IsZero() {
		if !controllerutil.AddFinalizer(rc, finalizer) {
			return false, nil
		}
		// A single attempt: on conflict the workqueue retries with a fresh Get. Re-Getting here would
		// bring back a stale Ready condition.
		if err := r.Update(ctx, rc); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}

	if !controllerutil.ContainsFinalizer(rc, finalizer) {
		return true, nil
	}

	// Only release the hold when the user asked for it. Deleting a blocking RestoreActiveCommit (or its
	// PromotionStrategy) removes the finalizer without writing to git.
	if !rc.Spec.BlocksEnvironment() {
		if err := r.unblock(ctx, rc); err != nil {
			return true, err
		}
	}

	if controllerutil.RemoveFinalizer(rc, finalizer) {
		if err := r.Update(ctx, rc); err != nil {
			return true, fmt.Errorf("failed to remove finalizer: %w", err)
		}
	}
	return true, nil
}

// resolveChangeTransferPolicy resolves spec.promotionStrategyRef and spec.branch to the environment's
// ChangeTransferPolicy.
func (r *RestoreActiveCommitReconciler) resolveChangeTransferPolicy(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) (*promoterv1alpha1.ChangeTransferPolicy, error) {
	psName := rc.Spec.PromotionStrategyRef.Name

	var ps promoterv1alpha1.PromotionStrategy
	if err := r.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: psName}, &ps); err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy %q: %w", psName, err)
	}

	if !strategyHasBranch(&ps, rc.Spec.Branch) {
		return nil, fmt.Errorf("branch %q is not an environment on PromotionStrategy %q", rc.Spec.Branch, psName)
	}

	ctpName := utils.ChangeTransferPolicyNameForEnvironment(ps.Name, rc.Spec.Branch)
	var ctp promoterv1alpha1.ChangeTransferPolicy
	if err := r.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: ctpName}, &ctp); err != nil {
		return nil, fmt.Errorf("failed to get ChangeTransferPolicy %q for PromotionStrategy %q branch %q: %w", ctpName, psName, rc.Spec.Branch, err)
	}
	return &ctp, nil
}

// strategyHasBranch reports whether ps.Spec.Environments contains an entry with Branch == branch.
func strategyHasBranch(ps *promoterv1alpha1.PromotionStrategy, branch string) bool {
	for _, env := range ps.Spec.Environments {
		if env.Branch == branch {
			return true
		}
	}
	return false
}

// ensureOwnerReference makes the ChangeTransferPolicy the controller owner of the RestoreActiveCommit.
func (r *RestoreActiveCommitReconciler) ensureOwnerReference(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	for _, ref := range rc.OwnerReferences {
		if ref.UID == ctp.UID {
			return nil
		}
	}

	gvk := promoterv1alpha1.GroupVersion.WithKind("ChangeTransferPolicy")
	rcApply := acv1alpha1.RestoreActiveCommit(rc.Name, rc.Namespace).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ctp.Name).
			WithUID(ctp.UID).
			WithController(true).
			WithBlockOwnerDeletion(true))

	// Patch a bare object so the response does not overwrite the in-memory status.
	patched := &promoterv1alpha1.RestoreActiveCommit{}
	patched.Name = rc.Name
	patched.Namespace = rc.Namespace
	if err := r.Patch(ctx, patched, utils.ApplyPatch{ApplyConfig: rcApply}, client.FieldOwner(constants.RestoreActiveCommitControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to set owner reference on RestoreActiveCommit %q: %w", rc.Name, err)
	}
	rc.OwnerReferences = patched.OwnerReferences
	return nil
}

// restore performs the one-time git restore and records the result in status.
func (r *RestoreActiveCommitReconciler) restore(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	gitOperations, cleanup, err := r.cloneForChangeTransferPolicy(ctx, rc, ctp)
	defer cleanup()
	if err != nil {
		return ctrl.Result{}, err
	}

	restored, err := gitOperations.RestoreActiveBranch(ctx, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, rc.Spec.Sha)
	if err != nil {
		var released *git.RestoreAlreadyReleasedError
		if errors.As(err, &released) {
			r.Recorder.Eventf(rc, nil, "Normal", constants.RestoreAlreadyReleasedReason, "Deleting", constants.RestoreAlreadyReleasedMessage, rc.Name, released.ActiveTip)
			if derr := r.Delete(ctx, rc); derr != nil && !k8serrors.IsNotFound(derr) {
				return ctrl.Result{}, fmt.Errorf("failed to delete RestoreActiveCommit %q: %w", rc.Name, derr)
			}
			logger.Info("Active tip already carries the unblock stamp; deleted RestoreActiveCommit", "activeTip", released.ActiveTip)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to restore branch %q to sha %q: %w", ctp.Spec.ActiveBranch, rc.Spec.Sha, err)
	}

	rc.Status.ActiveSha = restored.ActiveSha
	rc.Status.BlockedDrySha = restored.BlockedDrySha
	rc.Status.RestoredFrom = rc.Spec.Sha

	if restored.Unchanged {
		r.Recorder.Eventf(rc, nil, "Normal", "AlreadyRestored", "Restoring", "%s already matches %s at %s; nothing was written", ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	} else {
		r.Recorder.Eventf(rc, nil, "Normal", "Restored", "Restoring", "Restored %s to %s as %s", ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	}
	logger.Info("Restore recorded", "activeSha", restored.ActiveSha, "blockedDrySha", restored.BlockedDrySha, "unchanged", restored.Unchanged)

	return r.requeueResult(ctx)
}

// unblock stamps Promoter-restore-unblocked-at on the restore commit's promotion-history note.
func (r *RestoreActiveCommitReconciler) unblock(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) error {
	logger := log.FromContext(ctx)

	if rc.Status.RestoredFrom != rc.Spec.Sha || rc.Status.ActiveSha == "" {
		logger.Info("No recorded restore to unblock")
		return nil
	}

	psName := rc.Spec.PromotionStrategyRef.Name
	if psName == "" || rc.Spec.Branch == "" {
		return fmt.Errorf("cannot resolve ChangeTransferPolicy to unblock: promotionStrategyRef name %q and branch %q must both be set", psName, rc.Spec.Branch)
	}

	ctpName := utils.ChangeTransferPolicyNameForEnvironment(psName, rc.Spec.Branch)
	var ctp promoterv1alpha1.ChangeTransferPolicy
	if err := r.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: ctpName}, &ctp); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicy not found; nothing to unblock", "changeTransferPolicy", ctpName)
			return nil
		}
		return fmt.Errorf("failed to get ChangeTransferPolicy %q to unblock restore: %w", ctpName, err)
	}

	gitOperations, cleanup, err := r.cloneForChangeTransferPolicy(ctx, rc, &ctp)
	defer cleanup()
	if err != nil {
		return err
	}

	if err := gitOperations.FetchNotes(ctx); err != nil {
		return fmt.Errorf("failed to fetch git notes: %w", err)
	}

	wrote, err := gitOperations.UnblockRestore(ctx, rc.Status.ActiveSha, time.Now())
	if err != nil {
		return fmt.Errorf("failed to stamp %s on %q: %w", constants.TrailerRestoreUnblockedAt, rc.Status.ActiveSha, err)
	}
	if wrote {
		r.Recorder.Eventf(rc, nil, "Normal", "RestoreUnblocked", "Unblocking", "Stamped Promoter-restore-unblocked-at on %s so promotion may resume", rc.Status.ActiveSha)
	}
	logger.Info("Unblock procedure finished", "activeSha", rc.Status.ActiveSha, "wrote", wrote)
	return nil
}

// cloneForChangeTransferPolicy resolves the ChangeTransferPolicy's repository and credentials and
// clones it under the RestoreActiveCommit's own clone identity. The returned cleanup func removes the
// clone and is always non-nil.
func (r *RestoreActiveCommitReconciler) cloneForChangeTransferPolicy(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (*git.EnvironmentOperations, func(), error) {
	logger := log.FromContext(ctx)
	noop := func() {}
	repoName := ctp.Spec.RepositoryReference.Name

	scmProvider, secret, gitRepo, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, ctp)
	if err != nil {
		return nil, noop, fmt.Errorf("failed to get ScmProvider, secret and GitRepository for repo %q: %w", repoName, err)
	}

	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: repoName})
	if err != nil {
		return nil, noop, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, rc.Namespace+"/"+rc.Name+"-revert")
	cleanup := func() {
		if err := gitOperations.RemoveClone(); err != nil {
			logger.Error(err, "failed to remove restore clone")
		}
	}

	if err := gitOperations.CloneRepo(ctx); err != nil {
		return nil, cleanup, fmt.Errorf("failed to clone repo %q: %w", repoName, err)
	}
	return gitOperations, cleanup, nil
}

// requeueResult returns the periodic requeue result.
func (r *RestoreActiveCommitReconciler) requeueResult(ctx context.Context) (ctrl.Result, error) {
	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.RestoreActiveCommitConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get RestoreActiveCommit requeue duration: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}
