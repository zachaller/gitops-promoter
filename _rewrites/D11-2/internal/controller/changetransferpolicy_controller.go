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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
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
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/git"
	"github.com/argoproj-labs/gitops-promoter/internal/gitauth"
	prlabels "github.com/argoproj-labs/gitops-promoter/internal/labels"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

const (
	// ctpOursMergeRequeue is how soon a ChangeTransferPolicy is reconciled again after an ours-merge
	// was pushed to the proposed branch.
	ctpOursMergeRequeue = 100 * time.Millisecond
	// ctpEnqueueBuffer is the buffer size of the external enqueue channel.
	ctpEnqueueBuffer = 1024
	// missingCommitStatusDescription is the description used for a selected commit status that has
	// not been reported yet.
	missingCommitStatusDescription = "Waiting for status to be reported"

	ctpProposedHydratedShaField = ".status.proposed.hydrated.sha"
	ctpActiveHydratedShaField   = ".status.active.hydrated.sha"
	commitStatusShaField        = ".spec.sha"
	hydratorMetadataFile        = "hydrator.metadata"
)

// CTPEnqueueFunc is a function type that can be used to enqueue ChangeTransferPolicy reconcile requests
// without modifying the ChangeTransferPolicy object. Gate controllers, the PromotionStrategy controller
// and the webhook receiver use it to trigger a reconcile without causing object conflicts.
type CTPEnqueueFunc func(namespace, name string)

// ChangeTransferPolicyReconciler reconciles a ChangeTransferPolicy object
type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set during SetupWithManager and can be retrieved via GetEnqueueFunc.
	enqueueFunc CTPEnqueueFunc

	// EnqueuePR wakes the PullRequest controller for a PullRequest. May be nil.
	EnqueuePR PREnqueueFunc
	// EnqueueCTPH wakes the ChangeTransferPolicyHistory controller after a history note was written. May be nil.
	EnqueueCTPH CTPHEnqueueFunc

	// labelEvaluator compiles and caches pull request label expressions. The zero value is usable.
	labelEvaluator prlabels.Evaluator
}

// GetEnqueueFunc returns a function that enqueues ChangeTransferPolicy reconcile requests.
// This should be called after SetupWithManager has been called.
func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc {
	return r.enqueueFunc
}

// revertGate is the restore state of a ChangeTransferPolicy for one reconcile.
type revertGate struct {
	pendingRevert string // name of a RestoreActiveCommit whose restore is not recorded yet
	blockedDrySha string
	isRestoreTip  bool
	unblocked     bool
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicyhistories,verbs=get;list;watch;create;patch;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=restoreactivecommits,verbs=get;list;watch;create;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile moves hydrated commits from the proposed branch to the active branch of one environment
// by keeping a PullRequest open while the dry SHAs differ and merging it once every proposed commit
// status is successful.
//
//nolint:gocyclo // The reconcile order is normative; keeping the steps inline keeps that order visible.
func (r *ChangeTransferPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicy")
	startTime := time.Now()

	var ctp promoterv1alpha1.ChangeTransferPolicy
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &ctp, r.Client, r.Recorder, constants.ChangeTransferPolicyControllerFieldOwner, &result, &err, &previousReady)

	if err := r.Get(ctx, req.NamespacedName, &ctp); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("ChangeTransferPolicy not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get ChangeTransferPolicy: %w", err)
	}

	if deleted, err := r.handleFinalizer(ctx, &ctp); err != nil || deleted {
		return ctrl.Result{}, err
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&ctp)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	// Upsert the history object before any git work so a deleted one is recreated on the next reconcile.
	if err := r.upsertChangeTransferPolicyHistory(ctx, &ctp); err != nil {
		return ctrl.Result{}, err
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, &ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// Each ChangeTransferPolicy uses its own clone identity, so it can run concurrently with the history
	// controller's clone of the same repository.
	gitOperations := git.NewEnvironmentOperations(gitRepo, gitAuthProvider, ctp.Namespace+"/"+ctp.Name)

	if err := gitOperations.CloneRepo(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to clone repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	if err := gitOperations.SnapshotRemoteRefs(ctx, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch); err != nil {
		logger.V(4).Info("failed to snapshot remote refs, falling back to per-ref probes", "error", err)
	}

	if err := gitOperations.FetchNotes(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to fetch git notes: %w", err)
	}

	if err := r.handlePRFinalizerRemoval(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to handle PR finalizer removal: %w", err)
	}

	prev := *ctp.Status.DeepCopy()

	if err := r.calculateStatus(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to calculate ChangeTransferPolicy status: %w", err)
	}

	r.emitPromotionLifecycleEvents(&ctp, &prev)

	if err := r.deleteSupersededRestoreActiveCommits(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to delete superseded RestoreActiveCommits: %w", err)
	}

	if err := r.adoptRestoreTip(ctx, &ctp, gitOperations); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to adopt restore tip as RestoreActiveCommit: %w", err)
	}

	gate, err := r.evaluateRevertGate(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to evaluate revert gate: %w", err)
	}

	merged, err := r.mergeOursForConflicts(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to git merge for conflict resolution: %w", err)
	}
	if merged {
		// The proposed branch moved. Do not touch the PullRequest in this pass so it never carries a
		// stale mergeSha; the next reconcile picks up the new proposed tip.
		return ctrl.Result{RequeueAfter: ctpOursMergeRequeue}, nil
	}

	pr, err := r.createOrUpdatePullRequest(ctx, &ctp, gitOperations, gate)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set promotion state: %w", err)
	}
	if pr != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)
	}

	mergedPR, err := r.mergePullRequests(ctx, &ctp, gate, pr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to merge pull requests: %w", err)
	}
	if mergedPR != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, mergedPR)
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpProposedHydratedShaField, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Proposed.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for %s: %w", ctpProposedHydratedShaField, err)
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpActiveHydratedShaField, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Active.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for %s: %w", ctpActiveHydratedShaField, err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
	// The cache is not started during SetupWithManager, so we must use the non-cached API reader.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy max concurrent reconciles: %w", err)
	}

	// External enqueue requests from other controllers. Sends block when the buffer is full, which gives
	// callers natural backpressure.
	externalEnqueueChan := make(chan event.GenericEvent, ctpEnqueueBuffer)
	r.enqueueFunc = func(namespace, name string) {
		ctp := &promoterv1alpha1.ChangeTransferPolicy{}
		ctp.SetNamespace(namespace)
		ctp.SetName(name)

		select {
		case externalEnqueueChan <- event.GenericEvent{Object: ctp}:
		default:
			log.FromContext(ctx).Info("ChangeTransferPolicy enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			externalEnqueueChan <- event.GenericEvent{Object: ctp}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(predicate.Or(
			predicate.GenerationChangedPredicate{},
			predicate.AnnotationChangedPredicate{},
		))).
		Owns(&promoterv1alpha1.PullRequest{}, builder.WithPredicates(pullRequestUpdateEnqueuesChangeTransferPolicyPredicate())).
		// Recreate a deleted history object right away.
		Owns(&promoterv1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Watches(&promoterv1alpha1.RestoreActiveCommit{},
			handler.EnqueueRequestsFromMapFunc(mapRestoreActiveCommitToChangeTransferPolicy),
			builder.WithPredicates(restoreActiveCommitEnqueuesChangeTransferPolicyPredicate())).
		WatchesRawSource(source.Channel(externalEnqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// mapRestoreActiveCommitToChangeTransferPolicy maps a RestoreActiveCommit to the ChangeTransferPolicy
// named by its spec.promotionStrategyRef and spec.branch.
func mapRestoreActiveCommitToChangeTransferPolicy(_ context.Context, obj client.Object) []reconcile.Request {
	rc, ok := obj.(*promoterv1alpha1.RestoreActiveCommit)
	if !ok {
		return nil
	}
	ctpName := changeTransferPolicyNameForRevert(rc)
	if ctpName == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: rc.Namespace, Name: ctpName}}}
}

// restoreActiveCommitEnqueuesChangeTransferPolicyPredicate fires on Create and Delete, and on Update
// when the recorded restore (status.restoredFrom) or the blocked dry SHA changed.
func restoreActiveCommitEnqueuesChangeTransferPolicyPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRC, okOld := e.ObjectOld.(*promoterv1alpha1.RestoreActiveCommit)
			newRC, okNew := e.ObjectNew.(*promoterv1alpha1.RestoreActiveCommit)
			if !okOld || !okNew {
				return false
			}
			return oldRC.Status.RestoredFrom != newRC.Status.RestoredFrom ||
				oldRC.Status.BlockedDrySha != newRC.Status.BlockedDrySha
		},
	}
}

// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate lets only PullRequest updates through that the
// ChangeTransferPolicy acts on, which prevents a CTP to PR feedback loop.
func pullRequestUpdateEnqueuesChangeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return true },
		DeleteFunc: func(event.DeleteEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPR, okOld := e.ObjectOld.(*promoterv1alpha1.PullRequest)
			newPR, okNew := e.ObjectNew.(*promoterv1alpha1.PullRequest)
			if !okOld || !okNew {
				return false
			}
			if oldPR.Generation != newPR.Generation {
				return true
			}
			if controllerutil.ContainsFinalizer(oldPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) !=
				controllerutil.ContainsFinalizer(newPR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
				return true
			}
			if oldPR.Status.State != newPR.Status.State {
				return true
			}
			if oldPR.Status.ID == "" && newPR.Status.ID != "" {
				return true
			}
			return readyConditionStatus(oldPR.Status.Conditions) != readyConditionStatus(newPR.Status.Conditions)
		},
	}
}

// readyConditionStatus returns the Ready condition status, or "" when the condition is missing.
func readyConditionStatus(conditions []metav1.Condition) metav1.ConditionStatus {
	cond := meta.FindStatusCondition(conditions, string(promoterConditions.Ready))
	if cond == nil {
		return ""
	}
	return cond.Status
}

// ---------------------------------------------------------------------------------------------------
// Finalizer and history object
// ---------------------------------------------------------------------------------------------------

// handleFinalizer manages the ChangeTransferPolicy cleanup finalizer. It returns true when the
// ChangeTransferPolicy is being deleted and no further reconciliation should happen.
func (r *ChangeTransferPolicyReconciler) handleFinalizer(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (bool, error) {
	if ctp.DeletionTimestamp.IsZero() {
		if controllerutil.AddFinalizer(ctp, promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer) {
			if err := r.Update(ctx, ctp); err != nil {
				return false, fmt.Errorf("failed to add finalizer: %w", err)
			}
		}
		return false, nil
	}

	if !controllerutil.ContainsFinalizer(ctp, promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer) {
		return true, nil
	}

	if err := r.cleanupForDeletedChangeTransferPolicy(ctx, ctp); err != nil {
		return false, fmt.Errorf("failed to clean up PullRequest finalizers for deleted ChangeTransferPolicy: %w", err)
	}

	controllerutil.RemoveFinalizer(ctp, promoterv1alpha1.ChangeTransferPolicyPullRequestCleanupFinalizer)
	if err := r.Update(ctx, ctp); err != nil {
		return true, fmt.Errorf("failed to remove finalizer: %w", err)
	}
	return true, nil
}

// cleanupForDeletedChangeTransferPolicy deletes the history object and releases the CTP finalizer on
// every PullRequest of the policy.
func (r *ChangeTransferPolicyReconciler) cleanupForDeletedChangeTransferPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	historyName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)
	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = historyName
	history.Namespace = ctp.Namespace
	if err := r.Delete(ctx, history); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ChangeTransferPolicyHistory %q: %w", historyName, err)
	}

	prList, err := r.listChangeTransferPolicyPullRequests(ctx, ctp)
	if err != nil {
		return err
	}
	for i := range prList.Items {
		var livePR promoterv1alpha1.PullRequest
		if err := r.Get(ctx, client.ObjectKeyFromObject(&prList.Items[i]), &livePR); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get PullRequest %q: %w", prList.Items[i].Name, err)
		}
		if !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
			continue
		}
		if err := r.applyPullRequest(ctx, &livePR, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove CTP finalizer from PullRequest %q: %w", livePR.Name, err)
		}
	}
	return nil
}

// upsertChangeTransferPolicyHistory applies the ChangeTransferPolicyHistory owned by this policy.
func (r *ChangeTransferPolicyReconciler) upsertChangeTransferPolicyHistory(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	historyName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)

	historyLabels := make(map[string]string, len(ctp.Labels)+2)
	for k, v := range ctp.Labels {
		historyLabels[k] = v
	}
	historyLabels[promoterv1alpha1.ChangeTransferPolicyLabel] = utils.KubeSafeLabel(ctp.Name)
	historyLabels = utils.StampInstanceIDLabel(historyLabels)

	spec := acv1alpha1.ChangeTransferPolicyHistorySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ctp.Spec.RepositoryReference.Name)).
		WithActiveBranch(ctp.Spec.ActiveBranch)
	if ctp.Spec.ActivePath != "" {
		spec = spec.WithActivePath(ctp.Spec.ActivePath)
	}

	historyApply := acv1alpha1.ChangeTransferPolicyHistory(historyName, ctp.Namespace).
		WithLabels(historyLabels).
		WithOwnerReferences(ctpOwnerReference(ctp)).
		WithSpec(spec)

	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = historyName
	history.Namespace = ctp.Namespace
	if err := r.Patch(ctx, history, utils.ApplyPatch{ApplyConfig: historyApply}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %q: %w", historyName, err)
	}
	return nil
}

// ctpOwnerReference returns a controller owner reference to the ChangeTransferPolicy.
func ctpOwnerReference(ctp *promoterv1alpha1.ChangeTransferPolicy) *acmetav1.OwnerReferenceApplyConfiguration {
	return acmetav1.OwnerReference().
		WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
		WithKind("ChangeTransferPolicy").
		WithName(ctp.Name).
		WithUID(ctp.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}

// ---------------------------------------------------------------------------------------------------
// PullRequest helpers
// ---------------------------------------------------------------------------------------------------

// changeTransferPolicyPullRequestLabels returns the labels that identify the PullRequests of a policy.
func changeTransferPolicyPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy) map[string]string {
	return map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
	}
}

// listChangeTransferPolicyPullRequests lists the PullRequests of a policy. The error is not wrapped
// with call-site context.
func (r *ChangeTransferPolicyReconciler) listChangeTransferPolicyPullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PullRequestList, error) {
	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList, client.InNamespace(ctp.Namespace), client.MatchingLabels(changeTransferPolicyPullRequestLabels(ctp))); err != nil {
		return nil, err //nolint:wrapcheck // callers wrap with their own context
	}
	return &prList, nil
}

// applyPullRequest server-side applies a PullRequest apply configuration and decodes the result into pr.
func (r *ChangeTransferPolicyReconciler) applyPullRequest(ctx context.Context, pr *promoterv1alpha1.PullRequest, applyConfig *acv1alpha1.PullRequestApplyConfiguration) error {
	return r.Patch(ctx, pr, utils.ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership) //nolint:wrapcheck // callers wrap
}

// pullRequestApplyOwnedByChangeTransferPolicy builds the apply configuration with which this controller
// owns a PullRequest. With includeCTPFinalizer false the finalizer field is omitted, so SSA drops the
// CTP finalizer on PR that this field manager owned.
func pullRequestApplyOwnedByChangeTransferPolicy(pr *promoterv1alpha1.PullRequest, specStateOverride *promoterv1alpha1.PullRequestState, includeCTPFinalizer bool) *acv1alpha1.PullRequestApplyConfiguration {
	state := pr.Spec.State
	if specStateOverride != nil {
		state = *specStateOverride
	}

	spec := acv1alpha1.PullRequestSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(pr.Spec.RepositoryReference.Name)).
		WithTitle(pr.Spec.Title).
		WithTargetBranch(pr.Spec.TargetBranch).
		WithSourceBranch(pr.Spec.SourceBranch).
		WithMergeSha(pr.Spec.MergeSha).
		WithState(state)
	if pr.Spec.Description != "" {
		spec = spec.WithDescription(pr.Spec.Description)
	}
	if pr.Spec.Commit.Message != "" {
		spec = spec.WithCommit(acv1alpha1.CommitConfiguration().WithMessage(pr.Spec.Commit.Message))
	}
	switch {
	case len(pr.Spec.Labels) > 0:
		spec = spec.WithLabels(pr.Spec.Labels...)
	case pr.Spec.Labels != nil:
		spec.Labels = []string{}
	}

	applyConfig := acv1alpha1.PullRequest(pr.Name, pr.Namespace)
	if pr.Labels != nil {
		applyConfig = applyConfig.WithLabels(pr.Labels)
	}
	for _, ref := range pr.OwnerReferences {
		ownerRef := acmetav1.OwnerReference().
			WithAPIVersion(ref.APIVersion).
			WithKind(ref.Kind).
			WithName(ref.Name).
			WithUID(ref.UID).
			WithController(ref.Controller != nil && *ref.Controller).
			WithBlockOwnerDeletion(ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion)
		applyConfig = applyConfig.WithOwnerReferences(ownerRef)
	}
	if includeCTPFinalizer {
		applyConfig = applyConfig.WithFinalizers(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
	}
	return applyConfig.WithSpec(spec)
}

// tooManyPRsError reports that a policy has more than one PullRequest.
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error {
	names := make([]string, 0, len(pr.Items))
	for i := range pr.Items {
		names = append(names, pr.Items[i].Name)
	}
	if len(names) > 3 {
		return fmt.Errorf("found more than one open PullRequest: %s and %d more", strings.Join(names[:3], ", "), len(names)-3)
	}
	return fmt.Errorf("found more than one open PullRequest: %s", strings.Join(names, ", "))
}

// ---------------------------------------------------------------------------------------------------
// PullRequest finalizer release and promotion history note
// ---------------------------------------------------------------------------------------------------

// handlePRFinalizerRemoval writes the promotion-history note for a terminating PullRequest and releases
// the CTP finalizer on it once the ChangeTransferPolicy status has caught up with its final state.
func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	prList, err := r.listChangeTransferPolicyPullRequests(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for finalizer check: %w", err)
	}
	if len(prList.Items) == 0 {
		return nil
	}
	if len(prList.Items) > 1 {
		return tooManyPRsError(prList)
	}

	var livePR promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKeyFromObject(&prList.Items[0]), &livePR); err != nil {
		return fmt.Errorf("failed to get PullRequest for finalizer removal: %w", err)
	}

	if livePR.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		return nil
	}

	if err := r.ensurePromotionHistoryNote(ctx, ctp, gitOperations, &livePR); err != nil {
		r.recordEventf(ctp, nil, "Warning", constants.PromotionHistoryNoteFailedReason, "WritingPromotionHistoryNote", constants.PromotionHistoryNoteFailedMessage, livePR.Name, err)
		return fmt.Errorf("failed to write promotion history note for PullRequest %q: %w", livePR.Name, err)
	}

	status := ctp.Status.PullRequest
	if status == nil ||
		status.ID != livePR.Status.ID ||
		status.State != livePR.Status.State ||
		status.MergedTargetSha != livePR.Status.MergedTargetSha ||
		!pullRequestStatusIsFinalized(&livePR) {
		logger.V(4).Info("waiting for ChangeTransferPolicy status to catch up before releasing the PullRequest finalizer", "pullRequest", livePR.Name)
		return nil
	}

	if err := r.applyPullRequest(ctx, &livePR, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)); err != nil {
		return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
	}
	logger.Info("Released CTP finalizer on PullRequest", "pullRequest", livePR.Name)
	return nil
}

// ensurePromotionHistoryNote writes the promotion-history note for a merged PullRequest unless the
// merge commit already carries one.
func (r *ChangeTransferPolicyReconciler) ensurePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged || livePR.Status.MergedTargetSha == "" {
		return nil
	}
	mergedTargetSha := livePR.Status.MergedTargetSha

	existing, err := gitOperations.GetHistoryNote(ctx, mergedTargetSha)
	if err != nil {
		return fmt.Errorf("failed to check for an existing history note on merge commit %q: %w", mergedTargetSha, err)
	}
	if len(existing) > 0 {
		return nil
	}

	// Make sure the merge commit is in the clone.
	if _, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha); err != nil {
		return fmt.Errorf("failed to fetch active branch %q before writing promotion history note: %w", ctp.Spec.ActiveBranch, err)
	}

	if err := r.writePromotionHistoryNote(ctx, ctp, gitOperations, livePR); err != nil {
		return err
	}

	if r.EnqueueCTPH != nil {
		r.EnqueueCTPH(ctp.Namespace, utils.GetChangeTransferPolicyHistoryName(ctp.Name))
	}
	return nil
}

// writePromotionHistoryNote writes the trailers of a merged PullRequest's commit message as a
// promotion-history git note on its merge commit, reconciled with the dry SHA the merge commit carries.
func (r *ChangeTransferPolicyReconciler) writePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)

	if livePR.Status.State != promoterv1alpha1.PullRequestMerged {
		return nil
	}

	noteTrailers, err := git.ParseTrailersFromMessage(ctx, livePR.Spec.Commit.Message)
	if err != nil {
		return fmt.Errorf("failed to parse trailers from PullRequest commit message: %w", err)
	}
	mergedTargetSha := livePR.Status.MergedTargetSha
	if len(noteTrailers) == 0 || mergedTargetSha == "" {
		return nil
	}

	if len(noteTrailers[constants.TrailerPullRequestMergeTime]) == 0 {
		mergeCommit, err := gitOperations.GetShaMetadataFromGit(ctx, mergedTargetSha)
		if err != nil {
			return fmt.Errorf("failed to get commit time for merge commit %q: %w", mergedTargetSha, err)
		}
		noteTrailers[constants.TrailerPullRequestMergeTime] = []string{mergeCommit.CommitTime.Format(time.RFC3339)}
	}

	mergedDrySha := ""
	mergedMeta, err := gitOperations.GetShaMetadataFromFile(ctx, mergedTargetSha, ctp.Spec.ActivePath)
	if err != nil {
		var malformed *git.MalformedHydratorMetadataError
		if !errors.As(err, &malformed) {
			return fmt.Errorf("failed to read dry sha from merge commit %q: %w", mergedTargetSha, err)
		}
		logger.Info("merge commit has malformed hydrator metadata, keeping the snapshot dry SHA", "sha", mergedTargetSha, "error", err)
	} else {
		mergedDrySha = mergedMeta.Sha
	}

	snapshotDrySha := getFirstTrailerValue(noteTrailers, constants.TrailerShaDryProposed)
	if mergedDrySha != "" && mergedDrySha != snapshotDrySha {
		r.recordEventf(ctp, nil, "Warning", constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason, "WritingPromotionHistoryNote",
			constants.PromotionHistoryNoteMergeCommitSnapshotMismatchMessage, livePR.Name, snapshotDrySha, mergedDrySha)
		noteTrailers[constants.TrailerShaDryProposed] = []string{mergedDrySha}
		parents, err := gitOperations.GetCommitParents(ctx, mergedTargetSha)
		if err != nil {
			logger.Info("failed to read merge commit parents, keeping the snapshot hydrated proposed SHA", "sha", mergedTargetSha, "error", err)
		} else if len(parents) >= 2 {
			noteTrailers[constants.TrailerShaHydratedProposed] = []string{parents[1]}
		}
		noteTrailers[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
	}

	if err := gitOperations.SetHistoryNote(ctx, mergedTargetSha, noteTrailers); err != nil {
		return fmt.Errorf("failed to set history note on merge commit %q: %w", mergedTargetSha, err)
	}
	logger.Info("Wrote promotion history note", "sha", mergedTargetSha, "pullRequest", livePR.Name)
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Status computation
// ---------------------------------------------------------------------------------------------------

// calculateStatus computes status.active, status.proposed and status.pullRequest.
func (r *ChangeTransferPolicyReconciler) calculateStatus(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	proposedSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ProposedBranch, ctp.Status.Proposed.Hydrated.Sha)
	if err != nil {
		if strings.Contains(err.Error(), "couldn't find remote ref") {
			return fmt.Errorf("failed to get SHAs for proposed branch %q: %w (this branch may not exist yet - check if your hydrator is running and has processed this branch)", ctp.Spec.ProposedBranch, err)
		}
		return fmt.Errorf("failed to get SHAs for proposed branch %q: %w", ctp.Spec.ProposedBranch, err)
	}

	activeSha, err := gitOperations.GetBranchSha(ctx, ctp.Spec.ActiveBranch, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return fmt.Errorf("failed to get SHAs for active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}

	if err := gitOperations.LoadCommitAndMetadataBlobs(ctx, ctp.Spec.ActivePath, activeSha, proposedSha); err != nil {
		return fmt.Errorf("failed to prefetch commit metadata objects: %w", err)
	}

	if err := r.setCommitMetadata(ctx, ctp, gitOperations, activeSha, proposedSha); err != nil {
		return fmt.Errorf("failed to set commit metadata: %w", err)
	}

	if err := r.validateProposedDryMetadata(ctp); err != nil {
		return err
	}

	if err := r.setCommitStatusState(ctx, ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActiveCommitStatuses, &ctp.Status.Active); err != nil {
		var tooMany *TooManyMatchingShaError
		if errors.As(err, &tooMany) {
			r.recordEventf(ctp, nil, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaActiveMessage)
		}
		return fmt.Errorf("failed to set active commit status state: %w", err)
	}

	if err := r.setCommitStatusState(ctx, ctp.Status.Proposed.Hydrated.Sha, ctp.Spec.ProposedCommitStatuses, &ctp.Status.Proposed); err != nil {
		var tooMany *TooManyMatchingShaError
		if errors.As(err, &tooMany) {
			r.recordEventf(ctp, nil, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaProposedMessage)
		}
		return fmt.Errorf("failed to set proposed commit status state: %w", err)
	}

	if err := r.setPullRequestState(ctx, ctp); err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}

	return nil
}

// setCommitMetadata fills the dry and hydrated metadata of both branches and the proposed hydrator note.
func (r *ChangeTransferPolicyReconciler) setCommitMetadata(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, activeSha, proposedSha string) error {
	activeDry, err := gitOperations.GetShaMetadataFromFile(ctx, activeSha, ctp.Spec.ActivePath)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by the caller
	}
	proposedDry, err := gitOperations.GetShaMetadataFromFile(ctx, proposedSha, ctp.Spec.ActivePath)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by the caller
	}
	activeHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, activeSha)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by the caller
	}
	activeHydrated.Body = removeKnownTrailers(activeHydrated.Body)
	proposedHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by the caller
	}

	ctp.Status.Active.Dry = activeDry
	ctp.Status.Proposed.Dry = proposedDry
	ctp.Status.Active.Hydrated = activeHydrated
	ctp.Status.Proposed.Hydrated = proposedHydrated

	note, err := gitOperations.FindMatchingHydratorNote(ctx, proposedSha, proposedDry.Sha, git.MaxHydratorNoteFirstParentWalk)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by the caller
	}
	if note != nil {
		ctp.Status.Proposed.Note = &promoterv1alpha1.HydratorMetadata{DrySha: note.DrySha}
	} else {
		// nil is the cleared state; an empty struct would fail SSA null validation.
		ctp.Status.Proposed.Note = nil
	}
	return nil
}

// validateProposedDryMetadata fails when the proposed branch has a hydrated commit of its own but no
// dry SHA could be read from hydrator.metadata.
func (r *ChangeTransferPolicyReconciler) validateProposedDryMetadata(ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ctp.Status.Proposed.Dry.Sha != "" || ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return nil
	}

	metadataPath := hydratorMetadataFile
	if ctp.Spec.ActivePath != "" {
		metadataPath = path.Join(ctp.Spec.ActivePath, hydratorMetadataFile)
	}
	proposedHydratedSha := ctp.Status.Proposed.Hydrated.Sha

	msg := fmt.Sprintf("proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit", ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	if ctp.Spec.ActivePath != "" {
		msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %q", ctp.Spec.ActivePath)
	}
	if ctp.Status.Proposed.Note != nil && ctp.Status.Proposed.Note.DrySha != "" {
		msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", ctp.Status.Proposed.Note.DrySha)
	}

	r.recordEventf(ctp, nil, "Warning", constants.MissingProposedHydratorMetadataReason, "EvaluatingPromotion",
		constants.MissingProposedHydratorMetadataMessage, ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	return errors.New(msg)
}

// setCommitStatusState replaces branchState.CommitStatuses with one entry per selector, read from the
// CommitStatus objects for sha.
func (r *ChangeTransferPolicyReconciler) setCommitStatusState(ctx context.Context, sha string, selectors []promoterv1alpha1.CommitStatusSelector, branchState *promoterv1alpha1.CommitBranchState) error {
	statuses := make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(selectors))
	var tooManyErr error

	for _, selector := range selectors {
		var csList promoterv1alpha1.CommitStatusList
		if err := r.List(ctx, &csList,
			client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: utils.KubeSafeLabel(selector.Key)},
			client.MatchingFields{commitStatusShaField: sha},
		); err != nil {
			return fmt.Errorf("failed to list CommitStatuses for key %q and SHA %q: %w", selector.Key, sha, err)
		}

		switch len(csList.Items) {
		case 1:
			cs := csList.Items[0]
			phase := string(cs.Spec.Phase)
			if phase == "" {
				phase = string(promoterv1alpha1.CommitPhasePending)
			}
			statuses = append(statuses, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       phase,
				Url:         cs.Spec.Url,
				Description: cs.Spec.Description,
			})
		case 0:
			statuses = append(statuses, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       string(promoterv1alpha1.CommitPhasePending),
				Description: missingCommitStatusDescription,
			})
		default:
			statuses = append(statuses, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:   selector.Key,
				Phase: string(promoterv1alpha1.CommitPhasePending),
			})
			tooManyErr = NewTooManyMatchingShaError(selector.Key, csList.Items)
		}
	}

	branchState.CommitStatuses = statuses
	return tooManyErr
}

// setPullRequestState mirrors the policy's PullRequest status into status.pullRequest.
func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	prList, err := r.listChangeTransferPolicyPullRequests(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests: %w", err)
	}
	if len(prList.Items) == 0 {
		return nil
	}
	if len(prList.Items) > 1 {
		return tooManyPRsError(prList)
	}

	pr := prList.Items[0]
	if pr.Status.ID == "" && pr.Status.State == "" {
		// A successor PullRequest the PullRequest controller has not reconciled yet. nil is the cleared
		// state; an all-empty struct would fail SSA null validation.
		ctp.Status.PullRequest = nil
	} else {
		if ctp.Status.PullRequest == nil {
			ctp.Status.PullRequest = &promoterv1alpha1.PullRequestCommonStatus{}
		}
		ctp.Status.PullRequest.ID = pr.Status.ID
		ctp.Status.PullRequest.State = pr.Status.State
		ctp.Status.PullRequest.PRCreationTime = pr.Status.PRCreationTime
		ctp.Status.PullRequest.Url = pr.Status.Url
		ctp.Status.PullRequest.MergedTargetSha = pr.Status.MergedTargetSha
		ctp.Status.PullRequest.ExternallyMergedOrClosed = pr.Status.ExternallyMergedOrClosed
	}

	if !pr.DeletionTimestamp.IsZero() && controllerutil.ContainsFinalizer(&pr, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		// Reconcile again once this status is persisted so handlePRFinalizerRemoval can release the finalizer.
		if r.enqueueFunc != nil {
			r.enqueueFunc(ctp.Namespace, ctp.Name)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------------------------------

// emitPromotionLifecycleEvents records PromotionStarted, PromotionBlocked and PromotionCompleted events
// on transitions between prev and the current status.
func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus) {
	cur := &ctp.Status
	if prev == nil {
		prev = &promoterv1alpha1.ChangeTransferPolicyStatus{}
	}

	pendingNow := cur.Proposed.Dry.Sha != "" && cur.Proposed.Dry.Sha != cur.Active.Dry.Sha
	pendingBefore := prev.Proposed.Dry.Sha != "" && prev.Proposed.Dry.Sha != prev.Active.Dry.Sha
	newAttempt := pendingNow && (!pendingBefore || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)

	if newAttempt {
		r.recordEventf(ctp, nil, "Normal", constants.PromotionStartedReason, "Promoting", constants.PromotionStartedMessage,
			cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cur.Active.Dry.Sha)
	}

	if pendingNow {
		prevPhases := make(map[string]string, len(prev.Proposed.CommitStatuses))
		for _, cs := range prev.Proposed.CommitStatuses {
			prevPhases[cs.Key] = cs.Phase
		}
		for _, cs := range cur.Proposed.CommitStatuses {
			if cs.Phase == string(promoterv1alpha1.CommitPhaseSuccess) {
				continue
			}
			prevPhase, seen := prevPhases[cs.Key]
			if !newAttempt && seen && prevPhase == cs.Phase {
				continue
			}
			eventType := "Normal"
			if cs.Phase == string(promoterv1alpha1.CommitPhaseFailure) {
				eventType = "Warning"
			}
			r.recordEventf(ctp, nil, eventType, constants.PromotionBlockedReason, "Promoting", constants.PromotionBlockedMessage,
				cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cs.Key, cs.Phase)
		}
	}

	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		r.recordEventf(ctp, nil, "Normal", constants.PromotionCompletedReason, "Promoting", constants.PromotionCompletedMessage,
			ctp.Spec.ActiveBranch, cur.Active.Dry.Sha, prev.Active.Dry.Sha)
	}
}

// ---------------------------------------------------------------------------------------------------
// Restore gate
// ---------------------------------------------------------------------------------------------------

// changeTransferPolicyNameForRevert returns the name of the ChangeTransferPolicy a RestoreActiveCommit
// targets, or "" when its PromotionStrategy reference or branch is empty.
func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc == nil || rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
}

// listRestoreActiveCommitsForPolicy returns the RestoreActiveCommits that target ctp and are not being
// deleted.
func (r *ChangeTransferPolicyReconciler) listRestoreActiveCommitsForPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	var rcList promoterv1alpha1.RestoreActiveCommitList
	if err := r.List(ctx, &rcList, client.InNamespace(ctp.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	result := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(rcList.Items))
	for i := range rcList.Items {
		rc := rcList.Items[i]
		if !rc.DeletionTimestamp.IsZero() {
			continue
		}
		if changeTransferPolicyNameForRevert(&rc) != ctp.Name {
			continue
		}
		result = append(result, rc)
	}
	return result, nil
}

// evaluateRevertGate computes the restore state for this reconcile.
func (r *ChangeTransferPolicyReconciler) evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (revertGate, error) {
	rcs, err := r.listRestoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return revertGate{}, err
	}
	for i := range rcs {
		if rcs[i].Status.RestoredFrom != rcs[i].Spec.Sha {
			return revertGate{pendingRevert: rcs[i].Name}, nil
		}
	}

	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return revertGate{}, nil
	}

	state, err := readRestoreBlockState(ctx, gitOperations, tip, ctp.Spec.ActivePath)
	if err != nil {
		return revertGate{}, err
	}
	return revertGate{
		isRestoreTip:  state.IsRestore,
		unblocked:     state.Unblocked,
		blockedDrySha: state.BlockedDrySha,
	}, nil
}

// readRestoreBlockState prefetches the history note of tip and reads its restore block state.
func readRestoreBlockState(ctx context.Context, gitOperations *git.EnvironmentOperations, tip, activePath string) (git.RestoreBlock, error) {
	if err := gitOperations.LoadHistoryNotes(ctx, tip); err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to prefetch history note for active tip %q: %w", tip, err)
	}
	state, err := gitOperations.RestoreBlockState(ctx, tip, activePath)
	if err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to read restore gate for active tip %q: %w", tip, err)
	}
	return state, nil
}

// skipPullRequestAfterRevert reports whether no PullRequest should be opened or updated because of a
// restore.
func (r *ChangeTransferPolicyReconciler) skipPullRequestAfterRevert(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, gitOperations *git.EnvironmentOperations) (bool, error) {
	if gate.pendingRevert != "" {
		return true, nil
	}
	if gate.isRestoreTip && !gate.unblocked && gate.blockedDrySha != "" && gate.blockedDrySha == ctp.Status.Proposed.Dry.Sha {
		return true, nil
	}
	if !gate.isRestoreTip {
		return false, nil
	}
	contained, err := gitOperations.CommitIsAncestor(ctx, ctp.Status.Proposed.Hydrated.Sha, ctp.Status.Active.Hydrated.Sha)
	if err != nil {
		return false, fmt.Errorf("failed to check whether proposed commit is contained in active branch %q: %w", ctp.Spec.ActiveBranch, err)
	}
	return contained, nil
}

// restoreActiveCommitSuperseded reports whether a restore at activeSha is behind the active tip.
func restoreActiveCommitSuperseded(activeSha, tip string, isAncestor bool) bool {
	if activeSha == "" || tip == "" || activeSha == tip {
		return false
	}
	return isAncestor
}

// commitNotInClone reports whether err says a commit is not present in the clone.
func commitNotInClone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Not a valid object name") ||
		strings.Contains(msg, "Not a valid commit name") ||
		strings.Contains(msg, "not our ref")
}

// deleteSupersededRestoreActiveCommits deletes RestoreActiveCommits whose restore commit is behind the
// active tip.
func (r *ChangeTransferPolicyReconciler) deleteSupersededRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}

	rcs, err := r.listRestoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}

	for i := range rcs {
		rc := &rcs[i]
		activeSha := rc.Status.ActiveSha
		if activeSha == "" {
			continue
		}
		isAncestor, err := gitOperations.CommitIsAncestor(ctx, activeSha, tip)
		if err != nil {
			if commitNotInClone(err) {
				logger.V(4).Info("restore commit not in clone, keeping RestoreActiveCommit", "name", rc.Name, "activeSha", activeSha)
				continue
			}
			return fmt.Errorf("failed to check whether RestoreActiveCommit %q restore %q is behind active tip %q: %w", rc.Name, activeSha, tip, err)
		}
		if !restoreActiveCommitSuperseded(activeSha, tip, isAncestor) {
			continue
		}

		r.recordEventf(ctp, nil, "Normal", constants.RestoreSupersededReason, "Deleting", constants.RestoreSupersededMessage, rc.Name, activeSha, tip)
		if err := r.Delete(ctx, rc); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete superseded RestoreActiveCommit %q: %w", rc.Name, err)
		}
	}
	return nil
}

// adoptRestoreTip creates a RestoreActiveCommit for a restore commit at the active tip that no
// RestoreActiveCommit describes (for example a restore written by hand), so the hold is visible and
// can be released the usual way.
func (r *ChangeTransferPolicyReconciler) adoptRestoreTip(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}

	rcs, err := r.listRestoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	if len(rcs) > 0 {
		return nil
	}

	state, err := readRestoreBlockState(ctx, gitOperations, tip, ctp.Spec.ActivePath)
	if err != nil {
		return err
	}
	if !state.IsRestore || state.Unblocked || state.RestoredFrom == "" {
		return nil
	}

	ps, err := r.getOwningPromotionStrategy(ctx, ctp)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if ps == nil {
		return nil
	}

	name := utils.KubeSafeUniqueName(ctp.Name + "-restore-" + state.RestoredFrom)
	rc := &promoterv1alpha1.RestoreActiveCommit{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ctp.Namespace,
			Labels: utils.StampInstanceIDLabel(map[string]string{
				promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ps.Name),
				promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
				promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
			}),
		},
		Spec: promoterv1alpha1.RestoreActiveCommitSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: ps.Name},
			Branch:               ctp.Spec.ActiveBranch,
			Sha:                  state.RestoredFrom,
		},
	}
	if err := r.Create(ctx, rc); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create RestoreActiveCommit %q for restore tip %q: %w", name, tip, err)
	}

	r.recordEventf(ctp, nil, "Normal", constants.RestoreAdoptedReason, "Adopting", constants.RestoreAdoptedMessage, name, state.RestoredFrom, tip)
	return nil
}

// ---------------------------------------------------------------------------------------------------
// Ours-merge for conflicts
// ---------------------------------------------------------------------------------------------------

// mergeOursForConflicts merges the active branch into the proposed branch with the 'ours' strategy when
// the two conflict. It reports whether a merge was pushed.
func (r *ChangeTransferPolicyReconciler) mergeOursForConflicts(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (bool, error) {
	proposedHydrated := ctp.Status.Proposed.Hydrated.Sha
	if proposedHydrated != "" && proposedHydrated == ctp.Status.Active.Hydrated.Sha {
		return false, nil
	}

	proposedBranch := ctp.Spec.ProposedBranch
	activeBranch := ctp.Spec.ActiveBranch

	conflict, err := gitOperations.HasConflict(ctx, proposedBranch, activeBranch)
	if err != nil {
		return false, fmt.Errorf("failed to check for conflicts between branches %q and %q: %w", proposedBranch, activeBranch, err)
	}
	if !conflict {
		return false, nil
	}

	if ctp.Spec.ActivePath != "" {
		err = gitOperations.MergeWithOursStrategyForPath(ctx, proposedBranch, activeBranch, ctp.Spec.ActivePath)
	} else {
		err = gitOperations.MergeWithOursStrategy(ctx, proposedBranch, activeBranch)
	}
	if err != nil {
		return false, fmt.Errorf("failed to merge branches %q and %q with 'ours' strategy: %w", proposedBranch, activeBranch, err)
	}

	r.recordEventf(ctp, nil, "Normal", constants.ResolvedConflictReason, "ResolvingConflict", constants.ResolvedConflictMessage, proposedBranch, activeBranch)
	return true, nil
}

// ---------------------------------------------------------------------------------------------------
// PullRequest creation / update
// ---------------------------------------------------------------------------------------------------

// getOwningPromotionStrategy returns the controlling PromotionStrategy owner of ctp, or nil when there is
// none. The Get error is returned unwrapped.
func (r *ChangeTransferPolicyReconciler) getOwningPromotionStrategy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PromotionStrategy, error) {
	for _, ref := range ctp.OwnerReferences {
		if ref.Kind != "PromotionStrategy" || ref.Controller == nil || !*ref.Controller {
			continue
		}
		var ps promoterv1alpha1.PromotionStrategy
		if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ref.Name}, &ps); err != nil {
			return nil, err //nolint:wrapcheck // callers wrap
		}
		return &ps, nil
	}
	return nil, nil
}

// enqueuePullRequestsForCTP wakes the PullRequest controller for the policy's open PullRequests so an
// externally merged PullRequest is noticed and deleted quickly.
func (r *ChangeTransferPolicyReconciler) enqueuePullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueuePR == nil {
		return
	}
	if ctp.Status.PullRequest == nil || ctp.Status.PullRequest.ID == "" || ctp.Status.PullRequest.State != promoterv1alpha1.PullRequestOpen {
		return
	}
	prList, err := r.listChangeTransferPolicyPullRequests(ctx, ctp)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list PullRequests to enqueue")
		return
	}
	for i := range prList.Items {
		if !prList.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		r.EnqueuePR(prList.Items[i].Namespace, prList.Items[i].Name)
	}
}

// pullRequestRepoOwnerAndName returns the owner (or namespace/project) and name of the repository.
func pullRequestRepoOwnerAndName(gitRepo *promoterv1alpha1.GitRepository) (string, string, error) {
	spec := gitRepo.Spec
	switch {
	case spec.GitHub != nil:
		return spec.GitHub.Owner, spec.GitHub.Name, nil
	case spec.GitLab != nil:
		return spec.GitLab.Namespace, spec.GitLab.Name, nil
	case spec.Forgejo != nil:
		return spec.Forgejo.Owner, spec.Forgejo.Name, nil
	case spec.Gitea != nil:
		return spec.Gitea.Owner, spec.Gitea.Name, nil
	case spec.Fake != nil:
		return spec.Fake.Owner, spec.Fake.Name, nil
	case spec.BitbucketCloud != nil:
		return spec.BitbucketCloud.Owner, spec.BitbucketCloud.Name, nil
	case spec.BitbucketDataCenter != nil:
		return spec.BitbucketDataCenter.Project, spec.BitbucketDataCenter.Name, nil
	case spec.AzureDevOps != nil:
		return spec.AzureDevOps.Project, spec.AzureDevOps.Name, nil
	default:
		return "", "", errors.New("unsupported git repository type")
	}
}

// createOrUpdatePullRequest keeps the policy's PullRequest in line with the current status. It returns
// the applied (or terminal existing) PullRequest, or nil when no PullRequest is wanted.
//
//nolint:gocyclo // The steps follow the documented order.
func (r *ChangeTransferPolicyReconciler) createOrUpdatePullRequest(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	if ctp.Status.Proposed.Dry.Sha == ctp.Status.Active.Dry.Sha {
		logger.V(4).Info("proposed dry SHA matches active dry SHA, no pull request needed")
		r.enqueuePullRequestsForCTP(ctx, ctp)
		return nil, nil
	}

	skip, err := r.skipPullRequestAfterRevert(ctx, ctp, gate, gitOperations)
	if err != nil {
		return nil, err
	}
	if skip {
		logger.V(4).Info("skipping pull request because of a restore", "pendingRevert", gate.pendingRevert, "blockedDrySha", gate.blockedDrySha)
		return nil, nil
	}

	var gitRepo promoterv1alpha1.GitRepository
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name}, &gitRepo); err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	owner, repoName, err := pullRequestRepoOwnerAndName(&gitRepo)
	if err != nil {
		return nil, err
	}
	prName := utils.KubeSafeUniqueName(utils.GetPullRequestName(owner, repoName, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch))

	// Look at the existing PullRequest first: a terminal or terminating one is returned untouched.
	var existingPR promoterv1alpha1.PullRequest
	exists := true
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: prName}, &existingPR); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get existing PullRequest: %w", err)
		}
		exists = false
	}
	if exists {
		switch existingPR.Status.State {
		case promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestMergedOrClosed:
			logger.V(4).Info("existing PullRequest is terminal, leaving it untouched", "pullRequest", prName, "state", existingPR.Status.State)
			return &existingPR, nil
		}
		if !existingPR.DeletionTimestamp.IsZero() {
			logger.V(4).Info("existing PullRequest is being deleted, leaving it untouched", "pullRequest", prName)
			return &existingPR, nil
		}
	}

	ps, err := r.getOwningPromotionStrategy(ctx, ctp)
	if err != nil {
		psName := ""
		if ref := metav1.GetControllerOf(ctp); ref != nil {
			psName = ref.Name
		}
		return nil, fmt.Errorf("failed to get PromotionStrategy for template: %w",
			fmt.Errorf("failed to get PromotionStrategy %q in namespace %q: %w", psName, ctp.Namespace, err))
	}

	prTemplate, err := r.SettingsMgr.GetPullRequestControllersTemplate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pull request template from settings: %w", err)
	}
	templateData := map[string]any{
		"ChangeTransferPolicy": ctp,
		"PromotionStrategy":    ps,
	}
	title, description, err := TemplatePullRequest(prTemplate, templateData)
	if err != nil {
		return nil, err
	}
	renderedCommitMessage, err := TemplateCommitMessage(prTemplate, templateData)
	if err != nil {
		return nil, err
	}
	renderedCommitMessage = strings.TrimRight(renderedCommitMessage, "\n")

	commitMessage := renderedCommitMessage
	state := promoterv1alpha1.PullRequestOpen
	if exists {
		commitTrailers, err := pullRequestCommitTrailers(ctp, &existingPR)
		if err != nil {
			return nil, err
		}
		commitMessage = assembleCommitMessageWithTrailers(renderedCommitMessage, commitTrailers)
		state = existingPR.Spec.State
	}

	var specLabels []string
	if ctp.Spec.PullRequest != nil && ctp.Spec.PullRequest.Labels != nil && ctp.Spec.PullRequest.Labels.Expression != "" {
		desired, err := r.evaluatePullRequestLabels(ctp, ps)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate pull request labels: %w", err)
		}
		specLabels = desired
		if specLabels == nil {
			specLabels = []string{}
		}
	} else if exists {
		specLabels = existingPR.Spec.Labels
	}

	controllerRef := true
	draft := &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      prName,
			Namespace: ctp.Namespace,
			Labels:    utils.StampInstanceIDLabel(changeTransferPolicyPullRequestLabels(ctp)),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         promoterv1alpha1.GroupVersion.String(),
				Kind:               "ChangeTransferPolicy",
				Name:               ctp.Name,
				UID:                ctp.UID,
				Controller:         &controllerRef,
				BlockOwnerDeletion: &controllerRef,
			}},
		},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: ctp.Spec.RepositoryReference.Name},
			Title:               title,
			TargetBranch:        ctp.Spec.ActiveBranch,
			SourceBranch:        ctp.Spec.ProposedBranch,
			Description:         description,
			Commit:              promoterv1alpha1.CommitConfiguration{Message: commitMessage},
			MergeSha:            ctp.Status.Proposed.Hydrated.Sha,
			State:               state,
			Labels:              specLabels,
		},
	}

	applied := &promoterv1alpha1.PullRequest{}
	applied.Name = prName
	applied.Namespace = ctp.Namespace
	if err := r.applyPullRequest(ctx, applied, pullRequestApplyOwnedByChangeTransferPolicy(draft, nil, true)); err != nil {
		return nil, fmt.Errorf("failed to apply PullRequest %q: %w", prName, err)
	}

	if !exists {
		logger.Info("Created PullRequest", "pullRequest", prName)
		r.recordEventf(ctp, nil, "Normal", constants.PullRequestCreatedReason, "CreatingPullRequest", constants.PullRequestCreatedMessage, prName)
	}
	return applied, nil
}

// evaluatePullRequestLabels evaluates spec.pullRequest.labels.expression.
func (r *ChangeTransferPolicyReconciler) evaluatePullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy) ([]string, error) {
	desired, err := r.labelEvaluator.Evaluate(ctp.Spec.PullRequest.Labels.Expression, prlabels.ExpressionContext{
		Status:            ctp.Status,
		Spec:              ctp.Spec,
		PromotionStrategy: ps,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate pull request labels expression: %w", err)
	}
	return desired, nil
}

// pullRequestCommitTrailers builds the promotion trailers appended to an existing PullRequest's commit
// message.
func pullRequestCommitTrailers(ctp *promoterv1alpha1.ChangeTransferPolicy, existingPR *promoterv1alpha1.PullRequest) (trailers, error) {
	t := trailers{
		constants.TrailerPullRequestID:           existingPR.Status.ID,
		constants.TrailerPullRequestSourceBranch: ctp.Spec.ProposedBranch,
		constants.TrailerPullRequestTargetBranch: ctp.Spec.ActiveBranch,
		constants.TrailerPullRequestCreationTime: existingPR.Status.PRCreationTime.Format(time.RFC3339),
		constants.TrailerPullRequestUrl:          existingPR.Status.Url,
	}

	addStatuses := func(prefix string, statuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) error {
		for _, cs := range statuses {
			t[prefix+cs.Key+"-phase"] = cs.Phase
			t[prefix+cs.Key+"-url"] = cs.Url
			if cs.Description != "" {
				encoded, err := encodeTrailerDescription(cs.Description)
				if err != nil {
					return err
				}
				t[prefix+cs.Key+"-description"] = encoded
			}
		}
		return nil
	}
	if err := addStatuses(constants.TrailerCommitStatusActivePrefix, ctp.Status.Active.CommitStatuses); err != nil {
		return nil, err
	}
	if err := addStatuses(constants.TrailerCommitStatusProposedPrefix, ctp.Status.Proposed.CommitStatuses); err != nil {
		return nil, err
	}

	t[constants.TrailerShaHydratedActive] = ctp.Status.Active.Hydrated.Sha
	t[constants.TrailerShaHydratedProposed] = ctp.Status.Proposed.Hydrated.Sha
	t[constants.TrailerShaDryActive] = ctp.Status.Active.Dry.Sha
	t[constants.TrailerShaDryProposed] = ctp.Status.Proposed.Dry.Sha
	return t, nil
}

// assembleCommitMessageWithTrailers appends the trailers as the final paragraph of base.
func assembleCommitMessageWithTrailers(base string, commitTrailers trailers) string {
	if len(commitTrailers) == 0 {
		return base
	}
	if base == "" {
		if target := commitTrailers[constants.TrailerPullRequestTargetBranch]; target != "" {
			base = fmt.Sprintf("Promote to `%s`", target)
		} else {
			base = "Promote"
		}
	}
	return base + "\n\n" + commitTrailers.String()
}

// encodeTrailerDescription JSON-encodes a commit status description so it fits on one trailer line.
func encodeTrailerDescription(description string) (string, error) {
	encoded, err := json.Marshal(description)
	if err != nil {
		return "", fmt.Errorf("encode commit status description: %w", err)
	}
	return string(encoded), nil
}

// knownTrailerPrefixes are the trailer keys removeKnownTrailers drops from a commit body.
var knownTrailerPrefixes = []string{
	constants.TrailerPullRequestID,
	constants.TrailerPullRequestSourceBranch,
	constants.TrailerPullRequestTargetBranch,
	constants.TrailerPullRequestCreationTime,
	constants.TrailerPullRequestMergeTime,
	constants.TrailerPullRequestUrl,
	constants.TrailerCommitStatusActivePrefix,
	constants.TrailerCommitStatusProposedPrefix,
	constants.TrailerShaHydratedActive,
	constants.TrailerShaHydratedProposed,
	constants.TrailerShaDryActive,
	constants.TrailerShaDryProposed,
	constants.TrailerMergeCommitSnapshotMismatch,
	constants.TrailerRestoredFrom,
	constants.TrailerRestoreUnblockedAt,
}

// removeKnownTrailers drops every line that starts with a promoter trailer key.
func removeKnownTrailers(input string) string {
	lines := strings.Split(input, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		known := false
		for _, prefix := range knownTrailerPrefixes {
			if strings.HasPrefix(line, prefix) {
				known = true
				break
			}
		}
		if !known {
			kept = append(kept, line)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// getFirstTrailerValue returns the first value of key, or "" when there is none.
func getFirstTrailerValue(trailers map[string][]string, key string) string {
	values, ok := trailers[key]
	if !ok || len(values) == 0 {
		return ""
	}
	return values[0]
}

// ---------------------------------------------------------------------------------------------------
// Auto-merge
// ---------------------------------------------------------------------------------------------------

// mergePullRequests sets the policy's PullRequest spec.state to merged when every proposed commit status
// is successful, auto-merge is on and no restore holds promotion. fresh is the PullRequest applied
// earlier in this reconcile (may be nil); when it is the listed PullRequest it is used instead of the
// possibly older cached copy.
func (r *ChangeTransferPolicyReconciler) mergePullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate, fresh *promoterv1alpha1.PullRequest) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	for _, cs := range ctp.Status.Proposed.CommitStatuses {
		if cs.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return nil, nil
		}
	}
	if ctp.Spec.AutoMerge != nil && !*ctp.Spec.AutoMerge {
		return nil, nil
	}
	if gate.pendingRevert != "" {
		return nil, nil
	}
	if gate.isRestoreTip && !gate.unblocked {
		return nil, nil
	}

	prList, err := r.listChangeTransferPolicyPullRequests(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w", ctp.Name, ctp.Spec.ActiveBranch, err)
	}
	if len(prList.Items) > 1 {
		return nil, tooManyPRsError(prList)
	}
	if len(prList.Items) != 1 {
		return nil, nil
	}

	pr := &prList.Items[0]
	if fresh != nil && fresh.Name == pr.Name && fresh.Namespace == pr.Namespace && fresh.UID == pr.UID {
		pr = fresh.DeepCopy()
	}

	if pr.Status.State != promoterv1alpha1.PullRequestOpen || pr.Spec.State != promoterv1alpha1.PullRequestOpen {
		return pr, nil
	}

	if pr.Status.ID == "" {
		if ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready)); ready != nil && ready.Status == metav1.ConditionFalse {
			return pr, fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", ready.Reason, ready.Message)
		}
		return pr, fmt.Errorf("cannot merge PullRequest %q without an ID", pr.Name)
	}

	mergedState := promoterv1alpha1.PullRequestMerged
	applyConfig := pullRequestApplyOwnedByChangeTransferPolicy(pr, &mergedState, true)
	mergedPR := pr.DeepCopy()
	if err := r.applyPullRequest(ctx, mergedPR, applyConfig); err != nil {
		return nil, fmt.Errorf("failed to apply PR %q state to merged: %w", pr.Name, err)
	}

	logger.Info("Set PullRequest state to merged", "pullRequest", pr.Name)
	r.recordEventf(ctp, nil, "Normal", constants.PullRequestMergedReason, "MergingPullRequest", constants.PullRequestMergedMessage, pr.Name)
	return mergedPR, nil
}

// ---------------------------------------------------------------------------------------------------
// Templates and errors
// ---------------------------------------------------------------------------------------------------

// TemplatePullRequest renders the pull request title and description templates.
func TemplatePullRequest(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, string, error) {
	title, err := utils.RenderStringTemplate(prt.Title, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request title template: %w", err)
	}
	description, err := utils.RenderStringTemplate(prt.Description, data)
	if err != nil {
		return "", "", fmt.Errorf("failed to render pull request description template: %w", err)
	}
	return title, description, nil
}

// TemplateCommitMessage renders the merge commit message template, or returns "" when it is empty.
func TemplateCommitMessage(prt promoterv1alpha1.PullRequestTemplate, data map[string]any) (string, error) {
	if prt.CommitMessage == "" {
		return "", nil
	}
	message, err := utils.RenderStringTemplate(prt.CommitMessage, data)
	if err != nil {
		return "", fmt.Errorf("failed to render pull request commit message template: %w", err)
	}
	return message, nil
}

// TooManyMatchingShaError is returned when more than one CommitStatus matches a key and SHA.
type TooManyMatchingShaError struct {
	commitStatusKey string
	commitStatuses  []promoterv1alpha1.CommitStatus
}

// NewTooManyMatchingShaError returns a *TooManyMatchingShaError.
func NewTooManyMatchingShaError(commitStatusKey string, commitStatuses []promoterv1alpha1.CommitStatus) error {
	return &TooManyMatchingShaError{
		commitStatusKey: commitStatusKey,
		commitStatuses:  commitStatuses,
	}
}

// Error lists up to two of the matching CommitStatuses.
func (e *TooManyMatchingShaError) Error() string {
	const maxListed = 2
	names := make([]string, 0, maxListed)
	for i, cs := range e.commitStatuses {
		if i >= maxListed {
			break
		}
		names = append(names, cs.Namespace+"/"+cs.Name)
	}
	msg := fmt.Sprintf("there are too many matching SHAs for the '%s' commit status: %s", e.commitStatusKey, strings.Join(names, ", "))
	if remaining := len(e.commitStatuses) - maxListed; remaining > 0 {
		msg += fmt.Sprintf(", and %d more...", remaining)
	}
	return msg
}

// recordEventf records an event on the ChangeTransferPolicy. It is a no-op when no recorder is set.
func (r *ChangeTransferPolicyReconciler) recordEventf(ctp *promoterv1alpha1.ChangeTransferPolicy, related runtime.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(ctp, related, eventType, reason, action, note, args...)
}
