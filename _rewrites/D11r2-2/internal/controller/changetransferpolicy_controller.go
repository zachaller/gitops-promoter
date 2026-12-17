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
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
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

// CTPEnqueueFunc enqueues a ChangeTransferPolicy reconcile request without modifying the object.
type CTPEnqueueFunc func(namespace, name string)

// Field-index names on ChangeTransferPolicy.
const (
	ctpProposedHydratedShaIndex = ".status.proposed.hydrated.sha"
	ctpActiveHydratedShaIndex   = ".status.active.hydrated.sha"
)

// oursMergeRequeue is the requeue delay after an ours-merge pushed to the proposed branch.
const oursMergeRequeue = 100 * time.Millisecond

// ChangeTransferPolicyReconciler reconciles a ChangeTransferPolicy object
type ChangeTransferPolicyReconciler struct {
	client.Client
	Recorder    events.EventRecorder
	Scheme      *runtime.Scheme
	SettingsMgr *settings.Manager

	// enqueueFunc is set by SetupWithManager.
	enqueueFunc CTPEnqueueFunc

	// EnqueuePR / EnqueueCTPH may be nil.
	EnqueuePR   PREnqueueFunc
	EnqueueCTPH CTPHEnqueueFunc

	// legacyPullRequestNameOnly: when non-nil and it returns true for a policy, the policy names its
	// PullRequest with the legacy (pre-0.52) name only.
	legacyPullRequestNameOnly func(*promoterv1alpha1.ChangeTransferPolicy) bool

	labelEvaluator prlabels.Evaluator
}

// revertGate is the restore state for one reconcile.
type revertGate struct {
	pendingRevert string // name of a RestoreActiveCommit whose restore is not recorded yet
	blockedDrySha string
	isRestoreTip  bool
	unblocked     bool
}

// GetEnqueueFunc returns the function that enqueues ChangeTransferPolicy reconciles. Valid after SetupWithManager.
func (r *ChangeTransferPolicyReconciler) GetEnqueueFunc() CTPEnqueueFunc {
	return r.enqueueFunc
}

// event records an event on obj when a Recorder is configured.
func (r *ChangeTransferPolicyReconciler) event(obj runtime.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(obj, nil, eventType, reason, action, note, args...)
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

// Reconcile computes the promotion state of one environment and drives its PullRequest.
func (r *ChangeTransferPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling ChangeTransferPolicy")
	startTime := time.Now()

	var ctp promoterv1alpha1.ChangeTransferPolicy
	// Status is applied via SSA by HandleReconciliationResult. Do not write status any other way.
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

	previousReady = utils.RemoveReadyCondition(&ctp)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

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

	merged, err := r.mergeOnConflict(ctx, &ctp, gitOperations)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to git merge for conflict resolution: %w", err)
	}
	if merged {
		return ctrl.Result{RequeueAfter: oursMergeRequeue}, nil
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
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpProposedHydratedShaIndex, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Proposed.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.proposed.hydrated.sha: %w", err)
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.ChangeTransferPolicy{}, ctpActiveHydratedShaIndex, func(rawObj client.Object) []string {
		ctp, ok := rawObj.(*promoterv1alpha1.ChangeTransferPolicy)
		if !ok {
			return nil
		}
		return []string{ctp.Status.Active.Hydrated.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .status.active.hydrated.sha: %w", err)
	}

	// The cache is not started during setup, so read configuration directly from the API server.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy rate limiter: %w", err)
	}
	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ChangeTransferPolicyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get ChangeTransferPolicy max concurrent reconciles: %w", err)
	}

	enqueueChan := make(chan event.GenericEvent, 1024)
	r.enqueueFunc = func(namespace, name string) {
		obj := &promoterv1alpha1.ChangeTransferPolicy{}
		obj.SetNamespace(namespace)
		obj.SetName(name)
		select {
		case enqueueChan <- event.GenericEvent{Object: obj}:
		default:
			log.FromContext(ctx).Info("ChangeTransferPolicy enqueue channel is full, blocking until space is available",
				"namespace", namespace, "name", name)
			enqueueChan <- event.GenericEvent{Object: obj}
		}
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.ChangeTransferPolicy{}, builder.WithPredicates(changeTransferPolicyPredicate())).
		Watches(&promoterv1alpha1.CommitStatus{},
			enqueueChangeTransferPoliciesForCommitStatus(mgr.GetClient()),
			builder.WithPredicates(commitStatusPhaseChangedPredicate())).
		Owns(&promoterv1alpha1.PullRequest{}, builder.WithPredicates(pullRequestUpdateEnqueuesChangeTransferPolicyPredicate())).
		Owns(&promoterv1alpha1.ChangeTransferPolicyHistory{}, builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			UpdateFunc:  func(event.UpdateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return true },
			GenericFunc: func(event.GenericEvent) bool { return false },
		})).
		Watches(&promoterv1alpha1.RestoreActiveCommit{},
			handler.EnqueueRequestsFromMapFunc(mapRestoreActiveCommitToChangeTransferPolicy),
			builder.WithPredicates(restoreActiveCommitEnqueuesChangeTransferPolicyPredicate())).
		WatchesRawSource(source.Channel(enqueueChan, &handler.EnqueueRequestForObject{})).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// changeTransferPolicyPredicate is the For predicate: spec (generation) or annotation changes.
func changeTransferPolicyPredicate() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
}

// mapRestoreActiveCommitToChangeTransferPolicy maps a RestoreActiveCommit to its policy.
func mapRestoreActiveCommitToChangeTransferPolicy(_ context.Context, obj client.Object) []reconcile.Request {
	rc, ok := obj.(*promoterv1alpha1.RestoreActiveCommit)
	if !ok {
		return nil
	}
	name := changeTransferPolicyNameForRevert(rc)
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: rc.Namespace, Name: name}}}
}

// restoreActiveCommitEnqueuesChangeTransferPolicyPredicate fires on Create, Delete, and on Update when
// status.restoredFrom or status.blockedDrySha changed.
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

// readyConditionStatus returns the status of pr's Ready condition, or "" when it is missing.
func readyConditionStatus(pr *promoterv1alpha1.PullRequest) metav1.ConditionStatus {
	cond := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	if cond == nil {
		return ""
	}
	return cond.Status
}

// readyConditionCurrent reports whether pr's Ready condition was computed for its current generation.
func readyConditionCurrent(pr *promoterv1alpha1.PullRequest) bool {
	cond := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
	return cond != nil && cond.ObservedGeneration == pr.Generation
}

// pullRequestUpdateEnqueuesChangeTransferPolicyPredicate filters owned PullRequest events (B61).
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
			if oldPR.Status.MergedTargetSha != newPR.Status.MergedTargetSha {
				return true
			}
			if oldPR.Status.ID == "" && newPR.Status.ID != "" {
				return true
			}
			if readyConditionStatus(oldPR) != readyConditionStatus(newPR) {
				return true
			}
			if !readyConditionCurrent(oldPR) && readyConditionCurrent(newPR) {
				return true
			}
			return false
		},
	}
}

// commitStatusPhaseChangedPredicate filters CommitStatus events (B62).
func commitStatusPhaseChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return !e.IsInInitialList },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return false
			}
			if (oldCS.Spec.Phase == promoterv1alpha1.CommitPhaseSuccess) != (newCS.Spec.Phase == promoterv1alpha1.CommitPhaseSuccess) {
				return true
			}
			if oldCS.Spec.Sha != newCS.Spec.Sha {
				return true
			}
			return oldCS.Labels[promoterv1alpha1.CommitStatusLabel] != newCS.Labels[promoterv1alpha1.CommitStatusLabel]
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// enqueueChangeTransferPoliciesForCommitStatus maps CommitStatus events to the policies that recorded its SHA (B64).
func enqueueChangeTransferPoliciesForCommitStatus(c client.Client) handler.Funcs {
	add := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], keys []types.NamespacedName) {
		for _, key := range keys {
			q.Add(reconcile.Request{NamespacedName: key})
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			cs, ok := e.Object.(*promoterv1alpha1.CommitStatus)
			if !ok {
				return
			}
			add(q, changeTransferPoliciesForShas(ctx, c, cs.Spec.Sha))
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldCS, okOld := e.ObjectOld.(*promoterv1alpha1.CommitStatus)
			newCS, okNew := e.ObjectNew.(*promoterv1alpha1.CommitStatus)
			if !okOld || !okNew {
				return
			}
			add(q, changeTransferPoliciesForShas(ctx, c, oldCS.Spec.Sha, newCS.Spec.Sha))
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			cs, ok := e.Object.(*promoterv1alpha1.CommitStatus)
			if !ok {
				return
			}
			add(q, changeTransferPoliciesForShas(ctx, c, cs.Spec.Sha))
		},
	}
}

// changeTransferPoliciesForShas returns the policies whose active or proposed hydrated SHA is one of shas,
// deduplicated, in first-seen order. Empty SHAs are skipped.
func changeTransferPoliciesForShas(ctx context.Context, c client.Client, shas ...string) []types.NamespacedName {
	logger := log.FromContext(ctx)
	var result []types.NamespacedName
	seen := map[types.NamespacedName]struct{}{}
	for _, sha := range shas {
		if sha == "" {
			continue
		}
		for _, index := range []string{ctpActiveHydratedShaIndex, ctpProposedHydratedShaIndex} {
			var list promoterv1alpha1.ChangeTransferPolicyList
			if err := c.List(ctx, &list, client.MatchingFields{index: sha}, client.UnsafeDisableDeepCopy); err != nil {
				logger.Error(err, "failed to list ChangeTransferPolicies for CommitStatus SHA", "index", index, "sha", sha)
				continue
			}
			for i := range list.Items {
				key := types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				result = append(result, key)
			}
		}
	}
	return result
}

// ctpPullRequestListOptions lists the PullRequests that belong to ctp (namespace + PR labels of a CTP).
func ctpPullRequestListOptions(ctp *promoterv1alpha1.ChangeTransferPolicy) *client.ListOptions {
	return &client.ListOptions{
		Namespace: ctp.Namespace,
		LabelSelector: k8slabels.SelectorFromSet(k8slabels.Set{
			promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
			promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
			promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
		}),
	}
}

// ctpPullRequestLabels returns the PR labels of a CTP.
func ctpPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy) map[string]string {
	return map[string]string{
		promoterv1alpha1.PromotionStrategyLabel:    utils.KubeSafeLabel(ctp.Labels[promoterv1alpha1.PromotionStrategyLabel]),
		promoterv1alpha1.ChangeTransferPolicyLabel: utils.KubeSafeLabel(ctp.Name),
		promoterv1alpha1.EnvironmentLabel:          utils.KubeSafeLabel(ctp.Spec.ActiveBranch),
	}
}

// listPullRequestsForCTP lists the CTP's PRs.
func (r *ChangeTransferPolicyReconciler) listPullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PullRequestList, error) {
	var list promoterv1alpha1.PullRequestList
	if err := r.List(ctx, &list, ctpPullRequestListOptions(ctp)); err != nil {
		return nil, err //nolint:wrapcheck // callers wrap
	}
	return &list, nil
}

// tooManyPRsError reports more than one PullRequest for a policy.
func tooManyPRsError(pr *promoterv1alpha1.PullRequestList) error {
	names := make([]string, 0, len(pr.Items))
	for i, item := range pr.Items {
		if i >= 3 {
			break
		}
		names = append(names, item.Name)
	}
	msg := "found more than one open PullRequest: " + strings.Join(names, ", ")
	if len(pr.Items) > 3 {
		msg += fmt.Sprintf(" and %d more", len(pr.Items)-3)
	}
	return errors.New(msg)
}

// TooManyMatchingShaError is returned when more than one CommitStatus matches a key and SHA.
type TooManyMatchingShaError struct {
	commitStatusKey string
	commitStatuses  []promoterv1alpha1.CommitStatus
}

// NewTooManyMatchingShaError returns a *TooManyMatchingShaError.
func NewTooManyMatchingShaError(commitStatusKey string, commitStatuses []promoterv1alpha1.CommitStatus) error {
	return &TooManyMatchingShaError{commitStatusKey: commitStatusKey, commitStatuses: commitStatuses}
}

func (e *TooManyMatchingShaError) Error() string {
	entries := make([]string, 0, 2)
	for i, cs := range e.commitStatuses {
		if i >= 2 {
			break
		}
		entries = append(entries, cs.Namespace+"/"+cs.Name)
	}
	msg := fmt.Sprintf("there are too many matching SHAs for the '%s' commit status: %s", e.commitStatusKey, strings.Join(entries, ", "))
	if len(e.commitStatuses) > 2 {
		msg += fmt.Sprintf(", and %d more...", len(e.commitStatuses)-2)
	}
	return msg
}

// calculateStatus computes status.active and status.proposed (B10-B15).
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

	if err := r.validateProposedDry(ctp); err != nil {
		return err
	}

	if err := r.setCommitStatusState(ctx, &ctp.Status.Active, ctp.Spec.ActiveCommitStatuses); err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.event(ctp, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaActiveMessage)
		}
		return fmt.Errorf("failed to set active commit status state: %w", err)
	}
	if err := r.setCommitStatusState(ctx, &ctp.Status.Proposed, ctp.Spec.ProposedCommitStatuses); err != nil {
		if _, ok := errors.AsType[*TooManyMatchingShaError](err); ok {
			r.event(ctp, "Warning", constants.TooManyMatchingShaReason, "EvaluatingPromotion", constants.TooManyMatchingShaProposedMessage)
		}
		return fmt.Errorf("failed to set proposed commit status state: %w", err)
	}

	if err := r.setPullRequestState(ctx, ctp); err != nil {
		return fmt.Errorf("failed to set pull request status state: %w", err)
	}
	return nil
}

// setCommitMetadata fills dry/hydrated metadata and the proposed hydrator note (B11).
func (r *ChangeTransferPolicyReconciler) setCommitMetadata(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, activeSha, proposedSha string) error {
	activeDry, err := gitOperations.GetShaMetadataFromFile(ctx, activeSha, ctp.Spec.ActivePath)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by calculateStatus
	}
	proposedDry, err := gitOperations.GetShaMetadataFromFile(ctx, proposedSha, ctp.Spec.ActivePath)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by calculateStatus
	}
	activeHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, activeSha)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by calculateStatus
	}
	activeHydrated.Body = removeKnownTrailers(activeHydrated.Body)
	proposedHydrated, err := gitOperations.GetShaMetadataFromGit(ctx, proposedSha)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by calculateStatus
	}

	ctp.Status.Active.Dry = activeDry
	ctp.Status.Proposed.Dry = proposedDry
	ctp.Status.Active.Hydrated = activeHydrated
	ctp.Status.Proposed.Hydrated = proposedHydrated

	note, err := gitOperations.FindMatchingHydratorNote(ctx, proposedSha, proposedDry.Sha, git.MaxHydratorNoteFirstParentWalk)
	if err != nil {
		return err //nolint:wrapcheck // wrapped by calculateStatus
	}
	if note != nil {
		ctp.Status.Proposed.Note = &promoterv1alpha1.HydratorMetadata{DrySha: note.DrySha}
	} else {
		ctp.Status.Proposed.Note = nil
	}
	return nil
}

// validateProposedDry fails when the proposed hydrated commit carries no dry SHA (B12).
func (r *ChangeTransferPolicyReconciler) validateProposedDry(ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	if ctp.Status.Proposed.Dry.Sha != "" || ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return nil
	}
	metadataPath := "hydrator.metadata"
	if ctp.Spec.ActivePath != "" {
		metadataPath = path.Join(ctp.Spec.ActivePath, "hydrator.metadata")
	}
	proposedHydratedSha := ctp.Status.Proposed.Hydrated.Sha
	msg := fmt.Sprintf("proposed branch %q has hydrated commit %s but no dry SHA from %q on that commit", ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	if ctp.Spec.ActivePath != "" {
		msg += fmt.Sprintf("; ensure the hydrator writes hydrator.metadata under activePath %q", ctp.Spec.ActivePath)
	}
	if ctp.Status.Proposed.Note != nil && ctp.Status.Proposed.Note.DrySha != "" {
		msg += fmt.Sprintf(" (git note reports dry SHA %s, confirming hydration ran)", ctp.Status.Proposed.Note.DrySha)
	}
	r.event(ctp, "Warning", constants.MissingProposedHydratorMetadataReason, "EvaluatingPromotion",
		constants.MissingProposedHydratorMetadataMessage, ctp.Spec.ProposedBranch, proposedHydratedSha, metadataPath)
	return errors.New(msg)
}

// setCommitStatusState replaces the branch's commit statuses from the matching CommitStatus objects (B13).
func (r *ChangeTransferPolicyReconciler) setCommitStatusState(ctx context.Context, targetCommitBranchState *promoterv1alpha1.CommitBranchState, commitStatuses []promoterv1alpha1.CommitStatusSelector) error {
	phases := make([]promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, 0, len(commitStatuses))
	var tooMany error
	sha := targetCommitBranchState.Hydrated.Sha
	for _, selector := range commitStatuses {
		var list promoterv1alpha1.CommitStatusList
		err := r.List(ctx, &list,
			client.MatchingLabels{promoterv1alpha1.CommitStatusLabel: selector.Key},
			client.MatchingFields{".spec.sha": sha})
		if err != nil {
			return fmt.Errorf("failed to list CommitStatuses for key %q and SHA %q: %w", selector.Key, sha, err)
		}
		switch len(list.Items) {
		case 0:
			phases = append(phases, promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase{
				Key:         selector.Key,
				Phase:       string(promoterv1alpha1.CommitPhasePending),
				Description: "Waiting for status to be reported",
			})
		case 1:
			cs := list.Items[0]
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
			tooMany = NewTooManyMatchingShaError(selector.Key, list.Items)
		}
	}
	targetCommitBranchState.CommitStatuses = phases
	return tooMany
}

// setPullRequestState copies the single PR's status into status.pullRequest (B15).
func (r *ChangeTransferPolicyReconciler) setPullRequestState(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	list, err := r.listPullRequestsForCTP(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %q status update: %w", ctp.Name, err)
	}
	if len(list.Items) == 0 {
		return nil
	}
	if len(list.Items) > 1 {
		return tooManyPRsError(list)
	}
	pr := &list.Items[0]
	if pr.Status.ID == "" && pr.Status.State == "" {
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
		controllerutil.ContainsFinalizer(pr, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) &&
		pullRequestStatusIsFinalized(pr) &&
		r.enqueueFunc != nil {
		r.enqueueFunc(ctp.Namespace, ctp.Name)
	}
	return nil
}

// emitPromotionLifecycleEvents records PromotionStarted / PromotionBlocked / PromotionCompleted events (B20).
func (r *ChangeTransferPolicyReconciler) emitPromotionLifecycleEvents(ctp *promoterv1alpha1.ChangeTransferPolicy, prev *promoterv1alpha1.ChangeTransferPolicyStatus) {
	cur := &ctp.Status
	pending := func(s *promoterv1alpha1.ChangeTransferPolicyStatus) bool {
		return s.Proposed.Dry.Sha != "" && s.Proposed.Dry.Sha != s.Active.Dry.Sha
	}
	pendingNow := pending(cur)
	pendingBefore := pending(prev)
	newAttempt := pendingNow && (!pendingBefore || prev.Proposed.Dry.Sha != cur.Proposed.Dry.Sha)

	if newAttempt {
		r.event(ctp, "Normal", constants.PromotionStartedReason, "Promoting", constants.PromotionStartedMessage,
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
			eventType := "Normal"
			if cs.Phase == string(promoterv1alpha1.CommitPhaseFailure) {
				eventType = "Warning"
			}
			r.event(ctp, eventType, constants.PromotionBlockedReason, "Promoting", constants.PromotionBlockedMessage,
				cur.Proposed.Dry.Sha, ctp.Spec.ActiveBranch, cs.Key, cs.Phase)
		}
	}

	if prev.Active.Dry.Sha != "" && cur.Active.Dry.Sha != "" && prev.Active.Dry.Sha != cur.Active.Dry.Sha {
		r.event(ctp, "Normal", constants.PromotionCompletedReason, "Promoting", constants.PromotionCompletedMessage,
			ctp.Spec.ActiveBranch, cur.Active.Dry.Sha, prev.Active.Dry.Sha)
	}
}

// handlePRFinalizerRemoval writes the promotion history note and releases the CTP finalizer on a
// deleted PullRequest once its outcome is recorded in the CTP status (B30).
func (r *ChangeTransferPolicyReconciler) handlePRFinalizerRemoval(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	logger := log.FromContext(ctx)
	list, err := r.listPullRequestsForCTP(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests for finalizer check: %w", err)
	}
	if len(list.Items) == 0 {
		return nil
	}
	if len(list.Items) > 1 {
		return tooManyPRsError(list)
	}

	var livePR promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKeyFromObject(&list.Items[0]), &livePR); err != nil {
		return fmt.Errorf("failed to get PullRequest for finalizer removal: %w", err)
	}
	if livePR.DeletionTimestamp.IsZero() || !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
		return nil
	}

	if err := r.ensurePromotionHistoryNote(ctx, ctp, gitOperations, &livePR); err != nil {
		r.event(ctp, "Warning", constants.PromotionHistoryNoteFailedReason, "WritingPromotionHistoryNote",
			constants.PromotionHistoryNoteFailedMessage, livePR.Name, err)
		return fmt.Errorf("failed to write promotion history note for PullRequest %q: %w", livePR.Name, err)
	}

	status := ctp.Status.PullRequest
	if status == nil ||
		status.ID != livePR.Status.ID ||
		status.State != livePR.Status.State ||
		status.MergedTargetSha != livePR.Status.MergedTargetSha ||
		!pullRequestStatusIsFinalized(&livePR) {
		logger.V(4).Info("keeping CTP finalizer on PullRequest until its outcome is recorded", "pullRequest", livePR.Name)
		return nil
	}

	target := &promoterv1alpha1.PullRequest{}
	target.Name = livePR.Name
	target.Namespace = livePR.Namespace
	if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to remove CTP finalizer from PullRequest: %w", err)
	}
	logger.Info("released CTP finalizer on PullRequest", "pullRequest", livePR.Name)
	return nil
}

// ensurePromotionHistoryNote writes the promotion-history note on the merge commit once (B31).
func (r *ChangeTransferPolicyReconciler) ensurePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged || livePR.Status.MergedTargetSha == "" {
		return nil
	}
	mergeSha := livePR.Status.MergedTargetSha
	existing, err := gitOperations.GetHistoryNote(ctx, mergeSha)
	if err != nil {
		return fmt.Errorf("failed to check for an existing history note on merge commit %q: %w", mergeSha, err)
	}
	if len(existing) > 0 {
		return nil
	}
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

// writePromotionHistoryNote writes the PR's trailers, reconciled with the merge commit, as a note (B32).
func (r *ChangeTransferPolicyReconciler) writePromotionHistoryNote(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations, livePR *promoterv1alpha1.PullRequest) error {
	logger := log.FromContext(ctx)
	if livePR.Status.State != promoterv1alpha1.PullRequestMerged {
		return nil
	}
	noteTrailers, err := git.ParseTrailersFromMessage(ctx, livePR.Spec.Commit.Message)
	if err != nil {
		return fmt.Errorf("failed to parse trailers from PullRequest commit message: %w", err)
	}
	mergeSha := livePR.Status.MergedTargetSha
	if len(noteTrailers) == 0 || mergeSha == "" {
		return nil
	}

	if _, ok := noteTrailers[constants.TrailerPullRequestMergeTime]; !ok {
		mergeMeta, err := gitOperations.GetShaMetadataFromGit(ctx, mergeSha)
		if err != nil {
			return fmt.Errorf("failed to get commit time for merge commit %q: %w", mergeSha, err)
		}
		noteTrailers[constants.TrailerPullRequestMergeTime] = []string{mergeMeta.CommitTime.Format(time.RFC3339)}
	}

	mergedDry := ""
	dryMeta, err := gitOperations.GetShaMetadataFromFile(ctx, mergeSha, ctp.Spec.ActivePath)
	if err != nil {
		if _, ok := errors.AsType[*git.MalformedHydratorMetadataError](err); !ok {
			return fmt.Errorf("failed to read dry sha from merge commit %q: %w", mergeSha, err)
		}
		logger.Info("merge commit has malformed hydrator metadata, keeping the snapshot trailers", "mergeSha", mergeSha, "error", err.Error())
	} else {
		mergedDry = dryMeta.Sha
	}

	snapshotDry := getFirstTrailerValue(noteTrailers, constants.TrailerShaDryProposed)
	if mergedDry != "" && mergedDry != snapshotDry {
		r.event(ctp, "Warning", constants.PromotionHistoryNoteMergeCommitSnapshotMismatchReason, "WritingPromotionHistoryNote",
			constants.PromotionHistoryNoteMergeCommitSnapshotMismatchMessage, livePR.Name, snapshotDry, mergedDry)
		noteTrailers[constants.TrailerShaDryProposed] = []string{mergedDry}
		parents, err := gitOperations.GetCommitParents(ctx, mergeSha)
		if err != nil {
			logger.Info("failed to read merge commit parents, keeping the snapshot hydrated SHA", "mergeSha", mergeSha, "error", err.Error())
		} else if len(parents) >= 2 {
			noteTrailers[constants.TrailerShaHydratedProposed] = []string{parents[1]}
		}
		noteTrailers[constants.TrailerMergeCommitSnapshotMismatch] = []string{"true"}
	}

	if err := gitOperations.SetHistoryNote(ctx, mergeSha, noteTrailers); err != nil {
		return fmt.Errorf("failed to set history note on merge commit %q: %w", mergeSha, err)
	}
	return nil
}

// enqueuePullRequestsForCTP wakes the CTP's open PRs so an externally merged PR is noticed quickly.
func (r *ChangeTransferPolicyReconciler) enqueuePullRequestsForCTP(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) {
	if r.EnqueuePR == nil || ctp.Status.PullRequest == nil || ctp.Status.PullRequest.ID == "" ||
		ctp.Status.PullRequest.State != promoterv1alpha1.PullRequestOpen {
		return
	}
	list, err := r.listPullRequestsForCTP(ctx, ctp)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list PullRequests to enqueue")
		return
	}
	for i := range list.Items {
		if !list.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		r.EnqueuePR(list.Items[i].Namespace, list.Items[i].Name)
	}
}

// getPromotionStrategy returns the controlling PromotionStrategy owner of ctp, or nil when there is none.
func (r *ChangeTransferPolicyReconciler) getPromotionStrategy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) (*promoterv1alpha1.PromotionStrategy, error) {
	for _, ref := range ctp.OwnerReferences {
		if ref.Kind != "PromotionStrategy" || ref.Controller == nil || !*ref.Controller {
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

// pullRequestName returns the PullRequest object name for ctp (B63).
func (r *ChangeTransferPolicyReconciler) pullRequestName(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitRepo *promoterv1alpha1.GitRepository) (string, error) {
	name, err := utils.PullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get PullRequest name: %w", err)
	}
	legacyName, err := utils.LegacyPullRequestName(gitRepo, ctp.Spec.ProposedBranch, ctp.Spec.ActiveBranch)
	if err != nil {
		return "", fmt.Errorf("failed to get legacy PullRequest name: %w", err)
	}
	if r.legacyPullRequestNameOnly != nil && r.legacyPullRequestNameOnly(ctp) {
		return legacyName, nil
	}
	if legacyName == name {
		return name, nil
	}

	var current promoterv1alpha1.PullRequest
	err = r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: name}, &current)
	if err == nil {
		return name, nil
	}
	if !k8serrors.IsNotFound(err) {
		return "", fmt.Errorf("failed to get PullRequest %q: %w", name, err)
	}

	var legacy promoterv1alpha1.PullRequest
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: legacyName}, &legacy); err != nil {
		if k8serrors.IsNotFound(err) {
			return name, nil
		}
		return "", fmt.Errorf("failed to get PullRequest %q: %w", legacyName, err)
	}
	if !metav1.IsControlledBy(&legacy, ctp) {
		return name, nil
	}
	return legacyName, nil
}

// createOrUpdatePullRequest keeps the CTP's PullRequest in line with the proposed promotion (B33).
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
		logger.Info("skipping pull request because of a restore", "pendingRevert", gate.pendingRevert, "blockedDrySha", gate.blockedDrySha)
		return nil, nil
	}

	var gitRepo promoterv1alpha1.GitRepository
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Spec.RepositoryReference.Name}, &gitRepo); err != nil {
		return nil, fmt.Errorf("failed to get GitRepository %q: %w", ctp.Spec.RepositoryReference.Name, err)
	}
	prName, err := r.pullRequestName(ctx, ctp, &gitRepo)
	if err != nil {
		return nil, err
	}

	ps, err := r.getPromotionStrategy(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to get PromotionStrategy for template: %w", err)
	}
	prt, err := r.SettingsMgr.GetPullRequestControllersTemplate(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get pull request template from settings: %w", err)
	}
	data := map[string]any{
		"ChangeTransferPolicy": ctp,
		"PromotionStrategy":    ps,
	}
	title, description, err := TemplatePullRequest(prt, data)
	if err != nil {
		return nil, err
	}
	commitMessage, err := TemplateCommitMessage(prt, data)
	if err != nil {
		return nil, err
	}
	commitMessage = strings.TrimRight(commitMessage, "\n")

	var existing promoterv1alpha1.PullRequest
	exists := true
	if err := r.Get(ctx, client.ObjectKey{Namespace: ctp.Namespace, Name: prName}, &existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("failed to get existing PullRequest: %w", err)
		}
		exists = false
	}
	if exists {
		switch existing.Status.State {
		case promoterv1alpha1.PullRequestMerged, promoterv1alpha1.PullRequestClosed, promoterv1alpha1.PullRequestMergedOrClosed:
			return &existing, nil
		}
		if !existing.DeletionTimestamp.IsZero() {
			return &existing, nil
		}
		t, err := pullRequestTrailers(ctp, &existing)
		if err != nil {
			return nil, err
		}
		commitMessage = assembleCommitMessageWithTrailers(commitMessage, t)
	}

	state := promoterv1alpha1.PullRequestOpen
	if exists {
		state = existing.Spec.State
	}

	var specLabels []string
	if expression := pullRequestLabelsExpression(ctp); expression != "" {
		desired, err := r.desiredPullRequestLabels(ctp, ps, expression)
		if err != nil {
			return nil, fmt.Errorf("failed to evaluate pull request labels: %w", err)
		}
		specLabels = desired
	} else if exists {
		specLabels = existing.Spec.Labels
	}

	isController := true
	blockOwnerDeletion := true
	draft := &promoterv1alpha1.PullRequest{}
	draft.Name = prName
	draft.Namespace = ctp.Namespace
	draft.Labels = utils.StampInstanceIDLabel(ctpPullRequestLabels(ctp))
	draft.OwnerReferences = []metav1.OwnerReference{{
		APIVersion:         promoterv1alpha1.GroupVersion.String(),
		Kind:               "ChangeTransferPolicy",
		Name:               ctp.Name,
		UID:                ctp.UID,
		Controller:         &isController,
		BlockOwnerDeletion: &blockOwnerDeletion,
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
		r.event(ctp, "Normal", constants.PullRequestCreatedReason, "CreatingPullRequest", constants.PullRequestCreatedMessage, prName)
	}
	return applied, nil
}

// pullRequestTrailers builds the trailers for an existing PR's commit message (B33 step 6).
func pullRequestTrailers(ctp *promoterv1alpha1.ChangeTransferPolicy, existing *promoterv1alpha1.PullRequest) (trailers, error) {
	t := trailers{
		constants.TrailerPullRequestID:           existing.Status.ID,
		constants.TrailerPullRequestSourceBranch: ctp.Spec.ProposedBranch,
		constants.TrailerPullRequestTargetBranch: ctp.Spec.ActiveBranch,
		constants.TrailerPullRequestCreationTime: existing.Status.PRCreationTime.Format(time.RFC3339),
		constants.TrailerPullRequestUrl:          existing.Status.Url,
	}
	add := func(prefix string, statuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase) error {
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
	if err := add(constants.TrailerCommitStatusActivePrefix, ctp.Status.Active.CommitStatuses); err != nil {
		return nil, err
	}
	if err := add(constants.TrailerCommitStatusProposedPrefix, ctp.Status.Proposed.CommitStatuses); err != nil {
		return nil, err
	}
	t[constants.TrailerShaHydratedActive] = ctp.Status.Active.Hydrated.Sha
	t[constants.TrailerShaHydratedProposed] = ctp.Status.Proposed.Hydrated.Sha
	t[constants.TrailerShaDryActive] = ctp.Status.Active.Dry.Sha
	t[constants.TrailerShaDryProposed] = ctp.Status.Proposed.Dry.Sha
	return t, nil
}

// pullRequestLabelsExpression returns the CTP's PR label expression, or "".
func pullRequestLabelsExpression(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if ctp.Spec.PullRequest == nil || ctp.Spec.PullRequest.Labels == nil {
		return ""
	}
	return ctp.Spec.PullRequest.Labels.Expression
}

// desiredPullRequestLabels evaluates the label expression (B34).
func (r *ChangeTransferPolicyReconciler) desiredPullRequestLabels(ctp *promoterv1alpha1.ChangeTransferPolicy, ps *promoterv1alpha1.PromotionStrategy, expression string) ([]string, error) {
	desired, err := r.labelEvaluator.Evaluate(expression, prlabels.ExpressionContext{
		Status:            ctp.Status,
		Spec:              ctp.Spec,
		PromotionStrategy: ps,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate pull request labels expression: %w", err)
	}
	return desired, nil
}

// pullRequestApplyOwnedByChangeTransferPolicy builds the SSA configuration this controller owns on a PullRequest (B40).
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
	if len(pr.Spec.Labels) > 0 {
		spec = spec.WithLabels(pr.Spec.Labels...)
	} else if pr.Spec.Labels != nil {
		spec.Labels = []string{}
	}

	apply := acv1alpha1.PullRequest(pr.Name, pr.Namespace).
		WithLabels(pr.Labels).
		WithSpec(spec)
	for _, ref := range pr.OwnerReferences {
		controllerRef := ref.Controller != nil && *ref.Controller
		blockOwnerDeletion := ref.BlockOwnerDeletion != nil && *ref.BlockOwnerDeletion
		apply = apply.WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(ref.APIVersion).
			WithKind(ref.Kind).
			WithName(ref.Name).
			WithUID(ref.UID).
			WithController(controllerRef).
			WithBlockOwnerDeletion(blockOwnerDeletion))
	}
	if includeCTPFinalizer {
		apply = apply.WithFinalizers(promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer)
	}
	return apply
}

// assembleCommitMessageWithTrailers appends trailers as the final paragraph of base (B35).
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

// encodeTrailerDescription JSON-encodes a commit status description for a trailer value (B36).
func encodeTrailerDescription(description string) (string, error) {
	b, err := json.Marshal(description)
	if err != nil {
		return "", fmt.Errorf("encode commit status description: %w", err)
	}
	return string(b), nil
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

// removeKnownTrailers drops every line that starts with a promoter trailer key (B37).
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

// getFirstTrailerValue returns the first value of key, or "" (B38).
func getFirstTrailerValue(trailers map[string][]string, key string) string {
	values := trailers[key]
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// upsertChangeTransferPolicyHistory applies the CTP's ChangeTransferPolicyHistory object (B42).
func (r *ChangeTransferPolicyReconciler) upsertChangeTransferPolicyHistory(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	name := utils.GetChangeTransferPolicyHistoryName(ctp.Name)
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
	apply := acv1alpha1.ChangeTransferPolicyHistory(name, ctp.Namespace).
		WithLabels(historyLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("ChangeTransferPolicy").
			WithName(ctp.Name).
			WithUID(ctp.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	target := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	target.Name = name
	target.Namespace = ctp.Namespace
	if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: apply},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return fmt.Errorf("failed to apply ChangeTransferPolicyHistory %q: %w", name, err)
	}
	return nil
}

// handleFinalizer manages the CTP cleanup finalizer. It returns true when the CTP is being deleted (B44).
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

// cleanupForDeletedChangeTransferPolicy deletes the history object and releases the CTP finalizer on PRs.
func (r *ChangeTransferPolicyReconciler) cleanupForDeletedChangeTransferPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) error {
	historyName := utils.GetChangeTransferPolicyHistoryName(ctp.Name)
	history := &promoterv1alpha1.ChangeTransferPolicyHistory{}
	history.Name = historyName
	history.Namespace = ctp.Namespace
	if err := r.Delete(ctx, history); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete ChangeTransferPolicyHistory %q: %w", historyName, err)
	}

	list, err := r.listPullRequestsForCTP(ctx, ctp)
	if err != nil {
		return fmt.Errorf("failed to list PullRequests: %w", err)
	}
	for i := range list.Items {
		var livePR promoterv1alpha1.PullRequest
		if err := r.Get(ctx, client.ObjectKeyFromObject(&list.Items[i]), &livePR); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get PullRequest %q: %w", list.Items[i].Name, err)
		}
		if !controllerutil.ContainsFinalizer(&livePR, promoterv1alpha1.ChangeTransferPolicyPullRequestFinalizer) {
			continue
		}
		target := &promoterv1alpha1.PullRequest{}
		target.Name = livePR.Name
		target.Namespace = livePR.Namespace
		if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: pullRequestApplyOwnedByChangeTransferPolicy(&livePR, nil, false)},
			client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to remove CTP finalizer from PullRequest %q: %w", livePR.Name, err)
		}
	}
	return nil
}

// changeTransferPolicyNameForRevert maps a RestoreActiveCommit to its policy name, or "" (B46).
func changeTransferPolicyNameForRevert(rc *promoterv1alpha1.RestoreActiveCommit) string {
	if rc.Spec.PromotionStrategyRef.Name == "" || rc.Spec.Branch == "" {
		return ""
	}
	return utils.ChangeTransferPolicyNameForEnvironment(rc.Spec.PromotionStrategyRef.Name, rc.Spec.Branch)
}

// restoreActiveCommitsForPolicy lists the policy's RestoreActiveCommits that are not being deleted (B46).
func (r *ChangeTransferPolicyReconciler) restoreActiveCommitsForPolicy(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy) ([]promoterv1alpha1.RestoreActiveCommit, error) {
	var list promoterv1alpha1.RestoreActiveCommitList
	if err := r.List(ctx, &list, client.InNamespace(ctp.Namespace)); err != nil {
		return nil, fmt.Errorf("failed to list RestoreActiveCommits for ChangeTransferPolicy %q: %w", ctp.Name, err)
	}
	out := make([]promoterv1alpha1.RestoreActiveCommit, 0, len(list.Items))
	for _, rc := range list.Items {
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

// restoreBlockState prefetches the history note and reads the restore gate of the active tip.
func restoreBlockState(ctx context.Context, gitOperations *git.EnvironmentOperations, tip, activePath string) (git.RestoreBlock, error) {
	if err := gitOperations.LoadHistoryNotes(ctx, tip); err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to prefetch history note for active tip %q: %w", tip, err)
	}
	state, err := gitOperations.RestoreBlockState(ctx, tip, activePath)
	if err != nil {
		return git.RestoreBlock{}, fmt.Errorf("failed to read restore gate for active tip %q: %w", tip, err)
	}
	return state, nil
}

// evaluateRevertGate computes the restore state for this reconcile (B47).
func (r *ChangeTransferPolicyReconciler) evaluateRevertGate(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (revertGate, error) {
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return revertGate{}, err
	}
	for _, rc := range rcs {
		if rc.Status.RestoredFrom != rc.Spec.Sha {
			return revertGate{pendingRevert: rc.Name}, nil
		}
	}
	state, err := restoreBlockState(ctx, gitOperations, ctp.Status.Active.Hydrated.Sha, ctp.Spec.ActivePath)
	if err != nil {
		return revertGate{}, err
	}
	return revertGate{
		isRestoreTip:  state.IsRestore,
		unblocked:     state.Unblocked,
		blockedDrySha: state.BlockedDrySha,
	}, nil
}

// skipPullRequestAfterRevert reports whether no PR should be opened or updated because of a restore (B48).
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

// restoreActiveCommitSuperseded reports whether a restore at activeSha is behind tip (B49).
func restoreActiveCommitSuperseded(activeSha, tip string, isAncestor bool) bool {
	if activeSha == "" || tip == "" || activeSha == tip {
		return false
	}
	return isAncestor
}

// commitNotInClone reports whether err says a commit is missing from the clone (B49).
func commitNotInClone(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Not a valid object name") ||
		strings.Contains(msg, "Not a valid commit name") ||
		strings.Contains(msg, "not our ref")
}

// deleteSupersededRestoreActiveCommits deletes RestoreActiveCommits whose restore is behind the active tip (B50).
func (r *ChangeTransferPolicyReconciler) deleteSupersededRestoreActiveCommits(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	for i := range rcs {
		rc := &rcs[i]
		if rc.Status.ActiveSha == "" {
			continue
		}
		isAncestor, err := gitOperations.CommitIsAncestor(ctx, rc.Status.ActiveSha, tip)
		if commitNotInClone(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to check whether RestoreActiveCommit %q restore %q is behind active tip %q: %w", rc.Name, rc.Status.ActiveSha, tip, err)
		}
		if !restoreActiveCommitSuperseded(rc.Status.ActiveSha, tip, isAncestor) {
			continue
		}
		r.event(ctp, "Normal", constants.RestoreSupersededReason, "Deleting", constants.RestoreSupersededMessage, rc.Name, rc.Status.ActiveSha, tip)
		if err := r.Delete(ctx, rc); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete superseded RestoreActiveCommit %q: %w", rc.Name, err)
		}
	}
	return nil
}

// adoptRestoreTip creates a RestoreActiveCommit for a restore commit written to git without one (B51).
func (r *ChangeTransferPolicyReconciler) adoptRestoreTip(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) error {
	tip := ctp.Status.Active.Hydrated.Sha
	if tip == "" {
		return nil
	}
	rcs, err := r.restoreActiveCommitsForPolicy(ctx, ctp)
	if err != nil {
		return err
	}
	if len(rcs) > 0 {
		return nil
	}
	state, err := restoreBlockState(ctx, gitOperations, tip, ctp.Spec.ActivePath)
	if err != nil {
		return err
	}
	if !state.IsRestore || state.Unblocked || state.RestoredFrom == "" {
		return nil
	}
	ps, err := r.getPromotionStrategy(ctx, ctp)
	if err != nil {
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
	r.event(ctp, "Normal", constants.RestoreAdoptedReason, "Adopting", constants.RestoreAdoptedMessage, name, state.RestoredFrom, tip)
	return nil
}

// mergePullRequests marks the CTP's open PR merged when every proposed check passed and auto-merge is on (B53).
func (r *ChangeTransferPolicyReconciler) mergePullRequests(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gate revertGate) (*promoterv1alpha1.PullRequest, error) {
	logger := log.FromContext(ctx)
	for _, cs := range ctp.Status.Proposed.CommitStatuses {
		if cs.Phase != string(promoterv1alpha1.CommitPhaseSuccess) {
			return nil, nil
		}
	}
	if !*ctp.Spec.AutoMerge {
		return nil, nil
	}
	if gate.pendingRevert != "" {
		return nil, nil
	}
	if gate.isRestoreTip && !gate.unblocked {
		return nil, nil
	}

	list, err := r.listPullRequestsForCTP(ctx, ctp)
	if err != nil {
		return nil, fmt.Errorf("failed to list PullRequests for ChangeTransferPolicy %s and Environment %s: %w", ctp.Name, ctp.Spec.ActiveBranch, err)
	}
	if len(list.Items) > 1 {
		return nil, tooManyPRsError(list)
	}
	if len(list.Items) != 1 {
		return nil, nil
	}
	pr := list.Items[0]
	if pr.Status.State != promoterv1alpha1.PullRequestOpen || pr.Spec.State != promoterv1alpha1.PullRequestOpen {
		return &pr, nil
	}
	if pr.Spec.MergeSha != ctp.Status.Proposed.Hydrated.Sha {
		logger.Info("not merging PullRequest whose mergeSha is not the current proposed hydrated SHA",
			"pullRequest", pr.Name, "mergeSha", pr.Spec.MergeSha, "proposedHydratedSha", ctp.Status.Proposed.Hydrated.Sha)
		return &pr, nil
	}
	if pr.Status.ID == "" {
		ready := meta.FindStatusCondition(pr.Status.Conditions, string(promoterConditions.Ready))
		if ready != nil && ready.Status == metav1.ConditionFalse {
			return &pr, fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", ready.Reason, ready.Message)
		}
		return &pr, fmt.Errorf("cannot merge PullRequest %q without an ID", pr.Name)
	}

	merged := promoterv1alpha1.PullRequestMerged
	target := &promoterv1alpha1.PullRequest{}
	target.Name = pr.Name
	target.Namespace = pr.Namespace
	if err := r.Patch(ctx, target, utils.ApplyPatch{ApplyConfig: pullRequestApplyOwnedByChangeTransferPolicy(&pr, &merged, true)},
		client.FieldOwner(constants.ChangeTransferPolicyControllerFieldOwner), client.ForceOwnership); err != nil {
		return &pr, fmt.Errorf("failed to apply PR %q state to merged: %w", pr.Name, err)
	}
	r.event(ctp, "Normal", constants.PullRequestMergedReason, "MergingPullRequest", constants.PullRequestMergedMessage, pr.Name)
	return target, nil
}

// mergeOnConflict resolves conflicts between proposed and active with an ours-merge (B55).
func (r *ChangeTransferPolicyReconciler) mergeOnConflict(ctx context.Context, ctp *promoterv1alpha1.ChangeTransferPolicy, gitOperations *git.EnvironmentOperations) (bool, error) {
	proposed := ctp.Spec.ProposedBranch
	active := ctp.Spec.ActiveBranch
	if ctp.Status.Proposed.Hydrated.Sha != "" && ctp.Status.Proposed.Hydrated.Sha == ctp.Status.Active.Hydrated.Sha {
		return false, nil
	}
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
	r.event(ctp, "Normal", constants.ResolvedConflictReason, "ResolvingConflict", constants.ResolvedConflictMessage, proposed, active)
	return true, nil
}

// TemplatePullRequest renders the pull request title and description (B57).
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

// TemplateCommitMessage renders the merge commit message, or "" when no template is configured (B57).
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
