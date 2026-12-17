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
	"net/url"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	acmetav1 "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	acv1alpha1 "github.com/argoproj-labs/gitops-promoter/applyconfiguration/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	promoterConditions "github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// DAGURLTemplateData is the data passed to DependentsSuccessfulCommitStatus.spec.url.template.
type DAGURLTemplateData struct {
	DependentsSuccessfulCommitStatus promoterv1alpha1.DependentsSuccessfulCommitStatus
	PromotionStrategy                *promoterv1alpha1.PromotionStrategy
	Environment                      string
	// DependsOnQuery is DependsOn encoded as repeated env= query parameters
	// (e.g. "env=e2e&env=perf"), ready to append after "?". Empty when DependsOn is empty.
	DependsOnQuery string
	// DependsOn is the current environment's immediate upstream branches (one edge away)
	// from the resolved dependency graph.
	DependsOn []string
}

// buildDependsOnQuery returns "env=<QueryEscape(b1)>&env=<QueryEscape(b2)>..." or "" for nil/empty.
func buildDependsOnQuery(dependsOn []string) string {
	if len(dependsOn) == 0 {
		return ""
	}
	parts := make([]string, 0, len(dependsOn))
	for _, b := range dependsOn {
		parts = append(parts, "env="+url.QueryEscape(b))
	}
	return strings.Join(parts, "&")
}

// DependentsSuccessfulCommitStatusReconciler reconciles a DependentsSuccessfulCommitStatus object.
type DependentsSuccessfulCommitStatusReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=dependentssuccessfulcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=dependentssuccessfulcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=dependentssuccessfulcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates the promotion-ordering gate for every environment of the referenced
// PromotionStrategy and writes one child CommitStatus per environment.
func (r *DependentsSuccessfulCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling DependentsSuccessfulCommitStatus")
	startTime := time.Now()

	var dcs promoterv1alpha1.DependentsSuccessfulCommitStatus
	// Status is applied via Server-Side Apply by the deferred handler. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &dcs, r.Client, r.Recorder, constants.DependentsSuccessfulCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	if err = r.Get(ctx, req.NamespacedName, &dcs); err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("DependentsSuccessfulCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get DependentsSuccessfulCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&dcs)

	if err := ensureControllerInstanceIDStable(ctx, r.SettingsMgr); err != nil {
		return ctrl.Result{}, err
	}

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: dcs.Namespace, Name: dcs.Spec.PromotionStrategyRef.Name}
	if err := r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", dcs.Spec.PromotionStrategyRef.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", dcs.Spec.PromotionStrategyRef.Name, err)
	}

	if err := r.updateDependentsSuccessfulCommitStatus(ctx, &dcs, &ps); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update DAG commit statuses: %w", err)
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration for DependentsSuccessfulCommitStatus %q: %w", dcs.Name, err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DependentsSuccessfulCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// CleanupOrphanedCommitStatuses lists CommitStatuses by their controller owner.
	if err := utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{}); err != nil {
		return fmt.Errorf("DependentsSuccessfulCommitStatus controller: %w", err)
	}

	// The cache is not started during SetupWithManager, so use the Direct (non-cached) readers.
	rateLimiter, err := settings.GetRateLimiterDirect[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration, ctrl.Request](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get DependentsSuccessfulCommitStatus rate limiter: %w", err)
	}

	maxConcurrentReconciles, err := settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return fmt.Errorf("failed to get DependentsSuccessfulCommitStatus max concurrent reconciles: %w", err)
	}

	err = ctrl.NewControllerManagedBy(mgr).
		For(&promoterv1alpha1.DependentsSuccessfulCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.DependentsSuccessfulCommitStatusList](r.Client),
			builder.WithPredicates(dependentsSuccessfulCommitStatusPromotionStrategyPredicate())).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Named("dependentssuccessfulcommitstatus").
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// dependentsSuccessfulCommitStatusPromotionStrategyPredicate limits the PromotionStrategy watch to
// updates this gate can act on: spec changes (generation), and changes to the environments'
// active/proposed branch state. Pull request state, health history and conditions are ignored.
// Creates, deletes and generic events pass unchanged.
func dependentsSuccessfulCommitStatusPromotionStrategyPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPS, okOld := e.ObjectOld.(*promoterv1alpha1.PromotionStrategy)
			newPS, okNew := e.ObjectNew.(*promoterv1alpha1.PromotionStrategy)
			if !okOld || !okNew || oldPS.Generation != newPS.Generation {
				return true
			}
			oldEnvs, newEnvs := oldPS.Status.Environments, newPS.Status.Environments
			if len(oldEnvs) != len(newEnvs) {
				return true
			}
			oldByBranch := make(map[string]promoterv1alpha1.EnvironmentStatus, len(oldEnvs))
			for _, env := range oldEnvs {
				oldByBranch[env.Branch] = env
			}
			for _, env := range newEnvs {
				oldEnv, ok := oldByBranch[env.Branch]
				if !ok {
					return true
				}
				if !equality.Semantic.DeepEqual(oldEnv.Active, env.Active) ||
					!equality.Semantic.DeepEqual(oldEnv.Proposed, env.Proposed) {
					return true
				}
			}
			return false
		},
	}
}

// updateDependentsSuccessfulCommitStatus resolves the dependency graph, evaluates every environment,
// writes the child CommitStatuses and status.environments, and cleans up orphans.
func (r *DependentsSuccessfulCommitStatusReconciler) updateDependentsSuccessfulCommitStatus(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
) error {
	logger := log.FromContext(ctx)

	envs, err := resolveDependentEnvironments(ps)
	if err != nil {
		return err
	}
	g, err := buildDAG(envs)
	if err != nil {
		return fmt.Errorf("failed to build dependency graph: %w", err)
	}
	if err := g.validateDAG(); err != nil {
		return fmt.Errorf("invalid dependency graph: %w", err)
	}

	statusByBranch := make(map[string]promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for _, env := range ps.Status.Environments {
		statusByBranch[env.Branch] = env
	}

	dcs.Status.Environments = make([]promoterv1alpha1.DependentsSuccessfulCommitStatusEnvironmentStatus, 0, len(g.branches))
	validCommitStatuses := make([]*promoterv1alpha1.CommitStatus, 0, len(g.branches))

	for _, branch := range g.branches {
		env := statusByBranch[branch]

		snapshots, isPending, reason := evaluateUpstreams(g, branch, getEffectiveHydratedDrySha(env), env.Active.Dry.CommitTime, statusByBranch)
		entry := promoterv1alpha1.DependentsSuccessfulCommitStatusEnvironmentStatus{
			Branch:               branch,
			ActiveCommitStatuses: env.Active.CommitStatuses,
			Upstreams:            snapshots,
		}

		if env.Active.Dry.Sha == env.Proposed.Dry.Sha {
			// No proposed change: keep the last child report as-is.
			var existing promoterv1alpha1.CommitStatus
			key := client.ObjectKey{Namespace: dcs.Namespace, Name: utils.CommitStatusResourceName(ctx, dcs, branch)}
			if err := r.Get(ctx, key, &existing); err != nil {
				if !k8serrors.IsNotFound(err) {
					return fmt.Errorf("failed to get existing DAG CommitStatus for branch %q: %w", branch, err)
				}
				logger.V(4).Info("No proposed change and no existing DAG CommitStatus", "branch", branch)
			} else {
				validCommitStatuses = append(validCommitStatuses, &existing)
				entry.GateEnvironmentCommitStatus = utils.GateEnvironmentCommitStatusFromCommitStatus(&existing)
			}
			dcs.Status.Environments = append(dcs.Status.Environments, entry)
			continue
		}

		phase := promoterv1alpha1.CommitPhaseSuccess
		if isPending {
			phase = promoterv1alpha1.CommitPhasePending
		}

		cs, gate, err := r.createOrUpdateDependentsSuccessfulCommitStatus(ctx, dcs, ps, g, branch, env.Proposed.Hydrated.Sha, phase, reason)
		if err != nil {
			return fmt.Errorf("failed to set DAG commit status for branch %q: %w", branch, err)
		}
		entry.GateEnvironmentCommitStatus = gate
		validCommitStatuses = append(validCommitStatuses, cs)
		dcs.Status.Environments = append(dcs.Status.Environments, entry)
	}

	if err := utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, dcs, validCommitStatuses); err != nil {
		return fmt.Errorf("failed to cleanup orphaned CommitStatus resources: %w", err)
	}

	if err := r.cleanupLegacyPreviousEnvironmentCommitStatuses(ctx, dcs, ps); err != nil {
		return fmt.Errorf("failed to cleanup legacy previous-environment CommitStatus resources: %w", err)
	}

	utils.InheritNotReadyConditionFromObjects(dcs, promoterConditions.CommitStatusesNotReady, validCommitStatuses...)

	return nil
}

// createOrUpdateDependentsSuccessfulCommitStatus applies the child CommitStatus for one environment
// via Server-Side Apply and returns it together with the gate report written to its spec.
func (r *DependentsSuccessfulCommitStatusReconciler) createOrUpdateDependentsSuccessfulCommitStatus(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	g *dag,
	branch string,
	sha string,
	phase promoterv1alpha1.CommitStatusPhase,
	reason string,
) (*promoterv1alpha1.CommitStatus, promoterv1alpha1.GateEnvironmentCommitStatus, error) {
	name := utils.CommitStatusResourceName(ctx, dcs, branch)
	description := utils.GateEnvironmentCommitStatusDescription(branch, phase, reason)

	spec := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithSha(sha).
		WithName(dcs.Spec.Key).
		WithDescription(description).
		WithPhase(phase)
	if dcs.Spec.PublishTo != nil {
		spec = spec.WithPublishTo(*dcs.Spec.PublishTo)
	}

	renderedURL := ""
	if dcs.Spec.URL.Template != "" {
		dependsOn := g.dependsOn[branch]
		data := DAGURLTemplateData{
			DependentsSuccessfulCommitStatus: *dcs,
			PromotionStrategy:                ps,
			Environment:                      branch,
			DependsOnQuery:                   buildDependsOnQuery(dependsOn),
			DependsOn:                        dependsOn,
		}
		rendered, err := utils.RenderStringTemplate(dcs.Spec.URL.Template, data, dcs.Spec.URL.Options...)
		if err != nil {
			return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to render URL template: %w", err)
		}
		parsedURL, err := url.Parse(rendered)
		if err != nil {
			return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to parse URL: %w", err)
		}
		if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
			return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("URL scheme is not http or https: %s", parsedURL.Scheme)
		}
		renderedURL = rendered
		spec = spec.WithUrl(renderedURL)
	}

	gvk := promoterv1alpha1.GroupVersion.WithKind("DependentsSuccessfulCommitStatus")
	csApply := acv1alpha1.CommitStatus(name, dcs.Namespace).
		WithLabels(utils.CommitStatusStandardLabels(dcs, branch, dcs.Spec.Key)).
		WithOwnerReferences(acmetav1.OwnerReference().
			WithAPIVersion(gvk.GroupVersion().String()).
			WithKind(gvk.Kind).
			WithName(dcs.Name).
			WithUID(dcs.UID).
			WithController(true).
			WithBlockOwnerDeletion(true)).
		WithSpec(spec)

	previousPhase := ""
	var existing promoterv1alpha1.CommitStatus
	if err := r.Get(ctx, client.ObjectKey{Namespace: dcs.Namespace, Name: name}, &existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to get existing DAG CommitStatus %q: %w", name, err)
		}
	} else {
		previousPhase = string(existing.Spec.Phase)
	}

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = dcs.Namespace
	if err := r.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: csApply}, client.FieldOwner(constants.DependentsSuccessfulCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to apply DAG CommitStatus: %w", err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, dcs, dcs.Spec.Key, branch, previousPhase, string(phase))

	return cs, promoterv1alpha1.GateEnvironmentCommitStatus{
		Phase:       phase,
		Description: description,
		Url:         renderedURL,
		ReportedSha: sha,
	}, nil
}

// cleanupLegacyPreviousEnvironmentCommitStatuses deletes CommitStatuses written by the former linear
// previous-environment gate (PromotionStrategy <= 0.37), which are not owned by this resource.
//
// TODO(v1.0): Remove together with LegacyPreviousEnvironmentCommitStatusKey.
func (r *DependentsSuccessfulCommitStatusReconciler) cleanupLegacyPreviousEnvironmentCommitStatuses(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
) error {
	logger := log.FromContext(ctx)
	for i, env := range ps.Spec.Environments {
		if i < 1 {
			continue
		}
		name := utils.KubeSafeUniqueName(promoterv1alpha1.PreviousEnvProposedCommitPrefixNameLabel +
			utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, env.Branch)))

		var cs promoterv1alpha1.CommitStatus
		if err := r.Get(ctx, client.ObjectKey{Namespace: dcs.Namespace, Name: name}, &cs); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get legacy previous-environment CommitStatus %q: %w", name, err)
		}
		if cs.Labels[promoterv1alpha1.CommitStatusLabel] != promoterv1alpha1.LegacyPreviousEnvironmentCommitStatusKey {
			continue
		}
		if err := r.Delete(ctx, &cs); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete legacy previous-environment CommitStatus %q: %w", name, err)
		}
		logger.Info("Deleted legacy previous-environment CommitStatus", "commitStatusName", name)
		r.Recorder.Eventf(dcs, nil, "Normal", constants.OrphanedCommitStatusDeletedReason, "CleaningOrphanedResources", constants.OrphanedCommitStatusDeletedMessage, name)
	}
	return nil
}

// resolveDependentEnvironments derives the effective graph from the PromotionStrategy: the explicit
// dependsOn graph when any environment declares dependsOn, otherwise a linear chain in list order.
func resolveDependentEnvironments(ps *promoterv1alpha1.PromotionStrategy) ([]promoterv1alpha1.DependentEnvironment, error) {
	if len(ps.Spec.Environments) == 0 {
		return nil, fmt.Errorf("PromotionStrategy %q has no environments to build a dependency graph from", ps.Name)
	}

	explicit := false
	for _, env := range ps.Spec.Environments {
		if len(env.DependsOn) > 0 {
			explicit = true
			break
		}
	}

	out := make([]promoterv1alpha1.DependentEnvironment, 0, len(ps.Spec.Environments))
	for i, env := range ps.Spec.Environments {
		de := promoterv1alpha1.DependentEnvironment{Branch: env.Branch}
		if explicit {
			de.DependsOn = slices.Clone(env.DependsOn)
		} else if i > 0 {
			de.DependsOn = []string{ps.Spec.Environments[i-1].Branch}
		}
		out = append(out, de)
	}
	return out, nil
}

// dag is the in-memory dependency graph.
type dag struct {
	// dependsOn maps a branch to the upstream branches it directly depends on (the DependsOn slice
	// from the input, unchanged; nil for a root).
	dependsOn map[string][]string
	// branches lists every branch in input order.
	branches []string
}

// buildDAG constructs a dag; rejects duplicate branches.
func buildDAG(environments []promoterv1alpha1.DependentEnvironment) (*dag, error) {
	g := &dag{
		dependsOn: make(map[string][]string, len(environments)),
		branches:  make([]string, 0, len(environments)),
	}
	for _, env := range environments {
		if _, seen := g.dependsOn[env.Branch]; seen {
			return nil, fmt.Errorf("duplicate branch %q in environments", env.Branch)
		}
		g.dependsOn[env.Branch] = env.DependsOn
		g.branches = append(g.branches, env.Branch)
	}
	return g, nil
}

// validateDAG rejects unknown upstream references and cycles.
func (g *dag) validateDAG() error {
	for _, b := range g.branches {
		for _, up := range g.dependsOn[b] {
			if _, ok := g.dependsOn[up]; !ok {
				return fmt.Errorf("branch %q depends on unknown branch %q", b, up)
			}
		}
	}

	// Kahn's algorithm: in-degree counts the number of upstreams of each branch.
	inDegree := make(map[string]int, len(g.branches))
	downstreams := make(map[string][]string, len(g.branches))
	for _, b := range g.branches {
		inDegree[b] = len(g.dependsOn[b])
		for _, up := range g.dependsOn[b] {
			downstreams[up] = append(downstreams[up], b)
		}
	}
	queue := make([]string, 0, len(g.branches))
	for _, b := range g.branches {
		if inDegree[b] == 0 {
			queue = append(queue, b)
		}
	}
	visited := 0
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		visited++
		for _, d := range downstreams[n] {
			inDegree[d]--
			if inDegree[d] == 0 {
				queue = append(queue, d)
			}
		}
	}
	if visited != len(g.branches) {
		return errors.New("environments contain a dependency cycle")
	}
	return nil
}

// collectAncestorBranches returns the transitive upstream closure of branch in topological order
// (depth-first post-order starting from each direct upstream in declared order).
func collectAncestorBranches(g *dag, branch string) []string {
	result := make([]string, 0)
	visited := map[string]bool{branch: true}
	var visit func(n string)
	visit = func(n string) {
		if visited[n] {
			return
		}
		visited[n] = true
		for _, up := range g.dependsOn[n] {
			visit(up)
		}
		result = append(result, n)
	}
	for _, up := range g.dependsOn[branch] {
		visit(up)
	}
	return result
}

// buildUpstreamSnapshots evaluates every transitive upstream of branch once.
func buildUpstreamSnapshots(
	g *dag,
	branch string,
	targetDrySha string,
	commitTime metav1.Time,
	statusByBranch map[string]promoterv1alpha1.EnvironmentStatus,
) []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus {
	ancestors := collectAncestorBranches(g, branch)
	snapshots := make([]promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, 0, len(ancestors))
	for _, a := range ancestors {
		pending, reason := isUpstreamPending(g, a, targetDrySha, commitTime, statusByBranch)
		snapshots = append(snapshots, promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus{
			Branch:    a,
			Satisfied: !pending,
			Reason:    reason,
		})
	}
	return snapshots
}

// evaluateUpstreams = buildUpstreamSnapshots + upstreamsPending(snapshots, g.dependsOn[branch]).
func evaluateUpstreams(
	g *dag,
	branch string,
	targetDrySha string,
	commitTime metav1.Time,
	statusByBranch map[string]promoterv1alpha1.EnvironmentStatus,
) ([]promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, bool, string) {
	snapshots := buildUpstreamSnapshots(g, branch, targetDrySha, commitTime, statusByBranch)
	isPending, reason := upstreamsPending(snapshots, g.dependsOn[branch])
	return snapshots, isPending, reason
}

// upstreamsPending reports pending iff any DIRECT upstream snapshot is unsatisfied.
func upstreamsPending(snapshots []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, directDependsOn []string) (isPending bool, reason string) {
	byBranch := make(map[string]promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, len(snapshots))
	for _, s := range snapshots {
		byBranch[s.Branch] = s
	}
	for _, up := range directDependsOn {
		s, ok := byBranch[up]
		if !ok {
			return true, ""
		}
		if !s.Satisfied {
			return true, s.Reason
		}
	}
	return false, ""
}

// isUpstreamPending checks one upstream against targetDrySha.
func isUpstreamPending(g *dag, branch, targetDrySha string, currentActiveCommitTime metav1.Time, statusByBranch map[string]promoterv1alpha1.EnvironmentStatus) (isPending bool, reason string) {
	status, ok := statusByBranch[branch]
	if !ok {
		return true, fmt.Sprintf("Waiting for %q environment status to be reported", branch)
	}

	hydratedDrySha := getEffectiveHydratedDrySha(status)
	if hydratedDrySha != targetDrySha {
		return true, hydratorPendingReason(branch, targetDrySha, hydratedDrySha)
	}

	if status.Active.Dry.Sha == targetDrySha {
		// The upstream has merged the target dry SHA.
		if status.Active.Dry.CommitTime.Before(&currentActiveCommitTime) {
			return true, "Previous environment's commit is older than current environment's commit"
		}
		return checkCommitStatusesPassing(status.Active.CommitStatuses, status.Branch)
	}

	// Not merged. A clean no-op means the hydrator processed the target without producing a new
	// hydrated commit and nothing else is pending for the upstream.
	noOp := hydratedDrySha != status.Proposed.Dry.Sha
	hasPending := status.Active.Dry.Sha != status.Proposed.Dry.Sha
	if !noOp || hasPending {
		return true, fmt.Sprintf("Waiting for %q to be promoted", branch)
	}

	if pending, reason := checkCommitStatusesPassing(status.Active.CommitStatuses, status.Branch); pending {
		return true, reason
	}

	for _, up := range g.dependsOn[branch] {
		if pending, reason := isUpstreamPending(g, up, targetDrySha, currentActiveCommitTime, statusByBranch); pending {
			return true, reason
		}
	}
	return false, ""
}

// hydratorPendingReason formats the "waiting for hydrator" reason.
func hydratorPendingReason(branch, targetDrySha, currentHydratedDrySha string) string {
	current := "none"
	if currentHydratedDrySha != "" {
		current = utils.TruncateString(currentHydratedDrySha, 7)
	}
	return fmt.Sprintf("Waiting for hydrator on %q to process dry %s (currently %s)", branch, utils.TruncateString(targetDrySha, 7), current)
}

// checkCommitStatusesPassing reports whether all active commit statuses are success.
func checkCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, branch string) (isPending bool, reason string) {
	if utils.AreCommitStatusesPassing(commitStatuses) {
		return false, ""
	}
	envDesc := "previous environment's"
	if branch != "" {
		envDesc = fmt.Sprintf("%q environment's", branch)
	}
	if len(commitStatuses) == 1 {
		return true, fmt.Sprintf("Waiting for %s %q commit status to be successful", envDesc, commitStatuses[0].Key)
	}
	return true, fmt.Sprintf("Waiting for %s commit statuses to be successful", envDesc)
}

// getNoteDrySha returns note.DrySha, or "" for a nil note.
func getNoteDrySha(note *promoterv1alpha1.HydratorMetadata) string {
	if note == nil {
		return ""
	}
	return note.DrySha
}

// getEffectiveHydratedDrySha returns the dry SHA the environment's hydrator has processed:
// Proposed.Note.DrySha when non-empty, else Proposed.Dry.Sha.
func getEffectiveHydratedDrySha(envStatus promoterv1alpha1.EnvironmentStatus) string {
	if noteDrySha := getNoteDrySha(envStatus.Proposed.Note); noteDrySha != "" {
		return noteDrySha
	}
	return envStatus.Proposed.Dry.Sha
}
