---
specmd: 1
id: internal.controller--dependentssuccessfulcommitstatus
title: DependentsSuccessfulCommitStatus controller (DAG promotion-ordering gate)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/dependentssuccessfulcommitstatus_controller.go
generated: []
tests:
  - internal/controller/dependentssuccessfulcommitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.controller--core
  - internal.settings
  - internal.utils
  - internal.types.conditions
  - internal.types.constants
---

## Purpose

`DependentsSuccessfulCommitStatus` (DSCS) is the promotion-ordering gate. For each environment of the
referenced PromotionStrategy it decides whether every upstream environment (from the PromotionStrategy's
`dependsOn` graph, or the implicit linear chain) has already promoted **the same dry SHA** and is healthy,
and reports that as one child `CommitStatus` per environment (phase `success` or `pending`) bound to the
environment's proposed hydrated SHA. The ChangeTransferPolicy gates its PR merge on that CommitStatus.
The helpers `getEffectiveHydratedDrySha` / `getNoteDrySha` are also used by
[[internal.controller--changetransferpolicy]], and the DAG helpers by tests of
[[internal.controller--promotionstrategy]].

## Concepts

- **EnvironmentStatus**: `PromotionStrategy.status.environments[i]`, looked up by `.Branch`.
- **effective hydrated dry SHA** of an environment (`getEffectiveHydratedDrySha`): `Proposed.Note.DrySha`
  when `Proposed.Note != nil` and its `DrySha != ""`, otherwise `Proposed.Dry.Sha`. It is the dry SHA the
  environment's hydrator has processed (the git note may advance without a new hydrated commit — a
  **no-op**).
- **target dry SHA** for environment E: E's effective hydrated dry SHA.
- **current commit time** for E: `E.Active.Dry.CommitTime`.
- **graph**: nodes = environment branches in PromotionStrategy order; `dependsOn[b]` = direct upstreams.
- **satisfied upstream**: see B12.

## API

```go
package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// DAGURLTemplateData is the data passed to DependentsSuccessfulCommitStatus.spec.url.template (B17).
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

// buildDependsOnQuery returns "env=<QueryEscape(b1)>&env=<QueryEscape(b2)>..." or "" for nil/empty (B18).
func buildDependsOnQuery(dependsOn []string) string

// DependentsSuccessfulCommitStatusReconciler reconciles a DependentsSuccessfulCommitStatus object.
// Constructed with exactly these four fields by cmd/main.go and the test suite.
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

// Reconcile: B1–B6.
func (r *DependentsSuccessfulCommitStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager: B21.
func (r *DependentsSuccessfulCommitStatusReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// dependentsSuccessfulCommitStatusPromotionStrategyPredicate filters the PromotionStrategy watch (B23).
// Called directly by the unit's tests.
func dependentsSuccessfulCommitStatusPromotionStrategyPredicate() predicate.Funcs

// resolveDependentEnvironments derives the effective graph from the PromotionStrategy (B7).
func resolveDependentEnvironments(ps *promoterv1alpha1.PromotionStrategy) ([]promoterv1alpha1.DependentEnvironment, error)

// dag is the in-memory dependency graph. Tests read both fields directly.
type dag struct {
	// dependsOn maps a branch to the upstream branches it directly depends on (the DependsOn slice
	// from the input, unchanged; nil for a root).
	dependsOn map[string][]string
	// branches lists every branch in input order.
	branches []string
}

// buildDAG constructs a dag; rejects duplicate branches (B8).
func buildDAG(environments []promoterv1alpha1.DependentEnvironment) (*dag, error)

// validateDAG rejects unknown upstream references and cycles (B9).
func (g *dag) validateDAG() error

// collectAncestorBranches: transitive upstream closure of branch in topological order (B11).
func collectAncestorBranches(g *dag, branch string) []string

// buildUpstreamSnapshots evaluates every transitive upstream of branch once (B11).
func buildUpstreamSnapshots(
	g *dag,
	branch string,
	targetDrySha string,
	commitTime metav1.Time,
	statusByBranch map[string]promoterv1alpha1.EnvironmentStatus,
) []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus

// evaluateUpstreams = buildUpstreamSnapshots + upstreamsPending(snapshots, g.dependsOn[branch]).
func evaluateUpstreams(
	g *dag,
	branch string,
	targetDrySha string,
	commitTime metav1.Time,
	statusByBranch map[string]promoterv1alpha1.EnvironmentStatus,
) ([]promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, bool, string)

// upstreamsPending: pending iff any DIRECT upstream snapshot is unsatisfied (B13).
func upstreamsPending(snapshots []promoterv1alpha1.DependentsSuccessfulCommitStatusUpstreamStatus, directDependsOn []string) (isPending bool, reason string)

// isUpstreamPending checks one upstream against targetDrySha (B12).
func isUpstreamPending(g *dag, branch, targetDrySha string, currentActiveCommitTime metav1.Time, statusByBranch map[string]promoterv1alpha1.EnvironmentStatus) (isPending bool, reason string)

// hydratorPendingReason formats the "waiting for hydrator" reason (B12 step 2).
func hydratorPendingReason(branch, targetDrySha, currentHydratedDrySha string) string

// checkCommitStatusesPassing reports whether all active commit statuses are success (B14).
func checkCommitStatusesPassing(commitStatuses []promoterv1alpha1.ChangeRequestPolicyCommitStatusPhase, branch string) (isPending bool, reason string)

// getNoteDrySha returns note.DrySha, or "" for a nil note. Used by changetransferpolicy_controller.go.
func getNoteDrySha(note *promoterv1alpha1.HydratorMetadata) string

// getEffectiveHydratedDrySha: Note.DrySha if non-empty else Proposed.Dry.Sha. Used by sibling files/tests.
func getEffectiveHydratedDrySha(envStatus promoterv1alpha1.EnvironmentStatus) string
```

Private methods (names free, listed for orientation): `updateDependentsSuccessfulCommitStatus`
(B5, B15–B16), `createOrUpdateDependentsSuccessfulCommitStatus` (B17), and
`cleanupLegacyPreviousEnvironmentCommitStatuses` (B19).

## Behavior

### Reconcile

- **B1** First register a deferred `utils.HandleReconciliationResult(ctx, startTime, &dcs, r.Client,
  r.Recorder, constants.DependentsSuccessfulCommitStatusControllerFieldOwner, &result, &err,
  &previousReady)`; it writes all of status (including `status.environments` set in memory and the
  `Ready` condition: True on success, False with `Reconciliation failed: <err>` on error). Never write
  status directly.
- **B2** Get the DSCS; NotFound → `ctrl.Result{}`, nil. Other error →
  `failed to get DependentsSuccessfulCommitStatus %q: %w` (req.Name).
- **B3** `previousReady = utils.RemoveReadyCondition(&dcs)` right after the Get, then
  `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)` ([[internal.controller--core]]); its error is
  returned unwrapped, **before** the PromotionStrategy is read (so a DSCS whose PromotionStrategy does not
  exist still reports the instance-ID drift error as `Ready=False`; tested by `instanceid_drift_test.go`).
- **B4** Get the PromotionStrategy `{dcs.Namespace, dcs.Spec.PromotionStrategyRef.Name}`. NotFound →
  error `referenced PromotionStrategy %q not found: %w` (so `Ready=False`; tested). Other errors →
  `failed to get PromotionStrategy %q: %w`. (Only the NotFound case has the special wording.)
- **B5** Evaluate and write per-environment results (B7–B19); error → `failed to update DAG commit
  statuses: %w`.
- **B6** On success return `ctrl.Result{RequeueAfter: d}` where `d` comes from
  `settings.GetRequeueDuration[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration](ctx, r.SettingsMgr)`
  (error → `failed to get requeue duration for DependentsSuccessfulCommitStatus %q: %w`, dcs.Name).

### Graph

- **B7** `resolveDependentEnvironments(ps)`:
  - no `spec.environments` → error containing `no environments to build a dependency graph`
    (exact: `PromotionStrategy %q has no environments to build a dependency graph from`);
  - if **any** environment has a non-empty `DependsOn`, the graph is explicit: each output element is
    `{Branch, DependsOn: clone of env.DependsOn}` (nil stays nil — an environment without dependsOn is a root);
  - otherwise a linear chain is inferred in list order: first `{Branch}` (DependsOn nil), each next
    `{Branch, DependsOn: []string{previous.Branch}}`.
  Output order = `spec.environments` order. Tests compare with `Equal`, so nil vs empty matters:
  roots have `DependsOn == nil`.
- **B8** `buildDAG`: iterate in order; a branch seen before → error containing `duplicate branch`
  (exact: `duplicate branch %q in environments`). `branches` preserves input order; `dependsOn[b]` is
  the input slice as-is (nil for roots). Unknown references are NOT checked here.
- **B9** `validateDAG`: first, for each branch in order and each upstream in order, an upstream that is
  not a declared branch → `branch %q depends on unknown branch %q` (tested via Ready message substring
  `depends on unknown branch "environment/ghost"`). Then detect cycles (e.g. Kahn's algorithm); any
  cycle, including a self-dependency → error containing `cycle` (exact:
  `environments contain a dependency cycle`). A diamond is valid.
- **B10** In B5, graph errors are wrapped as follows (all then under B5's `failed to update DAG commit
  statuses: ` prefix): `resolveDependentEnvironments` (B7) errors are returned **unwrapped**; `buildDAG`
  (B8, e.g. duplicate branch) → `failed to build dependency graph: %w`; `validateDAG` (B9, unknown
  branch, cycle) → `invalid dependency graph: %w`. Graph resolution and validation happen **before**
  `status.environments` is reset (B15), so on a graph error the previous `status.environments` is kept
  in memory and re-persisted unchanged by the deferred handler; nothing else is written in that
  reconcile.

### Upstream evaluation

- **B11** `collectAncestorBranches(g, b)`: depth-first post-order over `dependsOn`, starting from each
  direct upstream of `b` in declared order, visiting each node once; a node is appended after all its
  own upstreams. So for diamond `dev → {e2e, perf} → prd` the result for `prd` is `[dev e2e perf]`.
  `buildUpstreamSnapshots` returns, for each ancestor in that order,
  `{Branch: a, Satisfied: !pending, Reason: reason}` with `(pending, reason) = isUpstreamPending(g, a,
  targetDrySha, commitTime, statusByBranch)`. A root yields a non-nil empty slice (the original
  allocates both with `make(..., 0)`); `b` itself is never in its own ancestor list. Each ancestor is
  evaluated independently (no memoisation; a diamond re-evaluates shared upstreams inside the B12
  step 6 recursion).
- **B12** `isUpstreamPending(g, u, target, curTime, status)` — evaluate in this order:
  1. `u` not in `status` → pending, `Waiting for "<u>" environment status to be reported`.
  2. `h := getEffectiveHydratedDrySha(status[u])`; `h != target` → pending,
     `hydratorPendingReason(u, target, h)`.
  3. `status[u].Active.Dry.Sha == target` (merged): if `Active.Dry.CommitTime` is **before** `curTime`
     (i.e. not equal and not after) → pending,
     `Previous environment's commit is older than current environment's commit`; otherwise return
     `checkCommitStatusesPassing(status[u].Active.CommitStatuses, status[u].Branch)`.
  4. Not merged. Let `noOp := h != Proposed.Dry.Sha` and `hasPending := Active.Dry.Sha != Proposed.Dry.Sha`.
     If `!noOp || hasPending` → pending, `Waiting for "<u>" to be promoted`.
  5. Clean no-op: if `checkCommitStatusesPassing(Active.CommitStatuses, Branch)` is pending → return it.
  6. Recurse: for each `v` in `g.dependsOn[u]` in order, return the first pending
     `isUpstreamPending(g, v, target, curTime, status)`; else not pending, reason `""`.
- **B13** `upstreamsPending(snapshots, direct)`: for each branch in `direct` in order, find its snapshot
  (missing → treated as unsatisfied with empty reason); the first unsatisfied → `(true, its Reason)`.
  All satisfied (or no direct upstreams) → `(false, "")`.
- **B14** `checkCommitStatusesPassing(cs, branch)`: all phases equal `success` (empty list counts as
  passing; use `utils.AreCommitStatusesPassing`) → `(false, "")`. Otherwise pending with reason, where
  `<env>` is `"<branch>" environment's` (branch quoted with `%q`), or `previous environment's` when
  branch is empty:
  - exactly one status in the list: `Waiting for <env> "<key>" commit status to be successful`
    (key is `cs[0].Key`, quoted);
  - otherwise: `Waiting for <env> commit statuses to be successful`.
- **B22** `hydratorPendingReason(b, target, cur)`:
  `Waiting for hydrator on "<b>" to process dry <first 7 runes of target> (currently <first 7 runes of cur>)`,
  where an empty `cur` prints `none` (use `utils.TruncateString(s, 7)`).

### Writing results

- **B15** Index `ps.Status.Environments` by branch. Reset `dcs.Status.Environments` to an empty slice,
  then for every branch in graph order build an entry
  `{Branch, ActiveCommitStatuses: env.Active.CommitStatuses, Upstreams: snapshots}` where
  `(snapshots, isPending, reason) = evaluateUpstreams(g, branch, getEffectiveHydratedDrySha(env),
  env.Active.Dry.CommitTime, statusByBranch)` (a branch missing from PS status uses a zero
  EnvironmentStatus).
- **B16** GIVEN `env.Active.Dry.Sha == env.Proposed.Dry.Sha` (no proposed change; also true when both
  are empty) THEN do not write a CommitStatus: Get the existing child
  `utils.CommitStatusResourceName(ctx, dcs, branch)`; if it exists, keep it in the valid set (so orphan
  cleanup leaves it) and set `entry.GateEnvironmentCommitStatus =
  utils.GateEnvironmentCommitStatusFromCommitStatus(existing)`; NotFound → leave gate fields empty;
  other errors → return `failed to get existing DAG CommitStatus for branch %q: %w`. Append the entry
  and continue.
  OTHERWISE phase = `pending` if isPending else `success`; apply the CommitStatus (B17) with sha =
  `env.Proposed.Hydrated.Sha` (error → `failed to set DAG commit status for branch %q: %w`); set
  `entry.GateEnvironmentCommitStatus` to the returned gate value; add the CommitStatus to the valid set.
  Do NOT use `utils.UpsertCommitStatus` for this apply: its `spec.name` is `key/branch`, but this unit
  writes the bare key (B17).
- **B17** CommitStatus apply (Server-Side Apply `Patch` with `utils.ApplyPatch{ApplyConfig: ...}`,
  `client.FieldOwner(constants.DependentsSuccessfulCommitStatusControllerFieldOwner)`,
  `client.ForceOwnership`), using the `acv1alpha1` apply configurations:
  - name `utils.CommitStatusResourceName(ctx, dcs, branch)`, namespace `dcs.Namespace`;
  - labels `utils.CommitStatusStandardLabels(dcs, branch, dcs.Spec.Key)` (so
    `promoter.argoproj.io/commit-status` = the key, e.g. `dependents-successful`);
  - controller owner reference to the DSCS (apiVersion `promoter.argoproj.io/v1alpha1`, kind
    `DependentsSuccessfulCommitStatus` — a fixed value, not read from the object's TypeMeta, which is
    empty on typed Gets — name, UID, `controller=true`, `blockOwnerDeletion=true`);
  - spec: `repositoryReference.name = ps.Spec.RepositoryReference.Name`, `sha = proposed hydrated sha`,
    `name = dcs.Spec.Key` (the bare key — NOT `key/branch`), `description =
    utils.GateEnvironmentCommitStatusDescription(branch, phase, reason)`, `phase`;
    `publishTo = *dcs.Spec.PublishTo` only when `dcs.Spec.PublishTo != nil` (an explicit empty list
    MUST be sent as empty, so the stored value is an empty list; a non-nil pointer to a nil slice is
    passed through unchanged via `WithPublishTo(*dcs.Spec.PublishTo)`);
  - `url` only when `dcs.Spec.URL.Template != ""`: render with
    `utils.RenderStringTemplate(dcs.Spec.URL.Template, DAGURLTemplateData{...}, dcs.Spec.URL.Options...)`
    where `DependsOn = g.dependsOn[branch]`, `DependsOnQuery = buildDependsOnQuery(that)`,
    `Environment = branch`, `DependentsSuccessfulCommitStatus = *dcs`, `PromotionStrategy = ps`. The
    rendered URL MUST parse and have scheme `http` or `https`, else error
    (`URL scheme is not http or https: <scheme>`); render/parse errors are returned
    (`failed to render URL template: %w`, `failed to parse URL: %w`). The apply error is
    `failed to apply DAG CommitStatus: %w`.
  Before applying, Get the existing child: `previousPhase = existing.Spec.Phase` or `""` when NotFound
  (other Get errors → `failed to get existing DAG CommitStatus %q: %w`; this Get happens after the URL
  is rendered and before the Patch). After a successful apply call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, dcs, dcs.Spec.Key, branch, previousPhase, string(phase))`
  ([[internal.controller--core]]; emits `CommitStatusPhaseChanged` only on change, message
  `... changed from <prev|<none>> to <phase>`). Return the gate value
  `{Phase: phase, Description: description, Url: renderedURL, ReportedSha: sha}` — it MUST equal what
  was written to the child spec (tested field-by-field).
- **B18** `buildDependsOnQuery`: `nil`/empty → `""`; else `env=` + `url.QueryEscape(b)` per branch,
  joined with `&` (e.g. `[environment/e2e environment/perf]` →
  `env=environment%2Fe2e&env=environment%2Fperf`).
- **B19** After the loop: `utils.CleanupOrphanedCommitStatuses(ctx, r.Client, r.Recorder, dcs,
  validCommitStatuses)` (deletes children of this DSCS not in the valid set, e.g. after an environment
  is removed from the PromotionStrategy). Then legacy cleanup: for each PS environment at index ≥ 1,
  name = `utils.KubeSafeUniqueName(promoterv1alpha1.PreviousEnvProposedCommitPrefixNameLabel +
  utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, branch)))`; Get it in
  `dcs.Namespace`; NotFound → skip; if its label `promoter.argoproj.io/commit-status` equals
  `promoterv1alpha1.LegacyPreviousEnvironmentCommitStatusKey` (`promoter-previous-environment`) delete
  it (NotFound on delete ignored) and emit Normal event reason `OrphanedCommitStatusDeleted`, action
  `CleaningOrphanedResources`, message `Deleted orphaned CommitStatus <name>`. Errors are wrapped and
  returned: inner `failed to get legacy previous-environment CommitStatus %q: %w` /
  `failed to delete legacy previous-environment CommitStatus %q: %w`, then
  `failed to cleanup legacy previous-environment CommitStatus resources: %w`; the orphan cleanup error
  is `failed to cleanup orphaned CommitStatus resources: %w`. Both run inside B5, so they also carry
  the `failed to update DAG commit statuses: ` prefix. The legacy object is not owned by the DSCS (tested: it disappears once the DSCS is Ready).
- **B20** Finally `utils.InheritNotReadyConditionFromObjects(dcs, promoterConditions.CommitStatusesNotReady,
  validCommitStatuses...)`.
- **B21** `SetupWithManager`: first register the controller-owner index on CommitStatuses with
  `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
  (required by `utils.CleanupOrphanedCommitStatuses` in B19, which lists by `utils.ControllerOwnerUIDField`;
  idempotent per cache; error wrapped `DependentsSuccessfulCommitStatus controller: %w`); then rate limiter
  `settings.GetRateLimiterDirect[promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration, ctrl.Request]`
  and `settings.GetMaxConcurrentReconcilesDirect[...DependentsSuccessfulCommitStatusConfiguration]`
  (errors wrapped and returned); `For(&DependentsSuccessfulCommitStatus{},
  builder.WithPredicates(predicate.GenerationChangedPredicate{}))`,
  `Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[promoterv1alpha1.DependentsSuccessfulCommitStatusList](r.Client),
  builder.WithPredicates(dependentsSuccessfulCommitStatusPromotionStrategyPredicate()))`,
  `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`,
  `Named("dependentssuccessfulcommitstatus")`.
- **B23** `dependentsSuccessfulCommitStatusPromotionStrategyPredicate()` returns a `predicate.Funcs` whose
  Create, Delete and Generic pass (return true; the zero `predicate.Funcs` behaviour) and whose Update returns
  true iff any of: either object is not a `*PromotionStrategy`; `Generation` differs (spec change);
  `len(status.environments)` differs; some new environment's `Branch` has no old environment with the same
  branch; or for a branch present in both, `Active` or `Proposed` (`CommitBranchState`, compared with
  `equality.Semantic.DeepEqual`) differ. Otherwise false: changes only to `status.environments[].pullRequest`,
  `lastHealthyDryShas`, `status.conditions` or other status fields do not enqueue gates. (Upstream dry SHAs,
  commit times, active commit status phases and the hydrator note all live under `Active`/`Proposed`.)

## Errors

- **E1** All reason strings in B7, B8, B9, B12, B22, B14 are normative (tests compare several with
  `Equal`).

## Literals

| Item | Value |
|---|---|
| SSA field owner | `promoter.argoproj.io/dependentssuccessfulcommitstatus-controller` |
| Controller name | `dependentssuccessfulcommitstatus` |
| Default key | `promoterv1alpha1.DependentsSuccessfulCommitStatusKey` = `dependents-successful` |
| Legacy key / name prefix | `promoter-previous-environment` / `promoter-previous-env-` |
| Pending description fallback | `<branch> - waiting for upstream environments` (from `utils.GateEnvironmentCommitStatusDescription`) |
| Success description | `<branch> - all dependent environments promoted and successful` |

## Examples

Let `old < newer` be times; `S(branch, activeDry, proposedDry, healthy, t)` an EnvironmentStatus with
`Active.Dry={activeDry,t}`, one active commit status `{Key: argocd-health, Phase: success|pending}`,
`Proposed.Dry.Sha=proposedDry`; `N(...,note)` additionally sets `Proposed.Note.DrySha`. Target is
`new-dry-sha`, current time `newer`, graph `dev → stg → prd`, evaluating `prd`:

| stg (and dev) status | pending | reason |
|---|---|---|
| `S(stg, old, new, ✓, old)` | yes | `Waiting for "stg" to be promoted` |
| `S(stg, old, old, ✓, old)` | yes | `Waiting for hydrator on "stg" to process dry new-dry (currently old-dry)` |
| `S(stg, old, "", ✓, old)` | yes | `... (currently none)` |
| `N(stg, old, new, note=old)` | yes | hydrator reason `currently old-dry` |
| `S(stg, new, new, ✓, newer)` | no | |
| `S(stg, new, new, ✗, newer)` | yes | `Waiting for "stg" environment's "argocd-health" commit status to be successful` |
| `S(stg, new, new, ✓, old)` | yes | contains `older` |
| `N(stg, old, old, note=new, ✓)`, `S(dev, new, new, ✓, newer)` | no | (no-op recursion) |
| `N(stg, old, old, note=new, ✓)`, `S(dev, old, new, ✓, old)` | yes | |
| `N(stg, old, old, note=new, ✓)`, `S(dev, old, old, ✓, old)` | yes | `Waiting for hydrator on "dev" ...` |
| `N(stg, old, old, note=new, ✗)` | yes | contains `argocd-health` |
| `N(stg, old, mid, note=new, ✓)` | yes | `Waiting for "stg" to be promoted` |
| empty map | yes | `Waiting for "stg" environment status to be reported` |

- **EX1** Diamond `dev → {e2e, perf} → prd` with dev,e2e merged+healthy and `S(perf, old, new, ✓, old)`:
  snapshots `[dev ✓, e2e ✓, perf ✗ "Waiting for \"perf\" to be promoted"]`; upstreamsPending →
  `(true, Waiting for "perf" to be promoted)`.
- **EX2** URL template `https://example.com/ui?env={{ .Environment }}{{ if .DependsOnQuery }}&{{ .DependsOnQuery }}{{ end }}`
  on an inferred linear chain renders `...?env=<dev>` for the first environment and
  `...?env=<stg>&env=<QueryEscape(dev)>` for the second.
- **EX3** A root environment with a proposed change gets phase `success` and a
  `CommitStatusPhaseChanged` event whose message contains `to success`.
- **EX4** Predicate (B23), base PS generation 1 with one environment `environment/development`
  (active dry `dry-a`/hydrated `hyd-a`, proposed dry `dry-p`/hydrated `hyd-p`): create/delete/generic → true;
  identical update → false; generation+1 → true; an environment appended → true; active hydrated SHA,
  proposed hydrated SHA, or active dry SHA changed → true; `pullRequest` set on the environment → false;
  `status.conditions` changed → false.

## Freedom

- Cycle-detection algorithm (only the error matters); log messages and V-levels.
- Wording of wrapped error prefixes other than those named above.
- Whether evaluation helpers are methods or functions beyond the API listed.

## Notes

- Binding the CommitStatus to the **proposed hydrated** SHA (not the dry SHA) is essential: the
  ChangeTransferPolicy looks up gate statuses on that commit.
- Test fixture `testdata/DependentsSuccessfulCommitStatus.yaml` strict-unmarshal is [[api.v1alpha1]].
