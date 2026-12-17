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

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch

// Reconcile evaluates, for every environment of the referenced PromotionStrategy, whether all upstream
// environments have promoted the same dry SHA and are healthy, and reports it as a CommitStatus.
//
//nolint:dupl // Gate controllers share the same reconciliation skeleton by design.
func (r *DependentsSuccessfulCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconciling DependentsSuccessfulCommitStatus")
	startTime := time.Now()

	var dcs promoterv1alpha1.DependentsSuccessfulCommitStatus
	// Status is applied via Server-Side Apply at the end of the reconciliation. Don't write status manually.
	var previousReady *metav1.Condition
	defer utils.HandleReconciliationResult(ctx, startTime, &dcs, r.Client, r.Recorder, constants.DependentsSuccessfulCommitStatusControllerFieldOwner, &result, &err, &previousReady)

	err = r.Get(ctx, req.NamespacedName, &dcs, &client.GetOptions{})
	if err != nil {
		if k8serrors.IsNotFound(err) {
			logger.Info("DependentsSuccessfulCommitStatus not found")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get DependentsSuccessfulCommitStatus %q: %w", req.Name, err)
	}

	previousReady = utils.RemoveReadyCondition(&dcs)

	var ps promoterv1alpha1.PromotionStrategy
	psKey := client.ObjectKey{Namespace: dcs.Namespace, Name: dcs.Spec.PromotionStrategyRef.Name}
	if err = r.Get(ctx, psKey, &ps); err != nil {
		if k8serrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("referenced PromotionStrategy %q not found: %w", dcs.Spec.PromotionStrategyRef.Name, err)
		}
		return ctrl.Result{}, fmt.Errorf("failed to get PromotionStrategy %q: %w", dcs.Spec.PromotionStrategyRef.Name, err)
	}

	if err = r.updateDependentsSuccessfulCommitStatus(ctx, &dcs, &ps); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update DAG commit statuses: %w", err)
	}

	requeueDuration, err := settings.GetRequeueDuration[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration](ctx, r.SettingsMgr)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get requeue duration: %w", err)
	}

	return ctrl.Result{RequeueAfter: requeueDuration}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DependentsSuccessfulCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Use Direct methods: the cache is not started during SetupWithManager.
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
		Watches(&promoterv1alpha1.PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.DependentsSuccessfulCommitStatusList](r.Client)).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles, RateLimiter: rateLimiter}).
		Named("dependentssuccessfulcommitstatus").
		Complete(r)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// updateDependentsSuccessfulCommitStatus evaluates every environment of the dependency graph, writes the
// per-environment CommitStatus children and fills dcs.Status.Environments in memory.
func (r *DependentsSuccessfulCommitStatusReconciler) updateDependentsSuccessfulCommitStatus(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
) error {
	logger := log.FromContext(ctx)

	envs, err := resolveDependentEnvironments(ps)
	if err != nil {
		return fmt.Errorf("failed to build dependency graph: %w", err)
	}
	g, err := buildDAG(envs)
	if err != nil {
		return fmt.Errorf("failed to build dependency graph: %w", err)
	}
	if err = g.validateDAG(); err != nil {
		return fmt.Errorf("invalid dependency graph: %w", err)
	}

	statusByBranch := make(map[string]promoterv1alpha1.EnvironmentStatus, len(ps.Status.Environments))
	for _, envStatus := range ps.Status.Environments {
		statusByBranch[envStatus.Branch] = envStatus
	}

	dcs.Status.Environments = []promoterv1alpha1.DependentsSuccessfulCommitStatusEnvironmentStatus{}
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
			// No proposed change: keep the last report, if any, without re-evaluating the gate.
			existing := &promoterv1alpha1.CommitStatus{}
			key := client.ObjectKey{Namespace: dcs.Namespace, Name: utils.CommitStatusResourceName(ctx, dcs, branch)}
			if err := r.Get(ctx, key, existing); err != nil {
				if !k8serrors.IsNotFound(err) {
					return fmt.Errorf("failed to get CommitStatus %q: %w", key.Name, err)
				}
			} else {
				validCommitStatuses = append(validCommitStatuses, existing)
				entry.GateEnvironmentCommitStatus = utils.GateEnvironmentCommitStatusFromCommitStatus(existing)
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
			return fmt.Errorf("failed to create or update CommitStatus for environment %q: %w", branch, err)
		}
		entry.GateEnvironmentCommitStatus = gate
		validCommitStatuses = append(validCommitStatuses, cs)
		dcs.Status.Environments = append(dcs.Status.Environments, entry)

		logger.V(4).Info("Evaluated dependents successful gate", "branch", branch, "phase", phase, "reason", reason)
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

// createOrUpdateDependentsSuccessfulCommitStatus applies the child CommitStatus for branch via Server-Side Apply
// and returns it together with the gate report written to its spec.
func (r *DependentsSuccessfulCommitStatusReconciler) createOrUpdateDependentsSuccessfulCommitStatus(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
	g *dag,
	branch string,
	sha string,
	phase promoterv1alpha1.CommitStatusPhase,
	pendingReason string,
) (*promoterv1alpha1.CommitStatus, promoterv1alpha1.GateEnvironmentCommitStatus, error) {
	logger := log.FromContext(ctx)
	name := utils.CommitStatusResourceName(ctx, dcs, branch)
	description := utils.GateEnvironmentCommitStatusDescription(branch, phase, pendingReason)

	specApply := acv1alpha1.CommitStatusSpec().
		WithRepositoryReference(acv1alpha1.ObjectReference().WithName(ps.Spec.RepositoryReference.Name)).
		WithSha(sha).
		WithName(dcs.Spec.Key).
		WithDescription(description).
		WithPhase(phase)
	if dcs.Spec.PublishTo != nil {
		// An explicit (possibly empty) list is sent as-is; omitting it lets the API server default apply.
		publishTo := *dcs.Spec.PublishTo
		if publishTo == nil {
			publishTo = []promoterv1alpha1.CommitStatusPublishTo{}
		}
		specApply = specApply.WithPublishTo(publishTo)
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
		specApply = specApply.WithUrl(renderedURL)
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
		WithSpec(specApply)

	previousPhase := ""
	existing := &promoterv1alpha1.CommitStatus{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: dcs.Namespace, Name: name}, existing); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to get CommitStatus %q: %w", name, err)
		}
	} else {
		previousPhase = string(existing.Spec.Phase)
	}

	cs := &promoterv1alpha1.CommitStatus{}
	cs.Name = name
	cs.Namespace = dcs.Namespace
	if err := r.Patch(ctx, cs, utils.ApplyPatch{ApplyConfig: csApply}, client.FieldOwner(constants.DependentsSuccessfulCommitStatusControllerFieldOwner), client.ForceOwnership); err != nil {
		return nil, promoterv1alpha1.GateEnvironmentCommitStatus{}, fmt.Errorf("failed to apply CommitStatus %q: %w", name, err)
	}

	emitCommitStatusPhaseChangedEvent(r.Recorder, dcs, dcs.Spec.Key, branch, previousPhase, string(phase))

	logger.V(4).Info("Applied dependents successful CommitStatus", "commitStatus", name, "branch", branch, "sha", sha, "phase", phase)

	return cs, promoterv1alpha1.GateEnvironmentCommitStatus{
		Phase:       phase,
		Description: description,
		Url:         renderedURL,
		ReportedSha: sha,
	}, nil
}

// cleanupLegacyPreviousEnvironmentCommitStatuses deletes the CommitStatus objects that PromotionStrategy ≤ 0.37
// wrote for the previous-environment gate.
func (r *DependentsSuccessfulCommitStatusReconciler) cleanupLegacyPreviousEnvironmentCommitStatuses(
	ctx context.Context,
	dcs *promoterv1alpha1.DependentsSuccessfulCommitStatus,
	ps *promoterv1alpha1.PromotionStrategy,
) error {
	logger := log.FromContext(ctx)
	for i := 1; i < len(ps.Spec.Environments); i++ {
		branch := ps.Spec.Environments[i].Branch
		name := utils.KubeSafeUniqueName(promoterv1alpha1.PreviousEnvProposedCommitPrefixNameLabel +
			utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, branch)))

		legacy := &promoterv1alpha1.CommitStatus{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: dcs.Namespace, Name: name}, legacy); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to get legacy CommitStatus %q: %w", name, err)
		}

		if legacy.Labels[promoterv1alpha1.CommitStatusLabel] != promoterv1alpha1.LegacyPreviousEnvironmentCommitStatusKey {
			continue
		}

		if err := r.Delete(ctx, legacy); err != nil {
			if k8serrors.IsNotFound(err) {
				continue
			}
			return fmt.Errorf("failed to delete legacy CommitStatus %q: %w", name, err)
		}

		logger.Info("Deleted legacy previous-environment CommitStatus", "commitStatus", name, "branch", branch)
		r.Recorder.Eventf(dcs, nil, "Normal", constants.OrphanedCommitStatusDeletedReason, "CleaningOrphanedResources", constants.OrphanedCommitStatusDeletedMessage, name)
	}
	return nil
}

// resolveDependentEnvironments derives the effective dependency graph from the PromotionStrategy. When any
// environment declares dependsOn the graph is explicit; otherwise a linear chain is inferred in list order.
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
	// dependsOn maps a branch to the upstream branches it directly depends on (nil for a root).
	dependsOn map[string][]string
	// branches lists every branch in input order.
	branches []string
}

// buildDAG constructs a dag; rejects duplicate branches. Unknown references are checked by validateDAG.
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
		for _, u := range g.dependsOn[b] {
			if _, ok := g.dependsOn[u]; !ok {
				return fmt.Errorf("branch %q depends on unknown branch %q", b, u)
			}
		}
	}

	// Kahn's algorithm.
	inDegree := make(map[string]int, len(g.branches))
	downstream := make(map[string][]string, len(g.branches))
	for _, b := range g.branches {
		inDegree[b] = len(g.dependsOn[b])
		for _, u := range g.dependsOn[b] {
			downstream[u] = append(downstream[u], b)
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
		for _, d := range downstream[n] {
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
	visited := map[string]bool{branch: true}
	var out []string
	var visit func(b string)
	visit = func(b string) {
		if visited[b] {
			return
		}
		visited[b] = true
		for _, u := range g.dependsOn[b] {
			visit(u)
		}
		out = append(out, b)
	}
	for _, u := range g.dependsOn[branch] {
		visit(u)
	}
	return out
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

// evaluateUpstreams builds the upstream snapshots of branch and reports whether any direct upstream is pending.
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
	for _, d := range directDependsOn {
		idx := slices.IndexFunc(snapshots, func(s promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus) bool {
			return s.Branch == d
		})
		if idx < 0 {
			return true, ""
		}
		if !snapshots[idx].Satisfied {
			return true, snapshots[idx].Reason
		}
	}
	return false, ""
}

// isUpstreamPending checks whether upstream branch has promoted targetDrySha and is healthy.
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
		if status.Active.Dry.CommitTime.Before(&currentActiveCommitTime) {
			return true, "Previous environment's commit is older than current environment's commit"
		}
		return checkCommitStatusesPassing(status.Active.CommitStatuses, status.Branch)
	}

	noOp := hydratedDrySha != status.Proposed.Dry.Sha
	hasPendingPromotion := status.Active.Dry.Sha != status.Proposed.Dry.Sha
	if !noOp || hasPendingPromotion {
		return true, fmt.Sprintf("Waiting for %q to be promoted", branch)
	}

	// Clean no-op: the upstream's hydrator processed the target without producing a new commit.
	if pending, r := checkCommitStatusesPassing(status.Active.CommitStatuses, status.Branch); pending {
		return true, r
	}

	for _, v := range g.dependsOn[branch] {
		if pending, r := isUpstreamPending(g, v, targetDrySha, currentActiveCommitTime, statusByBranch); pending {
			return true, r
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
	env := "previous environment's"
	if branch != "" {
		env = fmt.Sprintf("%q environment's", branch)
	}
	if len(commitStatuses) == 1 {
		return true, fmt.Sprintf("Waiting for %s %q commit status to be successful", env, commitStatuses[0].Key)
	}
	return true, fmt.Sprintf("Waiting for %s commit statuses to be successful", env)
}

// getNoteDrySha returns note.DrySha, or "" for a nil note.
func getNoteDrySha(note *promoterv1alpha1.HydratorMetadata) string {
	if note == nil {
		return ""
	}
	return note.DrySha
}

// getEffectiveHydratedDrySha returns the dry SHA the environment's hydrator has processed: the git note's
// DrySha when set, otherwise the proposed dry SHA.
func getEffectiveHydratedDrySha(envStatus promoterv1alpha1.EnvironmentStatus) string {
	if drySha := getNoteDrySha(envStatus.Proposed.Note); drySha != "" {
		return drySha
	}
	return envStatus.Proposed.Dry.Sha
}
