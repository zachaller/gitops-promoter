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
	"slices"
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
	// enqueueStateTTL is how long a per-CTP enqueue state entry may go unseen before it is swept.
	enqueueStateTTL = time.Hour
	// enqueueStateCleanupInterval is the period of the enqueue state sweeper.
	enqueueStateCleanupInterval = time.Hour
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

	// EnqueueCTP enqueues a CTP reconcile without modifying the CTP. May be nil (enqueues are then no-ops).
	EnqueueCTP CTPEnqueueFunc

	// enqueueThreshold overrides defaultEnqueueThreshold when > 0.
	enqueueThreshold time.Duration

	// enqueueStateMutex guards enqueueStates.
	enqueueStateMutex sync.Mutex
	// enqueueStates holds per-CTP enqueue bookkeeping; lazily created.
	enqueueStates map[client.ObjectKey]*ctpEnqueueState
	// noteBasedHydratorPromotionStrategies is the set of PS UIDs (types.UID -> struct{}) that were
	// ever seen with a CTP carrying a proposed git-note dry SHA.
	noteBasedHydratorPromotionStrategies sync.Map
}

// ctpDisagreement is the (effective proposed dry SHA, batch target) pair of an out-of-sync CTP.
type ctpDisagreement struct {
	effectiveSha string
	targetSha    string
}

// ctpEnqueueState is the in-memory enqueue bookkeeping for one CTP.
type ctpEnqueueState struct {
	lastEnqueued time.Time
	lastSeen     time.Time
	armed        ctpDisagreement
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

// Reconcile fans a PromotionStrategy out into one ChangeTransferPolicy per environment, removes
// orphaned ChangeTransferPolicies, aggregates their status, and nudges lagging ones.
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PromotionStrategy")
	startTime := time.Now()

	var ps promoterv1alpha1.PromotionStrategy
	var previousReady *metav1.Condition
	skipStatusUpdate := false
	defer func() {
		// recover() only works directly inside the deferred function, so convert panics here; the
		// handler then reports them like any other reconcile error.
		if rec := recover(); rec != nil {
			logger.Error(nil, "recovered from panic in reconciliation", "panic", rec)
			err = fmt.Errorf("panic in reconciliation: %v", rec)
			result = ctrl.Result{}
		}
		if skipStatusUpdate {
			return
		}
		utils.HandleReconciliationResult(ctx, startTime, &ps, r.Client, r.Recorder, constants.PromotionStrategyControllerFieldOwner, &result, &err, &previousReady)
	}()

	err = r.Get(ctx, req.NamespacedName, &ps, &client.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("PromotionStrategy not found")
			return ctrl.Result{}, nil
		}
		logger.Error(err, "failed to get PromotionStrategy")
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", req.Name, err)
	}

	if !ps.DeletionTimestamp.IsZero() {
		// Child ChangeTransferPolicies are garbage collected via their owner references.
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

	ctps := make([]*promoterv1alpha1.ChangeTransferPolicy, 0, len(ps.Spec.Environments))
	for _, environment := range ps.Spec.Environments {
		var ctp *promoterv1alpha1.ChangeTransferPolicy
		ctp, err = r.upsertChangeTransferPolicy(ctx, &ps, environment, gateKey)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create ChangeTransferPolicy for branch %q: %w", environment.Branch, err)
		}
		ctps = append(ctps, ctp)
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

// SetupWithManager registers field indexes and the controller.
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.CommitStatus{}, ".spec.sha", func(rawObj client.Object) []string {
		//nolint:forcetypeassert // type is guaranteed by the IndexField API
		cs := rawObj.(*promoterv1alpha1.CommitStatus)
		return []string{cs.Spec.Sha}
	}); err != nil {
		return fmt.Errorf("failed to set field index for .spec.sha: %w", err)
	}

	if err := RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err //nolint:wrapcheck // returned as is
	}

	// The cache is not started during setup, so configuration is read directly from the API server.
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

// upsertChangeTransferPolicy server-side applies the ChangeTransferPolicy for one environment and
// returns the object as stored by the API server (including its current status).
func (r *PromotionStrategyReconciler) upsertChangeTransferPolicy(
	ctx context.Context,
	ps *promoterv1alpha1.PromotionStrategy,
	environment promoterv1alpha1.Environment,
	gateKey string,
) (*promoterv1alpha1.ChangeTransferPolicy, error) {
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

	activeKeys := make([]string, 0, len(environment.ActiveCommitStatuses)+len(ps.Spec.ActiveCommitStatuses))
	for _, cs := range environment.ActiveCommitStatuses {
		activeKeys = append(activeKeys, cs.Key)
	}
	for _, cs := range ps.Spec.ActiveCommitStatuses {
		activeKeys = append(activeKeys, cs.Key)
	}

	proposedKeys := make([]string, 0, len(environment.ProposedCommitStatuses)+len(ps.Spec.ProposedCommitStatuses)+1)
	for _, cs := range environment.ProposedCommitStatuses {
		proposedKeys = append(proposedKeys, cs.Key)
	}
	for _, cs := range ps.Spec.ProposedCommitStatuses {
		proposedKeys = append(proposedKeys, cs.Key)
	}
	if gateKey != "" && !slices.Contains(proposedKeys, gateKey) {
		proposedKeys = append(proposedKeys, gateKey)
	}

	spec := acv1alpha1.ChangeTransferPolicySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithProposedBranch(proposedBranch).
		WithActiveBranch(environment.Branch)
	if activePath != "" {
		spec = spec.WithActivePath(activePath)
	}
	for _, key := range activeKeys {
		spec = spec.WithActiveCommitStatuses(acv1alpha1.CommitStatusSelector().WithKey(key))
	}
	for _, key := range proposedKeys {
		spec = spec.WithProposedCommitStatuses(acv1alpha1.CommitStatusSelector().WithKey(key))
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

	ctpLabels := utils.StampInstanceIDLabel(map[string]string{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
		promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(environment.Branch),
	})

	gvk := promoterv1alpha1.GroupVersion.WithKind("PromotionStrategy")
	applyConfig := acv1alpha1.ChangeTransferPolicy(ctpName, ps.Namespace).
		WithLabels(ctpLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(ps.Name).
			WithUID(ps.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	ctp := &promoterv1alpha1.ChangeTransferPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ctpName,
			Namespace: ps.Namespace,
		},
	}
	if err := r.Patch(ctx, ctp, utils.ApplyPatch{ApplyConfig: applyConfig}, client.FieldOwner(constants.PromotionStrategyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply ChangeTransferPolicy %q: %w", ctpName, err)
	}
	// Typed decoding may drop TypeMeta; restore it so Ready-condition messages name the kind.
	if ctp.GetObjectKind().GroupVersionKind().Kind == "" {
		ctp.GetObjectKind().SetGroupVersionKind(promoterv1alpha1.GroupVersion.WithKind("ChangeTransferPolicy"))
	}
	logger.V(4).Info("Applied ChangeTransferPolicy", "name", ctpName)

	return ctp, nil
}

// cleanupOrphanedChangeTransferPolicies deletes ChangeTransferPolicies labelled for (and controlled
// by) this PromotionStrategy that no longer correspond to one of its environments.
func (r *PromotionStrategyReconciler) cleanupOrphanedChangeTransferPolicies(
	ctx context.Context,
	ps *promoterv1alpha1.PromotionStrategy,
	validCTPs []*promoterv1alpha1.ChangeTransferPolicy,
) error {
	logger := log.FromContext(ctx)

	var ctpList promoterv1alpha1.ChangeTransferPolicyList
	if err := r.List(ctx, &ctpList,
		client.InNamespace(ps.Namespace),
		client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name)},
	); err != nil {
		return fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}

	validNames := make(map[string]struct{}, len(validCTPs))
	for _, ctp := range validCTPs {
		validNames[ctp.Name] = struct{}{}
	}

	for i := range ctpList.Items {
		ctp := &ctpList.Items[i]
		if _, ok := validNames[ctp.Name]; ok {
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

		r.Recorder.Eventf(ps, nil, "Normal", constants.OrphanedChangeTransferPolicyDeletedReason, "CleaningOrphanedResources", constants.OrphanedChangeTransferPolicyDeletedMessage, ctp.Name)
	}

	return nil
}

// calculateStatus rebuilds ps.Status.Environments from ctps (aligned with ps.Spec.Environments) and
// inherits a not-ready Ready condition from the ChangeTransferPolicies.
func (r *PromotionStrategyReconciler) calculateStatus(ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	environments := make([]promoterv1alpha1.EnvironmentStatus, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		for _, existing := range ps.Status.Environments {
			if existing.Branch == environment.Branch {
				environments[i] = existing
				break
			}
		}
	}

	for i := range environments {
		if i >= len(ctps) || ctps[i] == nil {
			continue
		}
		ctp := ctps[i]
		environments[i].Branch = ctp.Spec.ActiveBranch
		environments[i].Active = ctp.Status.Active
		environments[i].Proposed = ctp.Status.Proposed
		environments[i].PullRequest = ctp.Status.PullRequest
		if len(environments[i].LastHealthyDryShas) > maxLastHealthyDryShas {
			environments[i].LastHealthyDryShas = environments[i].LastHealthyDryShas[:maxLastHealthyDryShas]
		}
	}
	ps.Status.Environments = environments

	utils.InheritNotReadyConditionFromObjects(ps, promoterConditions.ChangeTransferPolicyNotReady, ctps...)
}

// effectiveProposedDrySha returns the proposed note dry SHA when present, else the proposed dry SHA.
func effectiveProposedDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if note := proposedNoteDrySha(ctp); note != "" {
		return note
	}
	return ctp.Status.Proposed.Dry.Sha
}

// proposedNoteDrySha returns the proposed git-note dry SHA, or "" when there is none.
func proposedNoteDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if ctp.Status.Proposed.Note == nil {
		return ""
	}
	return ctp.Status.Proposed.Note.DrySha
}

// newestEffectiveDrySha returns the effective dry SHA of the CTP with the latest proposed hydrated
// commit time (first in slice order on ties), ignoring CTPs without an effective SHA.
func newestEffectiveDrySha(ctps []*promoterv1alpha1.ChangeTransferPolicy) string {
	var target string
	var newest time.Time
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
		if !found || commitTime.After(newest) {
			target = sha
			newest = commitTime
			found = true
		}
	}
	return target
}

// getEnqueueThreshold returns the effective enqueue spacing / retry period.
func (r *PromotionStrategyReconciler) getEnqueueThreshold() time.Duration {
	if r.enqueueThreshold > 0 {
		return r.enqueueThreshold
	}
	return defaultEnqueueThreshold
}

// enqueueOutOfSyncCTPs nudges CTPs whose effective proposed dry SHA lags the newest one among their
// siblings. SCMs send no webhooks for git-note pushes, so without this a CTP could wait for its
// periodic requeue to notice a new hydrator note.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(ctx context.Context, promotionStrategyUID types.UID, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	logger := log.FromContext(ctx)

	for _, ctp := range ctps {
		if ctp != nil && proposedNoteDrySha(ctp) != "" {
			r.noteBasedHydratorPromotionStrategies.Store(promotionStrategyUID, struct{}{})
			break
		}
	}
	_, noteBased := r.noteBasedHydratorPromotionStrategies.Load(promotionStrategyUID)

	target := newestEffectiveDrySha(ctps)
	if target == "" {
		return
	}

	threshold := r.getEnqueueThreshold()

	for _, ctp := range ctps {
		if ctp == nil {
			continue
		}
		key := client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Name}
		effective := effectiveProposedDrySha(ctp)
		converged := effective == target && (!noteBased || proposedNoteDrySha(ctp) != "")
		if converged {
			r.markConverged(key)
			continue
		}

		d := ctpDisagreement{effectiveSha: effective, targetSha: target}
		armedNew, enqueueNow := r.armDisagreement(key, d, threshold)
		if !armedNew {
			continue
		}
		if enqueueNow {
			logger.V(4).Info("Enqueuing out-of-sync ChangeTransferPolicy", "ctp", key.String(), "effectiveDrySha", effective, "targetDrySha", target)
			r.enqueue(key)
		}
		r.scheduleRetry(key, d, threshold)
	}
}

// ensureEnqueueStatesLocked lazily creates the state map and starts the sweeper. Caller holds the mutex.
func (r *PromotionStrategyReconciler) ensureEnqueueStatesLocked() {
	if r.enqueueStates != nil {
		return
	}
	r.enqueueStates = make(map[client.ObjectKey]*ctpEnqueueState)
	r.scheduleEnqueueStateCleanup()
}

// scheduleEnqueueStateCleanup schedules a self-rescheduling sweep of stale enqueue state entries.
func (r *PromotionStrategyReconciler) scheduleEnqueueStateCleanup() {
	time.AfterFunc(enqueueStateCleanupInterval, func() {
		r.enqueueStateMutex.Lock()
		cutoff := time.Now().Add(-enqueueStateTTL)
		for key, state := range r.enqueueStates {
			if state.lastSeen.Before(cutoff) {
				delete(r.enqueueStates, key)
			}
		}
		r.enqueueStateMutex.Unlock()
		r.scheduleEnqueueStateCleanup()
	})
}

// markConverged clears the armed disagreement of a converged CTP so its retry chain stops.
func (r *PromotionStrategyReconciler) markConverged(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	defer r.enqueueStateMutex.Unlock()
	r.ensureEnqueueStatesLocked()
	state, ok := r.enqueueStates[key]
	if !ok {
		return
	}
	state.lastSeen = time.Now()
	state.armed = ctpDisagreement{}
}

// armDisagreement records d as the CTP's armed disagreement. It reports whether d was newly armed
// (false when a chain for d is already running) and, if so, whether an immediate enqueue is allowed.
func (r *PromotionStrategyReconciler) armDisagreement(key client.ObjectKey, d ctpDisagreement, threshold time.Duration) (armedNew bool, enqueueNow bool) {
	r.enqueueStateMutex.Lock()
	defer r.enqueueStateMutex.Unlock()
	r.ensureEnqueueStatesLocked()
	now := time.Now()
	state, ok := r.enqueueStates[key]
	if !ok {
		state = &ctpEnqueueState{}
		r.enqueueStates[key] = state
	}
	state.lastSeen = now
	if state.armed == d {
		return false, false
	}
	state.armed = d
	recentlyEnqueued := !state.lastEnqueued.IsZero() && now.Sub(state.lastEnqueued) < threshold
	return true, !recentlyEnqueued
}

// enqueue records the enqueue time and calls EnqueueCTP (outside the mutex).
func (r *PromotionStrategyReconciler) enqueue(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	r.ensureEnqueueStatesLocked()
	state, ok := r.enqueueStates[key]
	if !ok {
		state = &ctpEnqueueState{lastSeen: time.Now()}
		r.enqueueStates[key] = state
	}
	state.lastEnqueued = time.Now()
	r.enqueueStateMutex.Unlock()

	if r.EnqueueCTP != nil {
		r.EnqueueCTP(key.Namespace, key.Name)
	}
}

// scheduleRetry starts a retry chain that re-enqueues the CTP every threshold while d stays armed.
func (r *PromotionStrategyReconciler) scheduleRetry(key client.ObjectKey, d ctpDisagreement, threshold time.Duration) {
	time.AfterFunc(threshold, func() {
		r.enqueueStateMutex.Lock()
		state, ok := r.enqueueStates[key]
		stillArmed := ok && state.armed == d
		r.enqueueStateMutex.Unlock()
		if !stillArmed {
			return
		}
		r.enqueue(key)
		r.scheduleRetry(key, d, threshold)
	})
}
