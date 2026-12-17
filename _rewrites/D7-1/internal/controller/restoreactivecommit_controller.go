/*
Copyright 2025.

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

const (
	restoreActiveCommitRestoredReason        = "Restored"
	restoreActiveCommitAlreadyRestoredReason = "AlreadyRestored"
	restoreActiveCommitUnblockedReason       = "RestoreUnblocked"

	restoreActiveCommitRestoringAction  = "Restoring"
	restoreActiveCommitUnblockingAction = "Unblocking"
	restoreActiveCommitDeletingAction   = "Deleting"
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

// Reconcile restores the active branch of the environment selected by a RestoreActiveCommit once,
// holds the environment blocked while spec.blockEnvironment is true, and stamps the unblock marker
// and deletes the object once it is false.
func (r *RestoreActiveCommitReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling RestoreActiveCommit")
	startTime := time.Now()

	var rc promoterv1alpha1.RestoreActiveCommit
	// Status is persisted via Server-Side Apply by this deferred call. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &rc, r.Client, r.Recorder, constants.RestoreActiveCommitControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &rc); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("RestoreActiveCommit not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get RestoreActiveCommit: %w", err)
	}

	stop, err := r.handleFinalizer(ctx, &rc)
	if err != nil || stop {
		return ctrl.Result{}, err
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&rc)

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	ctp, err := r.resolveChangeTransferPolicy(ctx, &rc)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err = r.ensureOwnerReference(ctx, &rc, ctp); err != nil {
		return ctrl.Result{}, err
	}

	if restoreRecorded(&rc) {
		if rc.Spec.BlocksEnvironment() {
			logger.V(4).Info("Restore already recorded and environment is still blocked; nothing to do",
				"restoredFrom", rc.Status.RestoredFrom, "activeSha", rc.Status.ActiveSha)
			return r.requeueResult(ctx)
		}
		if err = r.unblock(ctx, &rc); err != nil {
			return ctrl.Result{}, err
		}
		if err = r.deleteSelf(ctx, &rc); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("Environment unblocked; deleted RestoreActiveCommit")
		return ctrl.Result{}, nil
	}

	restored, err := r.restore(ctx, &rc, ctp)
	if err != nil {
		var released *git.RestoreAlreadyReleasedError
		if errors.As(err, &released) {
			r.Recorder.Eventf(&rc, nil, "Normal", constants.RestoreAlreadyReleasedReason, restoreActiveCommitDeletingAction,
				constants.RestoreAlreadyReleasedMessage, rc.Name, released.ActiveTip)
			if delErr := r.deleteSelf(ctx, &rc); delErr != nil {
				return ctrl.Result{}, delErr
			}
			logger.Info("Active tip already carries a released restore of spec.sha; deleted RestoreActiveCommit",
				"activeTip", released.ActiveTip)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	rc.Status.ActiveSha = restored.ActiveSha
	rc.Status.BlockedDrySha = restored.BlockedDrySha
	rc.Status.RestoredFrom = rc.Spec.Sha

	if restored.Unchanged {
		r.Recorder.Eventf(&rc, nil, "Normal", restoreActiveCommitAlreadyRestoredReason, restoreActiveCommitRestoringAction,
			"%s already matches %s at %s; nothing was written", ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	} else {
		r.Recorder.Eventf(&rc, nil, "Normal", restoreActiveCommitRestoredReason, restoreActiveCommitRestoringAction,
			"Restored %s to %s as %s", ctp.Spec.ActiveBranch, rc.Spec.Sha, restored.ActiveSha)
	}
	logger.Info("Restored active branch", "activeBranch", ctp.Spec.ActiveBranch, "sha", rc.Spec.Sha,
		"activeSha", restored.ActiveSha, "blockedDrySha", restored.BlockedDrySha, "unchanged", restored.Unchanged)

	return r.requeueResult(ctx)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreActiveCommitReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Read configuration directly from the API server: the cache is not started yet.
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
		For(&promoterv1alpha1.RestoreActiveCommit{},
			builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, deletionRequested))).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// handleFinalizer adds the finalizer to a live RestoreActiveCommit and releases it on deletion. When
// the object no longer blocks the environment, the restore is unblocked before the finalizer is
// removed. Returns true when the object is terminating and Reconcile must stop.
func (r *RestoreActiveCommitReconciler) handleFinalizer(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) (bool, error) {
	logger := log.FromContext(ctx)

	if rc.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer) {
			return false, nil
		}
		controllerutil.AddFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer)
		if err := r.Update(ctx, rc); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}

	if !controllerutil.ContainsFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer) {
		return true, nil
	}

	if rc.Spec.BlocksEnvironment() {
		logger.Info("RestoreActiveCommit is being deleted while still blocking the environment; releasing finalizer without unblocking")
	} else {
		if err := r.unblock(ctx, rc); err != nil {
			return true, err
		}
	}

	controllerutil.RemoveFinalizer(rc, promoterv1alpha1.RestoreActiveCommitFinalizer)
	if err := r.Update(ctx, rc); err != nil {
		return true, fmt.Errorf("failed to remove finalizer: %w", err)
	}
	return true, nil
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

// restoreRecorded reports whether the restore for spec.sha has completed and been recorded in status.
func restoreRecorded(rc *promoterv1alpha1.RestoreActiveCommit) bool {
	return rc.Status.RestoredFrom == rc.Spec.Sha
}

// requeueResult returns the periodic requeue result for this controller.
func (r *RestoreActiveCommitReconciler) requeueResult(ctx context.Context) (ctrl.Result, error) {
	d, err := settings.GetRequeueDuration[promoterv1alpha1.RestoreActiveCommitConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get RestoreActiveCommit requeue duration: %w", err)
	}
	return ctrl.Result{RequeueAfter: d}, nil
}

// resolveChangeTransferPolicy resolves spec.promotionStrategyRef and spec.branch to the environment's
// ChangeTransferPolicy, requiring the branch to be an environment of the strategy.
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

// ensureOwnerReference makes the ChangeTransferPolicy the controller owner of the RestoreActiveCommit,
// applying only metadata.ownerReferences via Server-Side Apply.
func (r *RestoreActiveCommitReconciler) ensureOwnerReference(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	for _, ref := range rc.OwnerReferences {
		if ref.UID == ctp.UID {
			return nil
		}
	}

	rcApply := acv1alpha1.RestoreActiveCommit(rc.Name, rc.Namespace).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("ChangeTransferPolicy").
			WithName(ctp.Name).
			WithUID(ctp.UID).
			WithController(true).
			WithBlockOwnerDeletion(true))

	// Patch a bare object so the response does not overwrite the in-memory status.
	patched := &promoterv1alpha1.RestoreActiveCommit{}
	patched.Name = rc.Name
	patched.Namespace = rc.Namespace
	if err := r.Patch(ctx, patched, utils.ApplyPatch{ApplyConfig: rcApply},
		client.FieldOwner(constants.RestoreActiveCommitControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to set owner reference on RestoreActiveCommit %q: %w", rc.Name, err)
	}
	rc.OwnerReferences = patched.OwnerReferences
	return nil
}

// openRestoreClone resolves the ChangeTransferPolicy's repository and credentials and clones it under
// the RestoreActiveCommit's own clone identity. The caller must call the returned cleanup function.
func (r *RestoreActiveCommitReconciler) openRestoreClone(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (*git.EnvironmentOperations, func(), error) {
	logger := log.FromContext(ctx)
	noop := func() {}

	scmProvider, secret, gitRepo, err := utils.GetScmProviderSecretAndGitRepositoryFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, ctp)
	if err != nil {
		return nil, noop, fmt.Errorf("failed to get ScmProvider, Secret and GitRepository for repository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	gap, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return nil, noop, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitOps := git.NewEnvironmentOperations(gitRepo, gap, rc.Namespace+"/"+rc.Name+"-revert")
	cleanup := func() {
		if err := gitOps.RemoveClone(); err != nil {
			logger.Error(err, "failed to remove restore clone", "repository", gitRepo.Name)
		}
	}

	if err := gitOps.CloneRepo(ctx); err != nil {
		cleanup()
		return nil, noop, fmt.Errorf("failed to clone repository %q: %w", gitRepo.Name, err)
	}
	return gitOps, cleanup, nil
}

// restore pushes the restore commit on the ChangeTransferPolicy's active branch.
func (r *RestoreActiveCommitReconciler) restore(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit, ctp *promoterv1alpha1.ChangeTransferPolicy) (git.RestoreResult, error) {
	gitOps, cleanup, err := r.openRestoreClone(ctx, rc, ctp)
	if err != nil {
		return git.RestoreResult{}, err
	}
	defer cleanup()

	res, err := gitOps.RestoreActiveBranch(ctx, ctp.Spec.ActiveBranch, ctp.Spec.ActivePath, rc.Spec.Sha)
	if err != nil {
		return git.RestoreResult{}, fmt.Errorf("failed to restore active branch %q to %q: %w", ctp.Spec.ActiveBranch, rc.Spec.Sha, err)
	}
	return res, nil
}

// unblock stamps Promoter-restore-unblocked-at on the recorded restore commit's promotion-history
// note. It is a no-op when no restore is recorded or when the ChangeTransferPolicy no longer exists.
func (r *RestoreActiveCommitReconciler) unblock(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) error {
	logger := log.FromContext(ctx)

	if !restoreRecorded(rc) || rc.Status.ActiveSha == "" {
		logger.Info("No recorded restore to unblock", "sha", rc.Spec.Sha,
			"restoredFrom", rc.Status.RestoredFrom, "activeSha", rc.Status.ActiveSha)
		return nil
	}

	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return fmt.Errorf("cannot unblock RestoreActiveCommit %q: spec.promotionStrategyRef.name and spec.branch must be set", rc.Name)
	}
	ctpName := utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)

	var ctp promoterv1alpha1.ChangeTransferPolicy
	if err := r.Get(ctx, client.ObjectKey{Namespace: rc.Namespace, Name: ctpName}, &ctp); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicy not found; nothing to unblock", "changeTransferPolicy", ctpName)
			return nil
		}
		return fmt.Errorf("failed to get ChangeTransferPolicy %q: %w", ctpName, err)
	}

	gitOps, cleanup, err := r.openRestoreClone(ctx, rc, &ctp)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := gitOps.FetchNotes(ctx); err != nil {
		return fmt.Errorf("failed to fetch notes: %w", err)
	}

	wrote, err := gitOps.UnblockRestore(ctx, rc.Status.ActiveSha, time.Now())
	if err != nil {
		return fmt.Errorf("failed to unblock restore %q: %w", rc.Status.ActiveSha, err)
	}
	if wrote {
		r.Recorder.Eventf(rc, nil, "Normal", restoreActiveCommitUnblockedReason, restoreActiveCommitUnblockingAction,
			"Stamped %s on %s so promotion may resume", constants.TrailerRestoreUnblockedAt, rc.Status.ActiveSha)
		logger.Info("Unblocked restore", "activeSha", rc.Status.ActiveSha)
	} else {
		logger.Info("Recorded activeSha is not a restore commit; nothing stamped", "activeSha", rc.Status.ActiveSha)
	}
	return nil
}

// deleteSelf deletes the RestoreActiveCommit, ignoring NotFound.
func (r *RestoreActiveCommitReconciler) deleteSelf(ctx context.Context, rc *promoterv1alpha1.RestoreActiveCommit) error {
	if err := r.Delete(ctx, rc); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete RestoreActiveCommit %q: %w", rc.Name, err)
	}
	return nil
}
