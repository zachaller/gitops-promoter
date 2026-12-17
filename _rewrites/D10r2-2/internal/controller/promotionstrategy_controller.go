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
	"path"
	"reflect"
	"sync"
	"time"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/ordercommitstatusgate"
)

// defaultEnqueueThreshold is the production enqueue spacing / retry period.
const defaultEnqueueThreshold = 15 * time.Second

const (
	// enqueueStateSweepInterval is how often stale per-CTP enqueue state is swept.
	enqueueStateSweepInterval = time.Hour
	// enqueueStateMaxIdle is how long a per-CTP enqueue state may go unseen before it is swept.
	enqueueStateMaxIdle = time.Hour
	// maxLastHealthyDryShas bounds status.environments[].lastHealthyDryShas.
	maxLastHealthyDryShas = 10
)

// PromotionStrategyReconciler reconciles a PromotionStrategy object.
type PromotionStrategyReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTMapper  meta.RESTMapper
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP enqueues a CTP reconcile without modifying the CTP. May be nil (enqueues are no-ops).
	EnqueueCTP CTPEnqueueFunc

	// enqueueThreshold overrides defaultEnqueueThreshold when > 0.
	enqueueThreshold time.Duration

	// enqueueStateMutex guards enqueueStates.
	enqueueStateMutex sync.Mutex
	// noteBasedHydratorPromotionStrategies holds the UIDs (types.UID -> struct{}) of PromotionStrategies
	// that were ever seen with a CTP carrying a proposed git-note dry SHA.
	noteBasedHydratorPromotionStrategies sync.Map
	// enqueueStates holds per-CTP enqueue state; lazily created under enqueueStateMutex.
	enqueueStates map[client.ObjectKey]*ctpEnqueueState
}

// ctpDisagreement is the (effective SHA, batch target) pair of an out-of-sync CTP.
type ctpDisagreement struct {
	current string
	target  string
}

// ctpEnqueueState is the in-memory enqueue bookkeeping for one CTP.
type ctpEnqueueState struct {
	lastEnqueue time.Time
	lastSeen    time.Time
	armed       ctpDisagreement
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=dependentssuccessfulcommitstatuses,verbs=get
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=changetransferpolicies,verbs=get;list;watch;patch;create;delete
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile creates and maintains one ChangeTransferPolicy per environment of a PromotionStrategy,
// removes orphaned ones, and aggregates their status.
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PromotionStrategy")
	startTime := time.Now()

	var ps promoterv1alpha1.PromotionStrategy
	var previousReady *metav1.Condition
	skipStatusUpdate := false
	// Status is written via Server-Side Apply by the deferred handler. Don't write status manually.
	defer func() {
		if skipStatusUpdate {
			return
		}
		if p := recover(); p != nil {
			logger.Error(nil, "recovered from panic in PromotionStrategy reconciliation", "panic", p)
			err = fmt.Errorf("panic in PromotionStrategy reconciliation: %v", p)
			result = ctrl.Result{}
		}
		utils.HandleReconciliationResult(ctx, startTime, &ps, r.Client, r.Recorder, constants.PromotionStrategyControllerFieldOwner, &result, &err, &previousReady)
	}()

	if err = r.Get(ctx, req.NamespacedName, &ps, &client.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("PromotionStrategy not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get PromotionStrategy")
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", req.Name, err)
	}

	if !ps.DeletionTimestamp.IsZero() {
		// CTPs are cleaned up by garbage collection via their owner reference.
		skipStatusUpdate = true
		return ctrl.Result{}, nil
	}

	previousReady = utils.RemoveReadyCondition(&ps)

	gateKey, err := ordercommitstatusgate.Resolve(ctx, r.Client, r.RESTMapper, &ps)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to resolve orderCommitStatusRef: %w", err)
	}

	if err = ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	ctps := make([]*promoterv1alpha1.ChangeTransferPolicy, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		ctp, upsertErr := r.upsertChangeTransferPolicy(ctx, &ps, environment, gateKey)
		if upsertErr != nil {
			logger.Error(upsertErr, "failed to upsert ChangeTransferPolicy", "branch", environment.Branch)
			return ctrl.Result{}, fmt.Errorf("failed to create ChangeTransferPolicy for branch %q: %w", environment.Branch, upsertErr)
		}
		ctps[i] = ctp
	}

	if err = r.cleanupOrphanedChangeTransferPolicies(ctx, &ps, ctps); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to cleanup orphaned ChangeTransferPolicies: %w", err)
	}

	r.calculateStatus(&ps, ctps)

	r.enqueueOutOfSyncCTPs(ctx, ps.UID, ctps)

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.PromotionStrategyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy requeue duration: %w", err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager registers field indexes and the controller with the Manager.
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.CommitStatus{}, ".spec.sha", func(rawObj client.Object) []string {
		//nolint:forcetypeassert // type is guaranteed by the IndexField API
		cs := rawObj.(*promoterv1alpha1.CommitStatus)
		return []string{cs.Spec.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .spec.sha: %w", err)
	}

	if err := RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err //nolint:wrapcheck // error already carries context
	}

	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.ChangeTransferPolicy{}); err != nil {
		return fmt.Errorf("PromotionStrategy controller: %w", err)
	}

	// Use Direct methods: the cache is not started during SetupWithManager.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.PromotionStrategyConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PromotionStrategy rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.PromotionStrategyConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get PromotionStrategy max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.PromotionStrategy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&promoterv1alpha1.ChangeTransferPolicy{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// upsertChangeTransferPolicy applies the ChangeTransferPolicy for one environment with Server-Side Apply
// and returns the server's view of it (including its current status).
func (r *PromotionStrategyReconciler) upsertChangeTransferPolicy(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, environment promoterv1alpha1.Environment, gateKey string) (*promoterv1alpha1.ChangeTransferPolicy, error) {
	logger := log.FromContext(ctx)

	ctpName := utils.ChangeTransferPolicyNameForEnvironment(ps.Name, environment.Branch)

	activePath := environment.ActivePath
	if activePath == "" {
		activePath = ps.Spec.ActivePath
	}
	proposedBranch := environment.Branch + "-next"
	if activePath != "" {
		proposedBranch = path.Join(proposedBranch, activePath)
	}

	spec := acv1alpha1.ChangeTransferPolicySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithProposedBranch(proposedBranch).
		WithActiveBranch(environment.Branch)
	if activePath != "" {
		spec = spec.WithActivePath(activePath)
	}

	activeCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(environment.ActiveCommitStatuses)+len(ps.Spec.ActiveCommitStatuses))
	for _, cs := range environment.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	for _, cs := range ps.Spec.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	if len(activeCommitStatuses) > 0 {
		spec = spec.WithActiveCommitStatuses(activeCommitStatuses...)
	}

	proposedKeys := make([]string, 0, len(environment.ProposedCommitStatuses)+len(ps.Spec.ProposedCommitStatuses)+1)
	for _, cs := range environment.ProposedCommitStatuses {
		proposedKeys = append(proposedKeys, cs.Key)
	}
	for _, cs := range ps.Spec.ProposedCommitStatuses {
		proposedKeys = append(proposedKeys, cs.Key)
	}
	if gateKey != "" {
		gatePresent := false
		for _, k := range proposedKeys {
			if k == gateKey {
				gatePresent = true
				break
			}
		}
		if !gatePresent {
			proposedKeys = append(proposedKeys, gateKey)
		}
	}
	if len(proposedKeys) > 0 {
		proposedCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(proposedKeys))
		for _, k := range proposedKeys {
			proposedCommitStatuses = append(proposedCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(k))
		}
		spec = spec.WithProposedCommitStatuses(proposedCommitStatuses...)
	}

	if environment.AutoMerge != nil {
		spec = spec.WithAutoMerge(*environment.AutoMerge)
	}

	if ps.Spec.PullRequest != nil {
		prPolicy := acv1alpha1.PullRequestPolicySpec()
		if ps.Spec.PullRequest.Labels != nil {
			prPolicy = prPolicy.WithLabels(acv1alpha1.ScmLabelsSpec().WithExpression(ps.Spec.PullRequest.Labels.Expression))
		}
		spec = spec.WithPullRequest(prPolicy)
	}

	kind := reflect.TypeFor[promoterv1alpha1.PromotionStrategy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	ctpLabels := map[string]string{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
		promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(environment.Branch),
	}

	ctpApply := acv1alpha1.ChangeTransferPolicy(ctpName, ps.Namespace).
		WithLabels(utils.StampInstanceIDLabel(ctpLabels)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ps.Name).
			WithUID(ps.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	ctp.Name = ctpName
	ctp.Namespace = ps.Namespace
	if err := r.Patch(ctx, ctp, utils.ApplyPatch{ApplyConfig: ctpApply}, client.FieldOwner(constants.PromotionStrategyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply ChangeTransferPolicy %q: %w", ctpName, err)
	}

	logger.V(4).Info("Applied ChangeTransferPolicy", "name", ctpName)
	return ctp, nil
}

// cleanupOrphanedChangeTransferPolicies deletes CTPs controlled by ps that no longer correspond to an environment.
func (r *PromotionStrategyReconciler) cleanupOrphanedChangeTransferPolicies(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	var ctpList promoterv1alpha1.ChangeTransferPolicyList
	if err := r.List(ctx, &ctpList,
		client.InNamespace(ps.Namespace),
		client.MatchingFields{utils.ControllerOwnerUIDField: string(ps.GetUID())},
		client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name)},
	); err != nil {
		return fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}

	expected := make(map[string]struct{}, len(ctps))
	for _, ctp := range ctps {
		if ctp != nil {
			expected[ctp.Name] = struct{}{}
		}
	}

	for i := range ctpList.Items {
		ctp := &ctpList.Items[i]
		if _, ok := expected[ctp.Name]; ok {
			continue
		}
		if !metav1.IsControlledBy(ctp, ps) {
			continue
		}

		logger.Info("Deleting orphaned ChangeTransferPolicy", "name", ctp.Name)
		if err := r.Delete(ctx, ctp); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete orphaned ChangeTransferPolicy %q: %w", ctp.Name, err)
		}

		if r.Recorder != nil {
			r.Recorder.Eventf(ps, nil, "Normal", constants.OrphanedChangeTransferPolicyDeletedReason, "CleaningOrphanedResources", constants.OrphanedChangeTransferPolicyDeletedMessage, ctp.Name)
		}
	}

	return nil
}

// calculateStatus rebuilds ps.Status.Environments from ctps (aligned with ps.Spec.Environments) and
// inherits a not-ready Ready condition from the CTPs.
func (r *PromotionStrategyReconciler) calculateStatus(ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	existing := make(map[string]promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for _, envStatus := range ps.Status.Environments {
		if _, ok := existing[envStatus.Branch]; !ok {
			existing[envStatus.Branch] = envStatus
		}
	}

	environments := make([]promoterv1alpha1.EnvironmentStatus, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		envStatus := existing[environment.Branch]
		if i < len(ctps) && ctps[i] != nil {
			ctp := ctps[i]
			envStatus.Branch = ctp.Spec.ActiveBranch
			envStatus.Active = ctp.Status.Active
			envStatus.Proposed = ctp.Status.Proposed
			envStatus.PullRequest = ctp.Status.PullRequest
		} else {
			envStatus.Branch = environment.Branch
		}
		if len(envStatus.LastHealthyDryShas) > maxLastHealthyDryShas {
			envStatus.LastHealthyDryShas = envStatus.LastHealthyDryShas[:maxLastHealthyDryShas]
		}
		environments[i] = envStatus
	}
	ps.Status.Environments = environments

	nonNil := make([]*promoterv1alpha1.ChangeTransferPolicy, 0, len(ctps))
	for _, ctp := range ctps {
		if ctp != nil {
			nonNil = append(nonNil, ctp)
		}
	}
	utils.InheritNotReadyConditionFromObjects(ps, promoterConditions.ChangeTransferPolicyNotReady, nonNil...)
}

// effectiveProposedDrySha returns the proposed note dry SHA when present, else the proposed dry SHA.
func effectiveProposedDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if note := proposedNoteDrySha(ctp); note != "" {
		return note
	}
	return ctp.Status.Proposed.Dry.Sha
}

// proposedNoteDrySha returns status.proposed.note.drySha, or "" when there is no note.
func proposedNoteDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if ctp.Status.Proposed.Note == nil {
		return ""
	}
	return ctp.Status.Proposed.Note.DrySha
}

// newestEffectiveDrySha returns the effective dry SHA of the CTP with the latest proposed hydrated
// commit time among CTPs with a non-empty effective SHA (first wins on ties).
func newestEffectiveDrySha(ctps []*promoterv1alpha1.ChangeTransferPolicy) string {
	target := ""
	var targetTime time.Time
	found := false
	for _, ctp := range ctps {
		if ctp == nil {
			continue
		}
		sha := effectiveProposedDrySha(ctp)
		if sha == "" {
			continue
		}
		commitTime := ctp.Status.Proposed.Hydrated.CommitTime.Time
		if !found || commitTime.After(targetTime) {
			target = sha
			targetTime = commitTime
			found = true
		}
	}
	return target
}

// getEnqueueThreshold returns the configured enqueue threshold or the default.
func (r *PromotionStrategyReconciler) getEnqueueThreshold() time.Duration {
	if r.enqueueThreshold > 0 {
		return r.enqueueThreshold
	}
	return defaultEnqueueThreshold
}

// enqueueOutOfSyncCTPs nudges CTPs whose effective proposed dry SHA lags the newest one among their
// siblings, because SCMs send no webhooks for git-note pushes. Never blocks on timers.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(ctx context.Context, promotionStrategyUID types.UID, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	logger := log.FromContext(ctx)

	for _, ctp := range ctps {
		if ctp != nil && proposedNoteDrySha(ctp) != "" {
			r.noteBasedHydratorPromotionStrategies.Store(promotionStrategyUID, struct{}{})
			break
		}
	}

	target := newestEffectiveDrySha(ctps)
	if target == "" {
		return
	}

	_, noteBased := r.noteBasedHydratorPromotionStrategies.Load(promotionStrategyUID)

	for _, ctp := range ctps {
		if ctp == nil {
			continue
		}
		key := client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Name}
		effective := effectiveProposedDrySha(ctp)
		converged := effective == target && !(noteBased && proposedNoteDrySha(ctp) == "")
		if converged {
			r.markConverged(key)
			continue
		}
		logger.V(4).Info("ChangeTransferPolicy proposed dry SHA lags its siblings", "changeTransferPolicy", key.String(), "drySha", effective, "targetDrySha", target)
		r.handleDisagreement(key, ctpDisagreement{current: effective, target: target})
	}
}

// getOrCreateEnqueueStateLocked returns the state for key, creating the map and the state lazily.
// Must be called with enqueueStateMutex held.
func (r *PromotionStrategyReconciler) getOrCreateEnqueueStateLocked(key client.ObjectKey) *ctpEnqueueState {
	if r.enqueueStates == nil {
		r.enqueueStates = make(map[client.ObjectKey]*ctpEnqueueState)
		r.scheduleEnqueueStateSweep()
	}
	state, ok := r.enqueueStates[key]
	if !ok {
		state = &ctpEnqueueState{}
		r.enqueueStates[key] = state
	}
	return state
}

// markConverged clears the armed disagreement of key (stopping any running retry chain).
func (r *PromotionStrategyReconciler) markConverged(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	defer r.enqueueStateMutex.Unlock()
	if r.enqueueStates == nil {
		return
	}
	state, ok := r.enqueueStates[key]
	if !ok {
		return
	}
	state.lastSeen = time.Now()
	state.armed = ctpDisagreement{}
}

// handleDisagreement arms a new disagreement for key, enqueuing immediately unless the CTP was
// enqueued within the last threshold, and starts a retry chain for it.
func (r *PromotionStrategyReconciler) handleDisagreement(key client.ObjectKey, d ctpDisagreement) {
	threshold := r.getEnqueueThreshold()

	r.enqueueStateMutex.Lock()
	state := r.getOrCreateEnqueueStateLocked(key)
	now := time.Now()
	state.lastSeen = now
	if state.armed == d {
		r.enqueueStateMutex.Unlock()
		return
	}
	state.armed = d
	recentlyEnqueued := now.Sub(state.lastEnqueue) < threshold
	r.enqueueStateMutex.Unlock()

	if !recentlyEnqueued {
		r.enqueueCTPNow(key)
	}
	r.scheduleRetry(key, d, threshold)
}

// scheduleRetry schedules one retry-chain tick for (key, d) after threshold.
func (r *PromotionStrategyReconciler) scheduleRetry(key client.ObjectKey, d ctpDisagreement, threshold time.Duration) {
	time.AfterFunc(threshold, func() {
		r.enqueueStateMutex.Lock()
		state, ok := r.enqueueStates[key]
		if !ok || state.armed != d {
			r.enqueueStateMutex.Unlock()
			return
		}
		state.lastEnqueue = time.Now()
		r.enqueueStateMutex.Unlock()

		if r.EnqueueCTP != nil {
			r.EnqueueCTP(key.Namespace, key.Name)
		}
		r.scheduleRetry(key, d, threshold)
	})
}

// enqueueCTPNow records the enqueue time for key and calls EnqueueCTP (outside the mutex).
func (r *PromotionStrategyReconciler) enqueueCTPNow(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	state := r.getOrCreateEnqueueStateLocked(key)
	state.lastEnqueue = time.Now()
	r.enqueueStateMutex.Unlock()

	if r.EnqueueCTP != nil {
		r.EnqueueCTP(key.Namespace, key.Name)
	}
}

// scheduleEnqueueStateSweep starts a self-rescheduling timer that removes stale enqueue state.
func (r *PromotionStrategyReconciler) scheduleEnqueueStateSweep() {
	time.AfterFunc(enqueueStateSweepInterval, func() {
		r.enqueueStateMutex.Lock()
		cutoff := time.Now().Add(-enqueueStateMaxIdle)
		for key, state := range r.enqueueStates {
			if state.lastSeen.Before(cutoff) {
				delete(r.enqueueStates, key)
			}
		}
		r.enqueueStateMutex.Unlock()
		r.scheduleEnqueueStateSweep()
	})
}
