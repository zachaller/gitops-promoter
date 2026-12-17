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
	"maps"
	"path"
	"slices"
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
	// ctpProposedHydratedShaField is the field index on ChangeTransferPolicy for the proposed hydrated SHA.
	ctpProposedHydratedShaField = ".status.proposed.hydrated.sha"
	// ctpActiveHydratedShaField is the field index on ChangeTransferPolicy for the active hydrated SHA.
	ctpActiveHydratedShaField = ".status.active.hydrated.sha"

	// ctpEnqueueBufferSize is the buffer of the external enqueue channel.
	ctpEnqueueBufferSize = 1024
	// oursMergeRequeueAfter is the requeue delay after an ours-merge was pushed to the proposed branch.
	oursMergeRequeueAfter = 100 * time.Millisecond

	// waitingForStatusDescription is the description of a commit status that has not been reported yet.
	waitingForStatusDescription = "Waiting for status to be reported"

	promotionStrategyKind    = "PromotionStrategy"
	changeTransferPolicyKind = "ChangeTransferPolicy"

	eventTypeNormal  = "Normal"
	eventTypeWarning = "Warning"

	actionEvaluatingPromotion         = "EvaluatingPromotion"
	actionPromoting                   = "Promoting"
	actionCreatingPullRequest         = "CreatingPullRequest"
	actionMergingPullRequest          = "MergingPullRequest"
	actionResolvingConflict           = "ResolvingConflict"
	actionWritingPromotionHistoryNote = "WritingPromotionHistoryNote"
	actionDeleting                    = "Deleting"
	actionAdopting                    = "Adopting"
)

// CTPEnqueueFunc enqueues a CTP reconcile request without modifying the object.
type CTPEnqueueFunc func(namespace, name string)

// ChangeTransferPolicyReconciler reconciles a ChangeTransferPolicy object
type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set by SetupWithManager and can be retrieved via GetEnqueueFunc.
	enqueueFunc CTPEnqueueFunc

	// EnqueuePR / EnqueueCTPH may be nil (tests build reconcilers without them).
	EnqueuePR   PREnqueueFunc
	EnqueueCTPH CTPHEnqueueFunc

	// labelEvaluator evaluates pull request label expressions. The zero value is usable.
	labelEvaluator prlabels.Evaluator
}

// GetEnqueueFunc returns a function that enqueues ChangeTransferPolicy reconcile requests.
// This should be called after SetupWithManager has been called.
func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc {
	return r.enqueueFunc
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

// Error implements the error interface.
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

// revertGate is the restore state evaluated once per reconcile.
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

// Reconcile moves hydrated commits from the proposed branch to the active branch by computing the
// promotion state, keeping a PullRequest open while there is something to promote, and merging it
// when every proposed commit status is successful.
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

	deleted, err := r.handleFinalizer(ctx, &ctp)
	if deleted || err != nil {
		return ctrl.Result{}, err
	}

	// Remove any existing Ready condition. We want to start fresh.
	previousReady = utils.RemoveReadyCondition(&ctp)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	// Upsert the history object on every reconcile, before any git work, so a deleted history object
	// is recreated on the next reconcile.
	if err := r.upsertChangeTransferPolicyHistory(ctx, &ctp); err != nil {
		return ctrl.Result{}, err
	}

	scmProvider, secret, err := utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.Client, r.SettingsMgr, ctp.Spec.RepositoryReference, &ctp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get ScmProvider and secret for repo %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}

	repoKey := client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name}
	gitAuthProvider, err := gitauth.CreateGitOperationsProvider(ctx, r.Client, scmProvider, secret, repoKey)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to create git auth provider for ScmProvider %q: %w", scmProvider.GetName(), err)
	}

	gitRepo, err := utils.GetGitRepositoryFromObjectKey(ctx, r.Client, repoKey)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get GitRepository: %w", err)
	}

	// Each ChangeTransferPolicy uses its own clone identity, independent from the history controller.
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

	merged, err := r.mergeOursOnConflict(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to git merge for conflict resolution: %w", err)
	}
	if merged {
		// The proposed branch moved. Do not touch the PR in this pass so it never carries a stale mergeSha.
		return ctrl.Result{RequeueAfter: oursMergeRequeueAfter}, nil
	}

	pr, err := r.createOrUpdatePullRequest(ctx, &ctp, gitOperations, gate)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to set promotion state: %w", err)
	}
	if pr != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, pr)
	}

	mergedPR, err := r.mergePullRequests(ctx, &ctp, gate)
	if mergedPR != nil {
		utils.InheritNotReadyConditionFromObjects(&ctp, promoterConditions.PullRequestNotReady, mergedPR)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to merge pull requests: %w", err)
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *ChangeTransferPolicyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	indexes := map[string]func(*promoterv1alpha1.ChangeTransferPolicy) string{
		ctpProposedHydratedShaField: func(ctp *promoterv1alpha1.ChangeTransferPolicy) string { return ctp.Status.Proposed.Hydrated.Sha },
		ctpActiveHydratedShaField:   func(ctp *promoterv1alpha1.ChangeTransferPolicy) string { return ctp.Status.Active.Hydrated.Sha },
	}
	for _, field := range []string{ctpProposedHydratedShaField, ctpActiveHydratedShaField} {
		extract := indexes[field]
		if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, field, func(rawObj client.Object) []string {
			ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
			if !ok {
				return nil
			}
			return []string{extract(ctp)}
		}); err != nil {
			return fmt.Errorf("failed to set field index for %s: %w", field, err)
		}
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

	// External enqueue requests let other controllers trigger a reconcile without modifying the object.
	externalEnqueueChan := make(chan event.GenericEvent, ctpEnqueueBufferSize)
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
		For(&promoterv1alpha1.ChangeTransferPolicy{},
			builder.WithPredicates(predicate.Or(
				predicate.GenerationChangedPredicate{},
				predicate.AnnotationChangedPredicate{},
			))).
		Owns(&promoterv1alpha1.PullRequest{},
			builder.WithPredicates(pullRequestUpdateEnqueuesChangeTransferPolicyPredicate())).
		// Only deletes: a deleted history object is recreated at once.
		Owns(&promoterv1alpha1.ChangeTransferPolicyHistory{},
			builder.WithPredicates(predicate.Funcs{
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
// selected by its spec.promotionStrategyRef and spec.branch.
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

// restoreActiveCommitEnqueuesChangeTransferPolicyPredicate fires on create and delete, and on updates
// that change status.restoredFrom or status.blockedDrySha.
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

// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate lets PullRequest updates through only when
// something the ChangeTransferPolicy acts on changed, which prevents a CTP <-> PR feedback loop.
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
			return readyConditionStatus(oldPR) != readyConditionStatus(newPR)
		},
	}
}

// readyConditionStatus returns the status of the PR's Ready condition, or "" when it is missing.
func readyConditionStatus(pr *promoterv1alpha1.PullRequest) metav1.ConditionStatus {
	cond := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	if cond == nil {
		return ""
	}
	return cond.Status
}

// eventf records an event on obj when a recorder is configured.
func (r *ChangeTransferPolicyReconciler) eventf(obj runtime.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(obj, nil, eventType, reason, action, note, args...)
}

// ---------------------------------------------------------------------------------------------
// Finalizer and history object
// ---------------------------------------------------------------------------------------------

// handleFinalizer adds the CTP cleanup finalizer and, when the CTP is being deleted, cleans up the
// history object and the CTP finalizer on owned PullRequests before releasing the CTP.
// It returns true when the CTP is being deleted.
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

// cleanupForDeletedChangeTransferPolicy deletes the history object and drops the CTP finalizer from
// every PullRequest of the CTP that still carries it.
func (r *ChangeTransferPolicyReconciler) cleanupForDeletedChangeTransferPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	historyName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)
	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = historyName
	history.Namespace = ctp.Namespace
	if err := r.Delete(ctx, history); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ChangeTransferPolicyHistory %q: %w", historyName, err)
	}

	prList, err := r.listPullRequestsForChangeTransferPolicy(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q: %w", ctp.Name, err)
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
		if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove CTP finalizer from PullRequest %q: %w", livePR.Name, err)
		}
	}
	return nil
}

// upsertChangeTransferPolicyHistory applies the ChangeTransferPolicyHistory owned by the CTP.
func (r *ChangeTransferPolicyReconciler) upsertChangeTransferPolicyHistory(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	name := utils.GetChangeTransferPolicyHistoryName(ctp.Name)

	historyLabels := make(map[string]string, len(ctp.Labels)+2)
	maps.Copy(historyLabels, ctp.Labels)
	historyLabels[promoterv1alpha1.ChangeTransferPolicyLabel] = utils.KubeSafeLabel(ctp.Name)
	historyLabels = utils.StampInstanceIDLabel(historyLabels)

	spec := acv1alpha1.ChangeTransferPolicyHistorySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ctp.Spec.RepositoryReference.Name)).
		WithActiveBranch(ctp.Spec.ActiveBranch)
	if ctp.Spec.ActivePath != "" {
		spec = spec.WithActivePath(ctp.Spec.ActivePath)
	}

	applyConfig := acv1alpha1.ChangeTransferPolicyHistory(name, ctp.Namespace).
		WithLabels(historyLabels).
		WithOwnerReferences(changeTransferPolicyOwnerReference(ctp)).
		WithSpec(spec)

	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = name
	history.Namespace = ctp.Namespace
	if err := r.Patch(ctx, history, utils.ApplyPatch{ApplyConfig: applyConfig},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %q: %w", name, err)
	}
	return nil
}

// changeTransferPolicyOwnerReference returns a controller owner reference to the CTP.
func changeTransferPolicyOwnerReference(ctp *promoterv1alpha1.ChangeTransferPolicy) *acmetav1.OwnerReferenceApplyConfiguration {
	return acmetav1.OwnerReference().
		WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
		WithKind(changeTransferPolicyKind).
		WithName(ctp.Name).
		WithUID(ctp.UID).
		WithController(true).
		WithBlockOwnerDeletion(true)
}

// ---------------------------------------------------------------------------------------------
// Status computation
// ---------------------------------------------------------------------------------------------

// calculateStatus computes status.active and status.proposed (hydrated and dry SHAs, note, commit
// statuses) and status.pullRequest.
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

	if err := r.validateProposedDrySha(ctp); err != nil {
		return err
	}

	activeStatuses, err := r.commitStatusPhases(ctx, ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActiveCommitStatuses)
	if activeStatuses != nil {
		ctp.Status.Active.CommitStatuses = activeStatuses
	}
	if err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.eventf(ctp, eventTypeWarning, constants.TooManyMatchingShaReason, actionEvaluatingPromotion, constants.TooManyMatchingShaActiveMessage)
		}
		return fmt.Errorf("failed to set active commit status state: %w", err)
	}

	proposedStatuses, err := r.commitStatusPhases(ctx, ctp.Status.Proposed.Hydrated.Sha, ctp.Spec.ProposedCommitStatuses)
	if proposedStatuses != nil {
		ctp.Status.Proposed.CommitStatuses = proposedStatuses
	}
	if err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.eventf(ctp, eventTypeWarning, constants.TooManyMatchingShaReason, actionEvaluatingPromotion, constants.TooManyMatchingShaProposedMessage)
		}
		return fmt.Errorf("failed to set proposed commit status state: %w", err)
	}

	if err := r.setPullRequestState(ctx, ctp); err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}

	return nil
}

// setCommitMetadata reads dry and hydrated metadata for both branch tips and the proposed hydrator note.
func (r *ChangeTransferPolicyReconciler) setCommitMetadata(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, activeSha, proposedSha string) error {
	activeDry, err := gitOperations.GetShaMetadataFromFile(ctx, activeSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get active dry metadata for %q: %w", activeSha, err)
	}
	proposedDry, err := gitOperations.GetShaMetadataFromFile(ctx, proposedSha, ctp.Spec.ActivePath)
	if err != nil {
		return fmt.Errorf("failed to get proposed dry metadata for %q: %w", proposedSha, err)
	}
	activeHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, activeSha)
	if err != nil {
		return fmt.Errorf("failed to get active hydrated metadata for %q: %w", activeSha, err)
	}
	activeHydrated.Body = removeKnownTrailers(activeHydrated.Body)
	proposedHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		return fmt.Errorf("failed to get proposed hydrated metadata for %q: %w", proposedSha, err)
	}
	note, err := gitOperations.FindMatchingHydratorNote(ctx, proposedSha, proposedDry.Sha, git.MaxHydratorNoteFirstParentWalk)
	if err != nil {
		return fmt.Errorf("failed to find hydrator note for %q: %w", proposedSha, err)
	}

	ctp.Status.Active.Dry = activeDry
	ctp.Status.Proposed.Dry = proposedDry
	ctp.Status.Active.Hydrated = activeHydrated
	ctp.Status.Proposed.Hydrated = proposedHydrated
	if note != nil {
		ctp.Status.Proposed.Note = &promoterv1alpha1.HydratorMetadata{DrySha: note.DrySha}
	} else {
		// nil is the cleared state; an empty struct would fail SSA null validation.
		ctp.Status.Proposed.Note = nil
	}
	return nil
}

// validateProposedDrySha fails when the proposed branch has new hydrated output but no dry SHA.
func (r *ChangeTransferPolicyReconciler) validateProposedDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ctp.Status.Proposed.Dry.Sha != "" || ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return nil
	}

	metadataPath := "hydrator.metadata"
	if ctp.Spec.ActivePath != "" {
		metadataPath = path.Join(ctp.Spec.ActivePath, "hydrator.metadata")
	}

	proposedHydratedSha := ctp.Status.Proposed.Hydrated.Sha
	msg := fmt.Sprintf("proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit",
		ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	if ctp.Spec.ActivePath != "" {
		msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %q", ctp.Spec.ActivePath)
	}
	if noteDry := getNoteDrySha(ctp.Status.Proposed.Note); noteDry != "" {
		msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", noteDry)
	}

	r.eventf(ctp, eventTypeWarning, constants.MissingProposedHydratorMetadataReason, actionEvaluatingPromotion,
		constants.MissingProposedHydratorMetadataMessage, ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)

	return errors.New(msg)
}

// commitStatusPhases builds one phase entry per selector for the given hydrated SHA. Unless a List
// fails (nil slice), the returned slice is complete and non-nil; a TooManyMatchingShaError is
// returned alongside it.
func (r *ChangeTransferPolicyReconciler) commitStatusPhases(ctx context.Context, sha string, selectors []promoterv1alpha1.CommitStatusSelector) ([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, error) {
	phases := make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(selectors))
	var tooMany error

	for _, selector := range selectors {
		var csList promoterv1alpha1.CommitStatusList
		if err := r.List(ctx, &csList,
			client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: utils.KubeSafeLabel(selector.Key)},
			client.MatchingFields{".spec.sha": sha},
		); err != nil {
			return nil, fmt.Errorf("failed to list CommitStatuses for key %q and SHA %q: %w", selector.Key, sha, err)
		}

		switch len(csList.Items) {
		case 0:
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       string(promoterv1alpha1.CommitPhasePending),
				Description: waitingForStatusDescription,
			})
		case 1:
			cs := csList.Items[0]
			phase := string(cs.Spec.Phase)
			if phase == "" {
				phase = string(promoterv1alpha1.CommitPhasePending)
			}
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       phase,
				Url:         cs.Spec.Url,
				Description: cs.Spec.Description,
			})
		default:
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:   selector.Key,
				Phase: string(promoterv1alpha1.CommitPhasePending),
			})
			tooMany = NewTooManyMatchingShaError(selector.Key, csList.Items)
		}
	}

	return phases, tooMany
}

// setPullRequestState copies the status of the CTP's single PullRequest into status.pullRequest.
func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	prList, err := r.listPullRequestsForChangeTransferPolicy(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}

	switch {
	case len(prList.Items) == 0:
		return nil
	case len(prList.Items) > 1:
		return tooManyPRsError(prList)
	}

	pr := prList.Items[0]
	if pr.Status.ID == "" && pr.Status.State == "" {
		// A successor PR not reconciled by the PullRequest controller yet. Never store an all-empty struct.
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
	}

	if !pr.DeletionTimestamp.IsZero() &&
		controllerutil.ContainsFinalizer(&pr, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) &&
		r.enqueueFunc != nil {
		// Reconcile again once this status is persisted so the finalizer can be released.
		r.enqueueFunc(ctp.Namespace, ctp.Name)
	}
	return nil
}

// ---------------------------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------------------------

// emitPromotionLifecycleEvents emits PromotionStarted, PromotionBlocked and PromotionCompleted
// events on transitions between prev and the current status.
func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus) {
	cur := &ctp.Status
	if prev == nil {
		prev = &promoterv1alpha1.ChangeTransferPolicyStatus{}
	}

	isPending := func(s *promoterv1alpha1.ChangeTransferPolicyStatus) bool {
		return s.Proposed.Dry.Sha != "" && s.Proposed.Dry.Sha != s.Active.Dry.Sha
	}
	pendingNow := isPending(cur)
	pendingBefore := isPending(prev)
	newAttempt := pendingNow && (!pendingBefore || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)

	if newAttempt {
		r.eventf(ctp, eventTypeNormal, constants.PromotionStartedReason, actionPromoting, constants.PromotionStartedMessage,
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
			if !newAttempt && prevPhases[cs.Key] == cs.Phase {
				continue
			}
			eventType := eventTypeNormal
			if cs.Phase == string(promoterv1alpha1.CommitPhaseFailure) {
				eventType = eventTypeWarning
			}
			r.eventf(ctp, eventType, constants.PromotionBlockedReason, actionPromoting, constants.PromotionBlockedMessage,
				cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cs.Key, cs.Phase)
		}
	}

	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		r.eventf(ctp, eventTypeNormal, constants.PromotionCompletedReason, actionPromoting, constants.PromotionCompletedMessage,
			ctp.Spec.ActiveBranch, cur.Active.Dry.Sha, prev.Active.Dry.Sha)
	}
}

// ---------------------------------------------------------------------------------------------
// PullRequest finalizer release and promotion history note
// ---------------------------------------------------------------------------------------------

// handlePRFinalizerRemoval writes the promotion history note for a terminating PullRequest and
// releases the CTP finalizer on it once the CTP status has caught up with the final PR state.
func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)

	prList, err := r.listPullRequestsForChangeTransferPolicy(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for finalizer check: %w", err)
	}
	switch {
	case len(prList.Items) == 0:
		return nil
	case len(prList.Items) > 1:
		return tooManyPRsError(prList)
	}

	var livePR promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKeyFromObject(&prList.Items[0]), &livePR); err != nil {
		return fmt.Errorf("failed to get PullRequest for finalizer removal: %w", err)
	}

	if livePR.DeletionTimestamp.IsZero() ||
		!controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		return nil
	}

	if err := r.ensurePromotionHistoryNote(ctx, ctp, gitOperations, &livePR); err != nil {
		r.eventf(ctp, eventTypeWarning, constants.PromotionHistoryNoteFailedReason, actionWritingPromotionHistoryNote,
			constants.PromotionHistoryNoteFailedMessage, livePR.Name, err)
		return fmt.Errorf("failed to write promotion history note for PullRequest %q: %w", livePR.Name, err)
	}

	statusPR := ctp.Status.PullRequest
	if statusPR == nil ||
		statusPR.ID != livePR.Status.ID ||
		statusPR.State != livePR.Status.State ||
		statusPR.MergedTargetSha != livePR.Status.MergedTargetSha ||
		!pullRequestStatusIsFinalized(&livePR) {
		logger.V(4).Info("waiting for ChangeTransferPolicy status to catch up before releasing PullRequest finalizer",
			"pullRequest", livePR.Name, "pullRequestState", livePR.Status.State)
		return nil
	}

	if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)); err != nil {
		return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
	}
	logger.Info("Released ChangeTransferPolicy finalizer from PullRequest", "pullRequest", livePR.Name)
	return nil
}

// ensurePromotionHistoryNote writes the promotion history note on the merge commit of a merged PR,
// unless one already exists.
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

	// Make sure the merge commit is present in the clone.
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

// writePromotionHistoryNote writes the PR's commit-message trailers, reconciled against the merge
// commit, as the promotion-history git note on the merge commit.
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
	mergedDry, err := gitOperations.GetShaMetadataFromFile(ctx, mergedTargetSha, ctp.Spec.ActivePath)
	if err != nil {
		if _, ok := errors.AsType[*git.MalformedHydratorMetadataError](err); !ok {
			return fmt.Errorf("failed to read dry sha from merge commit %q: %w", mergedTargetSha, err)
		}
		logger.Info("merge commit has malformed hydrator metadata, keeping the trailer snapshot", "mergedTargetSha", mergedTargetSha, "error", err.Error())
	} else {
		mergedDrySha = mergedDry.Sha
	}

	snapshotDrySha := getFirstTrailerValue(noteTrailers, constants.TrailerShaDryProposed)
	if mergedDrySha != "" && mergedDrySha != snapshotDrySha {
		r.eventf(ctp, eventTypeWarning, constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason, actionWritingPromotionHistoryNote,
			constants.PromotionHistoryNoteMergeCommitSnapshotMismatchMessage, livePR.Name, snapshotDrySha, mergedDrySha)
		noteTrailers[constants.TrailerShaDryProposed] = []string{mergedDrySha}
		parents, err := gitOperations.GetCommitParents(ctx, mergedTargetSha)
		if err != nil {
			logger.Info("failed to read merge commit parents, keeping the hydrated proposed snapshot", "mergedTargetSha", mergedTargetSha, "error", err.Error())
		} else if len(parents) >= 2 {
			noteTrailers[constants.TrailerShaHydratedProposed] = []string{parents[1]}
		}
		noteTrailers[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
	}

	if err := gitOperations.SetHistoryNote(ctx, mergedTargetSha, noteTrailers); err != nil {
		return fmt.Errorf("failed to set history note on merge commit %q: %w", mergedTargetSha, err)
	}
	logger.Info("Wrote promotion history note", "mergedTargetSha", mergedTargetSha, "pullRequest", livePR.Name)
	return nil
}

// ---------------------------------------------------------------------------------------------
// Pull request creation / update
// ---------------------------------------------------------------------------------------------

// createOrUpdatePullRequest keeps a single PullRequest open while the proposed and active dry SHAs differ.
func (r *ChangeTransferPolicyReconciler) createOrUpdatePullRequest(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)

	if ctp.Status.Proposed.Dry.Sha == ctp.Status.Active.Dry.Sha {
		logger.V(4).Info("Proposed dry sha matches active dry sha, nothing to promote")
		r.enqueuePullRequestsForCTP(ctx, ctp)
		return nil, nil
	}

	skip, err := r.skipPullRequestAfterRevert(ctx, ctp, gate, gitOperations)
	if err != nil {
		return nil, err
	}
	if skip {
		logger.V(4).Info("Skipping pull request because of a restore")
		return nil, nil
	}

	var gitRepo promoterv1alpha1.GitRepository
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name}, &gitRepo); err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	owner, name, err := gitRepositoryOwnerAndName(&gitRepo)
	if err != nil {
		return nil, err
	}
	prName := utils.KubeSafeUniqueName(utils.GetPullRequestName(owner, name, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch))

	ps, err := r.getOwningPromotionStrategy(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy for template: %w", err)
	}

	prt, err := r.SettingsMgr.GetPullRequestControllersTemplate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pull request template from settings: %w", err)
	}
	templateData := map[string]any{"ChangeTransferPolicy": ctp}
	if ps != nil {
		templateData["PromotionStrategy"] = ps
	}
	title, description, err := TemplatePullRequest(prt, templateData)
	if err != nil {
		return nil, err
	}
	commitMessage, err := TemplateCommitMessage(prt, templateData)
	if err != nil {
		return nil, err
	}
	commitMessage = strings.TrimRight(commitMessage, "\n")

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
			// Leave the spec exactly as it is: the promotion history note depends on it.
			return &existingPR, nil
		}
		if !existingPR.DeletionTimestamp.IsZero() {
			return &existingPR, nil
		}
	}

	if exists {
		commitTrailers, err := pullRequestCommitTrailers(ctp, &existingPR)
		if err != nil {
			return nil, err
		}
		commitMessage = assembleCommitMessageWithTrailers(commitMessage, commitTrailers)
	}

	state := promoterv1alpha1.PullRequestOpen
	if exists {
		state = existingPR.Spec.State
	}

	var specLabels []string
	managed, desiredLabels, err := r.desiredPullRequestLabels(ctp, ps)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate pull request labels: %w", err)
	}
	switch {
	case managed:
		specLabels = desiredLabels
		if specLabels == nil {
			specLabels = []string{}
		}
	case exists:
		specLabels = existingPR.Spec.Labels
	}

	draft := &promoterv1alpha1.PullRequest{}
	draft.Name = prName
	draft.Namespace = ctp.Namespace
	draft.Labels = utils.StampInstanceIDLabel(changeTransferPolicyPullRequestLabels(ctp))
	draft.OwnerReferences = []metav1.OwnerReference{{
		APIVersion:         promoterv1alpha1.GroupVersion.String(),
		Kind:               changeTransferPolicyKind,
		Name:               ctp.Name,
		UID:                ctp.UID,
		Controller:         new(true),
		BlockOwnerDeletion: new(true),
	}}
	draft.Spec = promoterv1alpha1.PullRequestSpec{
		RepositoryReference: promoterv1alpha1.ObjectReference{Name: ctp.Spec.RepositoryReference.Name},
		Title:               title,
		TargetBranch:        ctp.Spec.ActiveBranch,
		SourceBranch:        ctp.Spec.ProposedBranch,
		Description:         description,
		Commit:              promoterv1alpha1.CommitConfiguration{Message: commitMessage},
		MergeSha:            ctp.Status.Proposed.Hydrated.Sha,
		State:               state,
		Labels:              specLabels,
	}

	applied := &promoterv1alpha1.PullRequest{}
	applied.Name = prName
	applied.Namespace = ctp.Namespace
	if err := r.Patch(ctx, applied, utils.ApplyPatch{ApplyConfig: pullRequestApplyOwnedByChangeTransferPolicy(draft, nil, true)},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply PullRequest %q: %w", prName, err)
	}

	if !exists {
		logger.Info("Created PullRequest", "pullRequest", prName)
		r.eventf(ctp, eventTypeNormal, constants.PullRequestCreatedReason, actionCreatingPullRequest, constants.PullRequestCreatedMessage, prName)
	}

	return applied, nil
}

// pullRequestCommitTrailers builds the trailers appended to the commit message of an existing PR.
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

// desiredPullRequestLabels evaluates spec.pullRequest.labels.expression. managed is false when no
// expression is configured.
func (r *ChangeTransferPolicyReconciler) desiredPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy) (bool, []string, error) {
	if ctp.Spec.PullRequest == nil || ctp.Spec.PullRequest.Labels == nil || ctp.Spec.PullRequest.Labels.Expression == "" {
		return false, nil, nil
	}
	desired, err := r.labelEvaluator.Evaluate(ctp.Spec.PullRequest.Labels.Expression, prlabels.ExpressionContext{
		Status:            ctp.Status,
		Spec:              ctp.Spec,
		PromotionStrategy: ps,
	})
	if err != nil {
		return true, nil, fmt.Errorf("failed to evaluate pull request labels expression: %w", err)
	}
	return true, desired, nil
}

// gitRepositoryOwnerAndName returns the owner and name used in the PullRequest name.
func gitRepositoryOwnerAndName(gitRepo *promoterv1alpha1.GitRepository) (string, string, error) {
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

// getOwningPromotionStrategy returns the PromotionStrategy that controls the CTP, or nil when the
// CTP has no such owner reference.
func (r *ChangeTransferPolicyReconciler) getOwningPromotionStrategy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PromotionStrategy, error) {
	for _, ref := range ctp.OwnerReferences {
		if ref.Kind != promotionStrategyKind || ref.Controller == nil || !*ref.Controller {
			continue
		}
		var ps promoterv1alpha1.PromotionStrategy
		if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ref.Name}, &ps); err != nil {
			return nil, fmt.Errorf("failed to get PromotionStrategy %q in namespace %q: %w", ref.Name, ctp.Namespace, err)
		}
		return &ps, nil
	}
	return nil, nil
}

// enqueuePullRequestsForCTP wakes the PullRequest controller for the CTP's PRs once nothing is left
// to promote, so an externally merged PR is noticed and deleted quickly.
func (r *ChangeTransferPolicyReconciler) enqueuePullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueuePR == nil {
		return
	}
	if ctp.Status.PullRequest == nil || ctp.Status.PullRequest.ID == "" || ctp.Status.PullRequest.State != promoterv1alpha1.PullRequestOpen {
		return
	}
	prList, err := r.listPullRequestsForChangeTransferPolicy(ctx, ctp)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list PullRequests to enqueue")
		return
	}
	for _, pr := range prList.Items {
		if !pr.DeletionTimestamp.IsZero() {
			continue
		}
		r.EnqueuePR(pr.Namespace, pr.Name)
	}
}

// changeTransferPolicyPullRequestLabels returns the labels that identify the CTP's PullRequests.
func changeTransferPolicyPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy) map[string]string {
	return map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
	}
}

// listPullRequestsForChangeTransferPolicy lists the CTP's PullRequests.
func (r *ChangeTransferPolicyReconciler) listPullRequestsForChangeTransferPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PullRequestList, error) {
	var prList promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &prList,
		client.InNamespace(ctp.Namespace),
		client.MatchingLabels(changeTransferPolicyPullRequestLabels(ctp)),
	); err != nil {
		return nil, err //nolint:wrapcheck // callers wrap
	}
	return &prList, nil
}

// applyPullRequest server-side applies a PullRequest apply configuration as the CTP controller.
func (r *ChangeTransferPolicyReconciler) applyPullRequest(ctx context.Context, applyConfig *acv1alpha1.PullRequestApplyConfiguration) error {
	pr := &promoterv1alpha1.PullRequest{}
	if applyConfig.Name != nil {
		pr.Name = *applyConfig.Name
	}
	if applyConfig.Namespace != nil {
		pr.Namespace = *applyConfig.Namespace
	}
	return r.Patch(ctx, pr, utils.ApplyPatch{ApplyConfig: applyConfig}, //nolint:wrapcheck // callers wrap
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership)
}

// pullRequestApplyOwnedByChangeTransferPolicy builds the apply configuration for a PullRequest owned
// by a ChangeTransferPolicy. Without includeCTPFinalizer the finalizers field is omitted, so SSA drops
// the CTP finalizer on PR.
func pullRequestApplyOwnedByChangeTransferPolicy(pr *promoterv1alpha1.PullRequest, specStateOverride *promoterv1alpha1.PullRequestState, includeCTPFinalizer bool) *acv1alpha1.PullRequestApplyConfiguration {
	applyConfig := acv1alpha1.PullRequest(pr.Name, pr.Namespace).
		WithLabels(pr.Labels)

	for _, ref := range pr.OwnerReferences {
		applyConfig = applyConfig.WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(ref.APIVersion).
			WithKind(ref.Kind).
			WithName(ref.Name).
			WithUID(ref.UID).
			WithController(ref.Controller != nil && *ref.Controller).
			WithBlockOwnerDeletion(ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion))
	}

	if includeCTPFinalizer {
		applyConfig = applyConfig.WithFinalizers(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
	}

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

	return applyConfig.WithSpec(spec)
}

// assembleCommitMessageWithTrailers appends the trailers as the final paragraph of the message.
func assembleCommitMessageWithTrailers(base string, commitTrailers trailers) string {
	if len(commitTrailers) == 0 {
		return base
	}
	if base == "" {
		if target := commitTrailers[constants.TrailerPullRequestTargetBranch]; target != "" {
			base = "Promote to `" + target + "`"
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

// getFirstTrailerValue returns the first value of key, or "" when it is missing or empty.
func getFirstTrailerValue(trailers map[string][]string, key string) string {
	values := trailers[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// knownTrailerPrefixes are the trailer keys removeKnownTrailers drops.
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
		if slices.ContainsFunc(knownTrailerPrefixes, func(prefix string) bool { return strings.HasPrefix(line, prefix) }) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// tooManyPRsError reports more than one PullRequest for a ChangeTransferPolicy.
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error {
	const maxListed = 3
	names := make([]string, 0, maxListed)
	for i, item := range pr.Items {
		if i >= maxListed {
			break
		}
		names = append(names, item.Name)
	}
	msg := "found more than one open PullRequest: " + strings.Join(names, ", ")
	if remaining := len(pr.Items) - maxListed; remaining > 0 {
		msg += fmt.Sprintf(" and %d more", remaining)
	}
	return errors.New(msg)
}

// ---------------------------------------------------------------------------------------------
// Restore gate (RestoreActiveCommit)
// ---------------------------------------------------------------------------------------------

// changeTransferPolicyNameForRevert returns the name of the ChangeTransferPolicy a RestoreActiveCommit
// targets, or "" when the strategy name or branch is empty.
func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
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

// listRestoreActiveCommitsForPolicy returns the RestoreActiveCommits of the CTP that are not being deleted.
func (r *ChangeTransferPolicyReconciler) listRestoreActiveCommitsForPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	var rcList promoterv1alpha1.RestoreActiveCommitList
	if err := r.List(ctx, &rcList, client.InNamespace(ctp.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	out := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(rcList.Items))
	for _, rc := range rcList.Items {
		if !rc.DeletionTimestamp.IsZero() {
			continue
		}
		if changeTransferPolicyNameForRevert(&rc) != ctp.Name {
			continue
		}
		out = append(out, rc)
	}
	return out, nil
}

// evaluateRevertGate computes the restore state for this reconcile.
func (r *ChangeTransferPolicyReconciler) evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (revertGate, error) {
	rcs, err := r.listRestoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return revertGate{}, err
	}
	for _, rc := range rcs {
		if rc.Status.RestoredFrom != rc.Spec.Sha {
			// The restore is not recorded yet; decided from the CR alone, without git.
			return revertGate{pendingRevert: rc.Name}, nil
		}
	}

	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return revertGate{}, nil
	}

	state, err := r.restoreBlockState(ctx, ctp, gitOperations, tip)
	if err != nil {
		return revertGate{}, err
	}
	return revertGate{
		isRestoreTip:  state.IsRestore,
		unblocked:     state.Unblocked,
		blockedDrySha: state.BlockedDrySha,
	}, nil
}

// restoreBlockState prefetches the history note for tip and reads its restore gate.
func (r *ChangeTransferPolicyReconciler) restoreBlockState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, tip string) (git.RestoreBlock, error) {
	if err := gitOperations.LoadHistoryNotes(ctx, tip); err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to prefetch history note for active tip %q: %w", tip, err)
	}
	state, err := gitOperations.RestoreBlockState(ctx, tip, ctp.Spec.ActivePath)
	if err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to read restore gate for active tip %q: %w", tip, err)
	}
	return state, nil
}

// skipPullRequestAfterRevert reports whether the PR must not be created or updated because of a restore.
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

// deleteSupersededRestoreActiveCommits deletes RestoreActiveCommits whose restore commit is behind the active tip.
func (r *ChangeTransferPolicyReconciler) deleteSupersededRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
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
				log.FromContext(ctx).V(4).Info("restore commit not in clone, keeping RestoreActiveCommit", "restoreActiveCommit", rc.Name, "activeSha", activeSha)
				continue
			}
			return fmt.Errorf("failed to check whether RestoreActiveCommit %q restore %q is behind active tip %q: %w", rc.Name, activeSha, tip, err)
		}
		if !restoreActiveCommitSuperseded(activeSha, tip, isAncestor) {
			continue
		}
		r.eventf(ctp, eventTypeNormal, constants.RestoreSupersededReason, actionDeleting, constants.RestoreSupersededMessage, rc.Name, activeSha, tip)
		if err := r.Delete(ctx, rc); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete superseded RestoreActiveCommit %q: %w", rc.Name, err)
		}
	}
	return nil
}

// adoptRestoreTip creates a RestoreActiveCommit for a blocked restore commit at the active tip that
// was written directly in git.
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

	state, err := r.restoreBlockState(ctx, ctp, gitOperations, tip)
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
	r.eventf(ctp, eventTypeNormal, constants.RestoreAdoptedReason, actionAdopting, constants.RestoreAdoptedMessage, name, state.RestoredFrom, tip)
	return nil
}

// ---------------------------------------------------------------------------------------------
// Auto-merge and conflicts
// ---------------------------------------------------------------------------------------------

// mergePullRequests sets the PR's spec.state to merged when every proposed commit status is
// successful, auto-merge is enabled and no restore blocks the promotion.
func (r *ChangeTransferPolicyReconciler) mergePullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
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

	prList, err := r.listPullRequestsForChangeTransferPolicy(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w", ctp.Name, ctp.Spec.ActiveBranch, err)
	}
	if len(prList.Items) > 1 {
		return nil, tooManyPRsError(prList)
	}
	if len(prList.Items) != 1 {
		return nil, nil
	}

	pr := prList.Items[0]
	if pr.Status.State != promoterv1alpha1.PullRequestOpen || pr.Spec.State != promoterv1alpha1.PullRequestOpen {
		return &pr, nil
	}
	if pr.Status.ID == "" {
		if ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready)); ready != nil && ready.Status == metav1.ConditionFalse {
			return &pr, fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", ready.Reason, ready.Message)
		}
		return &pr, fmt.Errorf("cannot merge PullRequest %q without an ID", pr.Name)
	}

	merged := promoterv1alpha1.PullRequestMerged
	if err := r.applyPullRequest(ctx, pullRequestApplyOwnedByChangeTransferPolicy(&pr, &merged, true)); err != nil {
		return &pr, fmt.Errorf("failed to apply PR %q state to merged: %w", pr.Name, err)
	}
	logger.Info("Set PullRequest state to merged", "pullRequest", pr.Name)
	r.eventf(ctp, eventTypeNormal, constants.PullRequestMergedReason, actionMergingPullRequest, constants.PullRequestMergedMessage, pr.Name)
	return &pr, nil
}

// mergeOursOnConflict merges the active branch into the proposed branch with the 'ours' strategy when
// they conflict. It returns true when it pushed a merge.
func (r *ChangeTransferPolicyReconciler) mergeOursOnConflict(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (bool, error) {
	if ctp.Status.Proposed.Hydrated.Sha != "" && ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return false, nil
	}

	proposed := ctp.Spec.ProposedBranch
	active := ctp.Spec.ActiveBranch
	conflict, err := gitOperations.HasConflict(ctx, proposed, active)
	if err != nil {
		return false, fmt.Errorf("failed to check for conflicts between branches %q and %q: %w", proposed, active, err)
	}
	if !conflict {
		return false, nil
	}

	if ctp.Spec.ActivePath != "" {
		err = gitOperations.MergeWithOursStrategyForPath(ctx, proposed, active, ctp.Spec.ActivePath)
	} else {
		err = gitOperations.MergeWithOursStrategy(ctx, proposed, active)
	}
	if err != nil {
		return false, fmt.Errorf("failed to merge branches %q and %q with 'ours' strategy: %w", proposed, active, err)
	}

	log.FromContext(ctx).Info("Resolved conflict with 'ours' strategy", "proposedBranch", proposed, "activeBranch", active)
	r.eventf(ctp, eventTypeNormal, constants.ResolvedConflictReason, actionResolvingConflict, constants.ResolvedConflictMessage, proposed, active)
	return true, nil
}

// ---------------------------------------------------------------------------------------------
// Templates
// ---------------------------------------------------------------------------------------------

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

// TemplateCommitMessage renders the merge commit message template, or returns "" when none is set.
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
