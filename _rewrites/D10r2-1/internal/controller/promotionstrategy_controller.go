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

// enqueueStateTTL is how long an unseen per-CTP enqueue state entry is kept before the sweep removes it.
const enqueueStateTTL = time.Hour

// enqueueStateSweepInterval is the period of the background sweep of stale per-CTP enqueue state.
const enqueueStateSweepInterval = time.Hour

// maxLastHealthyDryShas bounds status.environments[].lastHealthyDryShas.
const maxLastHealthyDryShas = 10

// ctpDisagreement is the (effective proposed dry SHA, batch target) pair of an out-of-sync CTP.
type ctpDisagreement struct {
	ctpSha string
	target string
}

// ctpEnqueueState is the in-memory nudging state of one ChangeTransferPolicy.
type ctpEnqueueState struct {
	lastEnqueue time.Time
	lastSeen    time.Time
	armed       ctpDisagreement
}

// PromotionStrategyReconciler reconciles a PromotionStrategy object.
type PromotionStrategyReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTMapper  meta.RESTMapper
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP enqueues a CTP reconcile without modifying the CTP. May be nil.
	EnqueueCTP CTPEnqueueFunc

	// enqueueThreshold overrides defaultEnqueueThreshold when > 0.
	enqueueThreshold time.Duration

	// enqueueStateMutex guards enqueueStates.
	enqueueStateMutex sync.Mutex
	// enqueueStates holds the per-CTP enqueue state; created lazily.
	enqueueStates map[client.ObjectKey]*ctpEnqueueState
	// noteBasedHydratorPromotionStrategies remembers PS UIDs that were ever seen with git-note hydrator output.
	noteBasedHydratorPromotionStrategies sync.Map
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

// Reconcile turns a PromotionStrategy into one ChangeTransferPolicy per environment and aggregates their status.
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PromotionStrategy")
	startTime := time.Now()

	var ps promoterv1alpha1.PromotionStrategy
	var previousReady *metav1.Condition
	skipStatusUpdate := false
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation.
	// Don't write status manually.
	defer func() {
		if skipStatusUpdate {
			return
		}
		if rec := recover(); rec != nil {
			logger.Error(nil, "recovered from panic in reconciliation", "panic", rec)
			err = fmt.Errorf("panic in reconciliation: %v", rec)
			result = ctrl.Result{}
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
		// CTPs are removed by garbage collection through their owner references.
		skipStatusUpdate = true
		logger.Info("PromotionStrategy is being deleted, skipping reconciliation")
		return ctrl.Result{}, nil
	}

	// Remove any existing Ready condition. We want to start fresh.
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
		ctp, upsertErr := r.upsertChangeTransferPolicy(ctx, &ps, environment, gateKey)
		if upsertErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create ChangeTransferPolicy for branch %q: %w", environment.Branch, upsertErr)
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
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration for PromotionStrategy %q: %w", ps.Name, err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager registers field indexes and the controller with the Manager.
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	err := mgr.GetFieldIndexer().IndexField(ctx, &promoterv1alpha1.CommitStatus{}, ".spec.sha", func(rawObj client.Object) []string {
		cs, ok := rawObj.(*promoterv1alpha1.CommitStatus)
		if !ok {
			return nil
		}
		return []string{cs.Spec.Sha}
	})
	if err != nil {
		return fmt.Errorf("failed to set field index for .spec.sha: %w", err)
	}

	if err = RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}

	// Orphan cleanup lists ChangeTransferPolicies by their controller owner.
	if err = utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.ChangeTransferPolicy{}); err != nil {
		return fmt.Errorf("PromotionStrategy controller: %w", err)
	}

	// Use Direct methods to read configuration from the API server without cache during setup.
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

// proposedBranchForEnvironment returns the proposed branch of an environment: "<branch>-next", joined
// with the active path when one is set.
func proposedBranchForEnvironment(branch, activePath string) string {
	proposed := branch + "-next"
	if activePath != "" {
		proposed = path.Join(proposed, activePath)
	}
	return proposed
}

// upsertChangeTransferPolicy applies the ChangeTransferPolicy for one environment with Server-Side Apply and
// returns the server's view of it (including its current status).
func (r *PromotionStrategyReconciler) upsertChangeTransferPolicy(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, environment promoterv1alpha1.Environment, gateKey string) (*promoterv1alpha1.ChangeTransferPolicy, error) {
	logger := log.FromContext(ctx)

	ctpName := utils.ChangeTransferPolicyNameForEnvironment(ps.Name, environment.Branch)

	activePath := environment.ActivePath
	if activePath == "" {
		activePath = ps.Spec.ActivePath
	}

	activeCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(environment.ActiveCommitStatuses)+len(ps.Spec.ActiveCommitStatuses))
	for _, cs := range environment.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
	}
	for _, cs := range ps.Spec.ActiveCommitStatuses {
		activeCommitStatuses = append(activeCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(cs.Key))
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
		for _, key := range proposedKeys {
			if key == gateKey {
				gatePresent = true
				break
			}
		}
		if !gatePresent {
			proposedKeys = append(proposedKeys, gateKey)
		}
	}
	proposedCommitStatuses := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(proposedKeys))
	for _, key := range proposedKeys {
		proposedCommitStatuses = append(proposedCommitStatuses, acv1alpha1.CommitStatusSelector().WithKey(key))
	}

	ctpSpec := acv1alpha1.ChangeTransferPolicySpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithProposedBranch(proposedBranchForEnvironment(environment.Branch, activePath)).
		WithActiveBranch(environment.Branch).
		WithActiveCommitStatuses(activeCommitStatuses...).
		WithProposedCommitStatuses(proposedCommitStatuses...)
	if activePath != "" {
		ctpSpec = ctpSpec.WithActivePath(activePath)
	}
	if environment.AutoMerge != nil {
		ctpSpec = ctpSpec.WithAutoMerge(*environment.AutoMerge)
	}
	if ps.Spec.PullRequest != nil {
		prPolicy := acv1alpha1.PullRequestPolicySpec()
		if ps.Spec.PullRequest.Labels != nil {
			prPolicy = prPolicy.WithLabels(acv1alpha1.ScmLabelsSpec().WithExpression(ps.Spec.PullRequest.Labels.Expression))
		}
		ctpSpec = ctpSpec.WithPullRequest(prPolicy)
	}

	ctpLabels := utils.StampInstanceIDLabel(map[string]string{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
		promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(environment.Branch),
	})

	ctpApply := acv1alpha1.ChangeTransferPolicy(ctpName, ps.Namespace).
		WithLabels(ctpLabels).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(promoterv1alpha1.GroupVersion.String()).
			WithKind("PromotionStrategy").
			WithName(ps.Name).
			WithUID(ps.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(ctpSpec)

	ctp := &promoterv1alpha1.ChangeTransferPolicy{}
	ctp.Name = ctpName
	ctp.Namespace = ps.Namespace
	if err := r.Patch(ctx, ctp, utils.ApplyPatch{ApplyConfig: ctpApply}, client.FieldOwner(constants.PromotionStrategyControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, fmt.Errorf("failed to apply ChangeTransferPolicy %q: %w", ctpName, err)
	}

	logger.V(4).Info("Applied ChangeTransferPolicy", "name", ctpName)
	return ctp, nil
}

// cleanupOrphanedChangeTransferPolicies deletes ChangeTransferPolicies controlled by ps that no longer
// correspond to one of its environments.
func (r *PromotionStrategyReconciler) cleanupOrphanedChangeTransferPolicies(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, validCTPs []*promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	validNames := make(map[string]struct{}, len(validCTPs))
	for _, ctp := range validCTPs {
		validNames[ctp.Name] = struct{}{}
	}

	var ctpList promoterv1alpha1.ChangeTransferPolicyList
	err := r.List(ctx, &ctpList,
		client.InNamespace(ps.Namespace),
		client.MatchingFields{utils.ControllerOwnerUIDField: string(ps.GetUID())},
		client.MatchingLabels{promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name)},
	)
	if err != nil {
		return fmt.Errorf("failed to list ChangeTransferPolicies: %w", err)
	}

	for i := range ctpList.Items {
		ctp := &ctpList.Items[i]
		if _, ok := validNames[ctp.Name]; ok {
			continue
		}
		if !metav1.IsControlledBy(ctp, ps) {
			logger.V(4).Info("Skipping ChangeTransferPolicy not controlled by PromotionStrategy", "changeTransferPolicy", ctp.Name)
			continue
		}

		logger.Info("Deleting orphaned ChangeTransferPolicy", "changeTransferPolicy", ctp.Name, "namespace", ctp.Namespace)
		if err := r.Delete(ctx, ctp); err != nil {
			if k8serrors.IsNotFound(err) {
				logger.V(4).Info("ChangeTransferPolicy already deleted", "changeTransferPolicy", ctp.Name)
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

// calculateStatus rebuilds ps.Status.Environments from ctps (aligned with ps.Spec.Environments) and inherits
// a not-ready Ready condition from the CTPs.
func (r *PromotionStrategyReconciler) calculateStatus(ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	previous := make(map[string]promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for _, envStatus := range ps.Status.Environments {
		if _, exists := previous[envStatus.Branch]; !exists {
			previous[envStatus.Branch] = envStatus
		}
	}

	environments := make([]promoterv1alpha1.EnvironmentStatus, len(ps.Spec.Environments))
	for i, environment := range ps.Spec.Environments {
		envStatus := previous[environment.Branch]
		if i < len(ctps) && ctps[i] != nil {
			ctp := ctps[i]
			envStatus.Branch = ctp.Spec.ActiveBranch
			envStatus.Active = ctp.Status.Active
			envStatus.Proposed = ctp.Status.Proposed
			envStatus.PullRequest = ctp.Status.PullRequest
		}
		if len(envStatus.LastHealthyDryShas) > maxLastHealthyDryShas {
			envStatus.LastHealthyDryShas = envStatus.LastHealthyDryShas[:maxLastHealthyDryShas]
		}
		environments[i] = envStatus
	}
	ps.Status.Environments = environments

	nonNilCTPs := make([]*promoterv1alpha1.ChangeTransferPolicy, 0, len(ctps))
	for _, ctp := range ctps {
		if ctp != nil {
			nonNilCTPs = append(nonNilCTPs, ctp)
		}
	}
	utils.InheritNotReadyConditionFromObjects(ps, promoterConditions.ChangeTransferPolicyNotReady, nonNilCTPs...)
}

// effectiveProposedDrySha returns the proposed note dry SHA when present, else the proposed dry SHA.
func effectiveProposedDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if note := ctp.Status.Proposed.Note; note != nil && note.DrySha != "" {
		return note.DrySha
	}
	return ctp.Status.Proposed.Dry.Sha
}

// proposedNoteDrySha returns the proposed note dry SHA, or "" when there is no note.
func proposedNoteDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if note := ctp.Status.Proposed.Note; note != nil {
		return note.DrySha
	}
	return ""
}

// batchTargetDrySha returns the effective proposed dry SHA of the CTP with the newest proposed hydrated
// commit time, among CTPs with a non-empty effective SHA. Ties keep the earliest CTP in slice order.
func batchTargetDrySha(ctps []*promoterv1alpha1.ChangeTransferPolicy) string {
	var target string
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

// getEnqueueThreshold returns the enqueue spacing / retry period.
func (r *PromotionStrategyReconciler) getEnqueueThreshold() time.Duration {
	if r.enqueueThreshold > 0 {
		return r.enqueueThreshold
	}
	return defaultEnqueueThreshold
}

// enqueueOutOfSyncCTPs enqueues CTPs whose view of the hydrator output lags their siblings' (git-note
// pushes produce no SCM webhooks), with per-CTP rate limiting and a retry chain while the lag persists.
// It never blocks on timers.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(ctx context.Context, promotionStrategyUID types.UID, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	logger := log.FromContext(ctx)

	for _, ctp := range ctps {
		if ctp != nil && proposedNoteDrySha(ctp) != "" {
			r.noteBasedHydratorPromotionStrategies.Store(promotionStrategyUID, struct{}{})
			break
		}
	}

	target := batchTargetDrySha(ctps)
	if target == "" {
		return
	}

	_, noteBased := r.noteBasedHydratorPromotionStrategies.Load(promotionStrategyUID)

	for _, ctp := range ctps {
		if ctp == nil {
			continue
		}
		key := client.ObjectKey{Namespace: ctp.Namespace, Name: ctp.Name}
		sha := effectiveProposedDrySha(ctp)
		converged := sha == target && (!noteBased || proposedNoteDrySha(ctp) != "")
		if converged {
			r.markCTPConverged(key)
			continue
		}
		logger.V(4).Info("ChangeTransferPolicy is out of sync with its siblings",
			"changeTransferPolicy", ctp.Name, "effectiveDrySha", sha, "targetDrySha", target)
		r.handleCTPDisagreement(key, ctpDisagreement{ctpSha: sha, target: target})
	}
}

// getOrCreateEnqueueStateLocked returns the state for key, creating the map (and starting the sweep)
// and the entry lazily. Must be called with enqueueStateMutex held.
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

// markCTPConverged refreshes the CTP's last-seen time and disarms its retry chain, if it has state.
func (r *PromotionStrategyReconciler) markCTPConverged(key client.ObjectKey) {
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

// handleCTPDisagreement arms a retry chain for a new disagreement, enqueueing immediately unless the CTP
// was enqueued less than one threshold ago.
func (r *PromotionStrategyReconciler) handleCTPDisagreement(key client.ObjectKey, d ctpDisagreement) {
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
	enqueuedRecently := now.Sub(state.lastEnqueue) < threshold
	r.enqueueStateMutex.Unlock()

	if !enqueuedRecently {
		r.enqueueCTPNow(key)
	}
	r.scheduleRetry(key, d, threshold)
}

// scheduleRetry enqueues the CTP after threshold, and again every threshold, while its armed disagreement
// still equals d.
func (r *PromotionStrategyReconciler) scheduleRetry(key client.ObjectKey, d ctpDisagreement, threshold time.Duration) {
	time.AfterFunc(threshold, func() {
		r.enqueueStateMutex.Lock()
		var state *ctpEnqueueState
		if r.enqueueStates != nil {
			state = r.enqueueStates[key]
		}
		stillArmed := state != nil && state.armed == d
		r.enqueueStateMutex.Unlock()
		if !stillArmed {
			return
		}
		r.enqueueCTPNow(key)
		r.scheduleRetry(key, d, threshold)
	})
}

// enqueueCTPNow records the enqueue time and calls EnqueueCTP (outside the mutex).
func (r *PromotionStrategyReconciler) enqueueCTPNow(key client.ObjectKey) {
	r.enqueueStateMutex.Lock()
	state := r.getOrCreateEnqueueStateLocked(key)
	state.lastEnqueue = time.Now()
	r.enqueueStateMutex.Unlock()

	if r.EnqueueCTP != nil {
		r.EnqueueCTP(key.Namespace, key.Name)
	}
}

// scheduleEnqueueStateSweep starts a self-rescheduling timer that drops state entries not seen for an hour.
func (r *PromotionStrategyReconciler) scheduleEnqueueStateSweep() {
	time.AfterFunc(enqueueStateSweepInterval, func() {
		r.enqueueStateMutex.Lock()
		cutoff := time.Now().Add(-enqueueStateTTL)
		for key, state := range r.enqueueStates {
			if state.lastSeen.Before(cutoff) {
				delete(r.enqueueStates, key)
			}
		}
		r.enqueueStateMutex.Unlock()
		r.scheduleEnqueueStateSweep()
	})
}
