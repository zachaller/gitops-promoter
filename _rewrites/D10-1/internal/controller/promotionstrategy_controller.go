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
	// maxLastHealthyDryShas is the number of LastHealthyDryShas entries kept per environment status.
	maxLastHealthyDryShas = 10
	// enqueueStateTTL is how long an unseen CTP's enqueue state is kept before being swept.
	enqueueStateTTL = time.Hour
	// enqueueStateSweepInterval is the period of the enqueue state sweeper.
	enqueueStateSweepInterval = time.Hour
)

// ctpDisagreement is the pair (CTP effective proposed dry SHA, batch target) for an out-of-sync CTP.
// The zero value means "no armed disagreement".
type ctpDisagreement struct {
	effectiveSha string
	targetSha    string
}

// ctpEnqueueState is the in-memory nudging state for one ChangeTransferPolicy.
type ctpEnqueueState struct {
	lastEnqueued time.Time
	lastSeen     time.Time
	armed        ctpDisagreement
}

// PromotionStrategyReconciler reconciles a PromotionStrategy object
type PromotionStrategyReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTMapper  meta.RESTMapper
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP enqueues a CTP reconcile without modifying the CTP. May be nil (then enqueues are no-ops).
	EnqueueCTP CTPEnqueueFunc

	// enqueueThreshold overrides defaultEnqueueThreshold when > 0.
	enqueueThreshold time.Duration

	// enqueueStateMutex guards enqueueStates.
	enqueueStateMutex sync.Mutex
	// enqueueStates holds per-CTP enqueue state; lazily created.
	enqueueStates map[client.ObjectKey]*ctpEnqueueState
	// noteBasedHydratorPromotionStrategies remembers PS UIDs that were ever seen with git-note hydrator metadata.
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

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling PromotionStrategy")
	startTime := time.Now()

	var ps promoterv1alpha1.PromotionStrategy
	var previousReady *metav1.Condition
	skipStatusUpdate := false
	// This function applies the resource status via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	defer func() {
		if skipStatusUpdate {
			return
		}
		utils.HandleReconciliationResult(ctx, startTime, &ps, r.Client, r.Recorder, constants.PromotionStrategyControllerFieldOwner, &result, &err, &previousReady)
	}()

	if err = r.Get(ctx, req.NamespacedName, &ps, &client.GetOptions{}); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("PromotionStrategy not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", req.Name, err)
	}

	if !ps.DeletionTimestamp.IsZero() {
		// CTPs are garbage collected through their owner reference; nothing to do and no status to write.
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

// SetupWithManager sets up the controller with the Manager.
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// The ChangeTransferPolicy controller lists CommitStatuses by SHA with this index.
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

// upsertChangeTransferPolicy applies the ChangeTransferPolicy for one environment via Server-Side Apply
// and returns the server's view of the object (including its current status).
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

	activeKeys := make([]string, 0, len(environment.ActiveCommitStatuses)+len(ps.Spec.ActiveCommitStatuses))
	for _, cs := range environment.ActiveCommitStatuses {
		activeKeys = append(activeKeys, cs.Key)
	}
	for _, cs := range ps.Spec.ActiveCommitStatuses {
		activeKeys = append(activeKeys, cs.Key)
	}
	if len(activeKeys) > 0 {
		spec = spec.WithActiveCommitStatuses(commitStatusSelectorsToApply(activeKeys)...)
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
	if len(proposedKeys) > 0 {
		spec = spec.WithProposedCommitStatuses(commitStatusSelectorsToApply(proposedKeys)...)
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

	labels := utils.StampInstanceIDLabel(map[string]string{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
		promoterv1alpha1.EnvironmentLabel:       utils.KubeSafeLabel(environment.Branch),
	})

	kind := reflect.TypeFor[promoterv1alpha1.PromotionStrategy]().Name()
	gvk := promoterv1alpha1.GroupVersion.WithKind(kind)

	ctpApply := acv1alpha1.ChangeTransferPolicy(ctpName, ps.Namespace).
		WithLabels(labels).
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

// commitStatusSelectorsToApply converts commit status keys into apply configurations.
func commitStatusSelectorsToApply(keys []string) []*acv1alpha1.CommitStatusSelectorApplyConfiguration {
	out := make([]*acv1alpha1.CommitStatusSelectorApplyConfiguration, 0, len(keys))
	for _, key := range keys {
		out = append(out, acv1alpha1.CommitStatusSelector().WithKey(key))
	}
	return out
}

// cleanupOrphanedChangeTransferPolicies deletes ChangeTransferPolicies controlled by the PromotionStrategy
// that no longer correspond to one of its environments.
func (r *PromotionStrategyReconciler) cleanupOrphanedChangeTransferPolicies(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy, validCTPs []*promoterv1alpha1.ChangeTransferPolicy) error {
	logger := log.FromContext(ctx)

	var ctpList promoterv1alpha1.ChangeTransferPolicyList
	if err := r.List(ctx, &ctpList, client.InNamespace(ps.Namespace), client.MatchingLabels{
		promoterv1alpha1.PromotionStrategyLabel: utils.KubeSafeLabel(ps.Name),
	}); err != nil {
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

		r.Recorder.Eventf(ps, nil, "Normal", constants.OrphanedChangeTransferPolicyDeletedReason, "CleaningOrphanedResources",
			constants.OrphanedChangeTransferPolicyDeletedMessage, ctp.Name)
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

	nonNilCTPs := make([]*promoterv1alpha1.ChangeTransferPolicy, 0, len(ctps))
	for _, ctp := range ctps {
		if ctp != nil {
			nonNilCTPs = append(nonNilCTPs, ctp)
		}
	}
	utils.InheritNotReadyConditionFromObjects(ps, promoterConditions.ChangeTransferPolicyNotReady, nonNilCTPs...)
}

// proposedNoteDrySha returns the CTP's proposed git-note dry SHA, or "" when there is none.
func proposedNoteDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if ctp.Status.Proposed.Note == nil {
		return ""
	}
	return ctp.Status.Proposed.Note.DrySha
}

// effectiveProposedDrySha returns the proposed note dry SHA when present, else the proposed dry SHA.
func effectiveProposedDrySha(ctp *promoterv1alpha1.ChangeTransferPolicy) string {
	if noteSha := proposedNoteDrySha(ctp); noteSha != "" {
		return noteSha
	}
	return ctp.Status.Proposed.Dry.Sha
}

// batchTargetDrySha returns the effective proposed dry SHA of the CTP with the newest proposed hydrated
// commit time, among CTPs with a non-empty effective SHA. Ties keep the earliest CTP in slice order.
func batchTargetDrySha(ctps []*promoterv1alpha1.ChangeTransferPolicy) string {
	target := ""
	var newest *promoterv1alpha1.ChangeTransferPolicy
	for _, ctp := range ctps {
		if ctp == nil {
			continue
		}
		sha := effectiveProposedDrySha(ctp)
		if sha == "" {
			continue
		}
		if newest == nil || ctp.Status.Proposed.Hydrated.CommitTime.After(newest.Status.Proposed.Hydrated.CommitTime.Time) {
			newest = ctp
			target = sha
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

// enqueueOutOfSyncCTPs nudges ChangeTransferPolicies whose view of the hydrator output lags behind their
// siblings'. SCMs do not send webhooks for git-note pushes, so a CTP can miss a new note that a sibling saw.
// It never blocks on timers.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(ctx context.Context, promotionStrategyUID types.UID, ctps []*promoterv1alpha1.ChangeTransferPolicy) {
	logger := log.FromContext(ctx)

	for _, ctp := range ctps {
		if ctp != nil && proposedNoteDrySha(ctp) != "" {
			r.noteBasedHydratorPromotionStrategies.Store(promotionStrategyUID, struct{}{})
			break
		}
	}
	_, noteBased := r.noteBasedHydratorPromotionStrategies.Load(promotionStrategyUID)

	target := batchTargetDrySha(ctps)
	if target == "" {
		return
	}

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
		logger.V(4).Info("ChangeTransferPolicy proposed dry SHA lags behind its siblings",
			"changeTransferPolicy", ctp.Name, "effectiveDrySha", effective, "targetDrySha", target)
		r.handleDisagreement(key, ctpDisagreement{effectiveSha: effective, targetSha: target})
	}
}

// getOrCreateEnqueueStateLocked returns the state for key, creating the map and state lazily.
// The caller MUST hold enqueueStateMutex.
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

// scheduleEnqueueStateSweep starts a self-rescheduling timer that removes stale enqueue state.
func (r *PromotionStrategyReconciler) scheduleEnqueueStateSweep() {
	time.AfterFunc(enqueueStateSweepInterval, func() {
		r.enqueueStateMutex.Lock()
		now := time.Now()
		for key, state := range r.enqueueStates {
			if now.Sub(state.lastSeen) > enqueueStateTTL {
				delete(r.enqueueStates, key)
			}
		}
		r.enqueueStateMutex.Unlock()
		r.scheduleEnqueueStateSweep()
	})
}

// markConverged clears the armed disagreement of a CTP so its retry chain stops at the next tick.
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

// handleDisagreement arms a new disagreement for an out-of-sync CTP: enqueues it now unless it was
// enqueued less than one threshold ago, and starts a retry chain.
func (r *PromotionStrategyReconciler) handleDisagreement(key client.ObjectKey, d ctpDisagreement) {
	threshold := r.getEnqueueThreshold()

	r.enqueueStateMutex.Lock()
	state := r.getOrCreateEnqueueStateLocked(key)
	now := time.Now()
	state.lastSeen = now
	if state.armed == d {
		// A retry chain for this exact disagreement is already running.
		r.enqueueStateMutex.Unlock()
		return
	}
	state.armed = d
	enqueueNow := state.lastEnqueued.IsZero() || now.Sub(state.lastEnqueued) >= threshold
	if enqueueNow {
		state.lastEnqueued = now
	}
	r.enqueueStateMutex.Unlock()

	if enqueueNow {
		r.callEnqueueCTP(key)
	}
	r.scheduleRetry(key, d, threshold)
}

// scheduleRetry schedules one retry tick for the disagreement; each tick re-arms the next one while the
// disagreement is still the armed one.
func (r *PromotionStrategyReconciler) scheduleRetry(key client.ObjectKey, d ctpDisagreement, threshold time.Duration) {
	time.AfterFunc(threshold, func() {
		r.enqueueStateMutex.Lock()
		var stillArmed bool
		if r.enqueueStates != nil {
			if state, ok := r.enqueueStates[key]; ok && state.armed == d {
				stillArmed = true
				state.lastEnqueued = time.Now()
			}
		}
		r.enqueueStateMutex.Unlock()
		if !stillArmed {
			return
		}
		r.callEnqueueCTP(key)
		r.scheduleRetry(key, d, threshold)
	})
}

// callEnqueueCTP calls EnqueueCTP if it is set. The enqueue time MUST already be recorded and the state
// mutex MUST NOT be held.
func (r *PromotionStrategyReconciler) callEnqueueCTP(key client.ObjectKey) {
	if r.EnqueueCTP != nil {
		r.EnqueueCTP(key.Namespace, key.Name)
	}
}
