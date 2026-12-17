---
specmd: 1
id: internal.controller--argocdcommitstatus
title: ArgoCDCommitStatus controller (Argo CD application health gate, multi-cluster)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/argocdcommitstatus_controller.go
generated: []
tests:
  - internal/controller/argocdcommitstatus_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.types.argocd
  - internal.git
  - internal.gitauth
  - internal.metrics
  - internal.utils
  - internal.settings
  - internal.types.constants
  - internal.types.conditions
  - internal.controller--core
---

## Purpose

An `ArgoCDCommitStatus` (ACS) is a commit-status **gate** fed by Argo CD `Application` objects. It selects
Applications by label (on the local cluster and/or on remote clusters discovered by the multicluster-runtime
kubeconfig provider), groups them by the environment branch they deploy, resolves the current head SHA of each
branch with `git ls-remote`, and writes one child `CommitStatus` per branch whose phase aggregates the health/sync
of that branch's Applications (`success` only when all are Healthy+Synced at the head SHA). It also records every
selected Application in `status.applicationsSelected`. The reconciler runs on a multicluster-runtime manager
(`mcmanager.Manager`), wired by `cmd/main.go`, `suite_test.go` and `test_manager_test.go` ([[internal.controller--core]]).

## Concepts

- **local client**: `mcMgr.GetLocalManager().GetClient()`; every read/write of promoter CRDs (ACS, PromotionStrategy,
  CommitStatus, GitRepository, ScmProvider, Secret) uses it. Application lists use per-cluster clients.
- **environment of an Application**: `app.GetEnvironment()` ([[internal.types.argocd]]) =
  `spec.sourceHydrator.syncSource.targetBranch`, else `spec.source.targetRevision`, else `""`.
- **repo URL of an Application**: `app.GetRepoURL()` = `spec.sourceHydrator.drySource.repoURL`, else `spec.source.repoURL`, else `""`.
- **application phase** (`calculateApplicationPhase`): `success` if health is `Healthy` AND sync is `Synced`;
  `failure` if health is `Degraded`; otherwise `pending`.
- **key**: `spec.CommitStatusKey()` — `spec.key`, default `argocd-health` (`promoterv1alpha1.ArgoCDCommitStatusDefaultKey`).

## API

```go
package controller

// lastTransitionTimeThreshold: an aggregate is not reported healthy until this long after the most recent
// Application health transition (B10). Used by promotionstrategy_controller_test.go.
const lastTransitionTimeThreshold = 5 * time.Second

// ArgoCDCommitStatusReconciler reconciles an ArgoCDCommitStatus object.
// Callers set Manager, Recorder, SettingsMgr, KubeConfigProvider; the unexported fields are set in SetupWithManager.
type ArgoCDCommitStatusReconciler struct {
	Manager                mcmanager.Manager    // sigs.k8s.io/multicluster-runtime/pkg/manager
	Recorder               events.EventRecorder
	SettingsMgr            *settings.Manager
	KubeConfigProvider     *kubeconfig.Provider // sigs.k8s.io/multicluster-runtime/providers/kubeconfig
	localClient            client.Client
	watchLocalApplications bool
}

// URLTemplateData is the data passed to spec.url.template (B12).
type URLTemplateData struct {
	ArgoCDCommitStatus promoterv1alpha1.ArgoCDCommitStatus
	Environment        string
}

// ApplicationsInEnvironment is the list of Applications found on one cluster.
type ApplicationsInEnvironment struct {
	ClusterName string
	argocd.ApplicationList
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=argocdcommitstatuses/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=commitstatuses,verbs=get;list;watch;patch;create;delete
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=promotionstrategies,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch

// Reconcile implements mcreconcile.Reconciler (B1–B15). mcreconcile = sigs.k8s.io/multicluster-runtime/pkg/reconcile.
func (r *ArgoCDCommitStatusReconciler) Reconcile(ctx context.Context, req mcreconcile.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller on the multicluster manager (B16–B19).
func (r *ArgoCDCommitStatusReconciler) SetupWithManager(ctx context.Context, mcMgr mcmanager.Manager) error
```

## Behavior

Reconcile (all steps in order; any error ends the reconcile)

- **B1** Defer `utils.HandleReconciliationResult(ctx, startTime, &acs, r.localClient, r.Recorder, constants.ArgoCDCommitStatusControllerFieldOwner, &result, &err, &previousReady)`.
  It server-side-applies the whole ACS status (including `applicationsSelected` as mutated in memory so far) at the
  end of every reconcile, also on error; on error `Ready=False`, reason `ReconciliationError`, message
  `Reconciliation failed: <err.Error()>`. The reconciler never writes ACS status itself.
- **B2** Get the ACS from the local client by `req.NamespacedName`; not found → `(ctrl.Result{}, nil)`; other error → wrapped.
  Then `previousReady = utils.RemoveReadyCondition(&acs)` and `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`
  (its error is returned unwrapped).
- **B3** Convert `spec.applicationSelector` with `metav1.LabelSelectorAsSelector`; error → wrapped.
- **B4** Clusters to search: `r.KubeConfigProvider.ListClusters()`, plus `mcmanager.LocalCluster` (empty name) appended
  last when `r.watchLocalApplications` is true. For each, `r.Manager.GetCluster(ctx, name)` (error → wrapped) and list
  `argocd.ApplicationList` (all namespaces) with the selector; list error → error mentioning
  `on the local cluster` or `on cluster <name>`. Keep `(clusterName, apps)` pairs in this order.
- **B5** If zero Applications in total → return an error
  `no Argo CD Applications found matching selector <selector> - check that the clusters successfully engaged`
  where `<selector>` is the converted `labels.Selector` formatted with `%v` (i.e. `selector.String()`).
- **B6** Get the PromotionStrategy `spec.promotionStrategyRef.name` (ACS namespace). Error → an error whose text
  contains `failed to get PromotionStrategy object` (it ends up in the Ready message).
- **B7** Group Applications (iterating clusters in B4 order, Applications in list order), and rebuild
  `status.applicationsSelected` from an empty list. For each Application:
  1. empty repo URL → error `application <ns>/<name> must have either spec.sourceHydrator.drySource.repoURL or spec.source.repoURL configured`;
  2. repo URL different from the first Application's → error `all applications must have the same repo configured`;
  3. empty environment → error `application <ns>/<name> must have either spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision configured`
     (tests match the substring `spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision`);
  4. append `ApplicationsSelected{Namespace, Name, Phase: application phase, Sha, LastTransitionTime: status.health.lastTransitionTime,
     Environment, ClusterName}` where `Sha` = `status.sync.revision` **only if** `status.sync.status == Synced`, else `""`
     (an OutOfSync revision may be a branch name);
  5. add the Application to the group for its environment.
  Then sort `applicationsSelected` by: environment index in `ps.Spec.Environments` (via `utils.GetEnvironmentByBranch`;
  unknown environments share the not-found index `-1`, so they sort **before** all known environments), then
  namespace, then name. Errors from steps 1–3 are returned wrapped as `failed to get Application: %w`.
- **B8** Resolve head SHAs: the branch list is the group keys **sorted ascending** (so error messages are deterministic
  across reconciles). Build a git operations provider: get the PromotionStrategy again, then
  `utils.GetScmProviderAndSecretFromRepositoryReference(ctx, r.localClient, r.SettingsMgr, ps.Spec.RepositoryReference, &ps)` and
  `gitauth.CreateGitOperationsProvider(ctx, r.localClient, scmProvider, secret, {acs.Namespace, ps.Spec.RepositoryReference.Name})`;
  get the GitRepository (`utils.GetGitRepositoryFromObjectKey`); call `git.LsRemote(ctx, provider, gitRepo, branches...)`.
  Any error → wrapped error. The original's chain is exactly
  `failed to get head shas for target branches: failed to ls-remote sha: <LsRemote error>` (or
  `...: failed to get git auth provider: %w` / `...: failed to get GitRepository: %w` for the earlier steps). The
  wrappers carry **no** branch list: the sorted branch names in the Ready message come from [[internal.git]]
  `LsRemote`'s own `missing branches: [<b1>, <b2>, ...] (...)` error, which lists them in the order they were passed.
  Passing the sorted list is therefore what makes the message identical on every retry (EX5); a rewrite MUST NOT add
  anything non-deterministic to the wrappers and need not add a branch list of its own.
- **B9** For each branch group: `resolvedSha` = the ls-remote result for that branch (key absent from the map →
  error `failed to resolve target branch %q`; unreachable in practice because `LsRemote` already errors on a missing
  branch; an empty SHA value is not treated specially). The processing order of branch groups is unspecified (the
  original ranges over the group map); nothing observable depends on it. Aggregate:
  an Application counts as *pending* if `status.sync.revision != resolvedSha`, else *healthy* if its phase is success,
  *degraded* if failure, else *pending*. If all are healthy → `success`, description `<h>/<n> apps are healthy`; else if all
  degraded → `failure`, `<d>/<n> apps are degraded`; else `pending`,
  `Waiting for apps to be healthy (<h> healthy, <d> degraded, <p> pending)`.
- **B10** Hysteresis: let `t` = the most recent non-nil `status.health.lastTransitionTime` in the group. If none, keep the
  phase. Otherwise `since = time.Since(t + 1s - 1ns)` (metav1.Time has second precision; assume the latest possible
  instant). If `since < lastTransitionTimeThreshold` (5s): phase becomes `pending` whatever the aggregate was
  (`success` and `failure` alike; description unchanged) and the
  reconcile's requeue candidate becomes `max(current candidate, 5s - since)`.
- **B11** Upsert the child CommitStatus with Server-Side Apply (local client, field owner
  `constants.ArgoCDCommitStatusControllerFieldOwner`, `client.ForceOwnership`, `utils.ApplyPatch`), equivalent to
  `utils.UpsertCommitStatus` plus a URL: name `utils.CommitStatusResourceName(ctx, &acs, branch)`, namespace of the ACS,
  labels `utils.CommitStatusStandardLabels(&acs, branch, key)` (includes the parent-gate label
  `utils.CommitStatusGateLabelKeyForParent(acs)`, `promoter.argoproj.io/commit-status=<key>` and
  `promoterv1alpha1.EnvironmentLabel=utils.KubeSafeLabel(branch)`), a controller owner reference to the ACS
  (`apiVersion` of `promoterv1alpha1.GroupVersion`, kind `ArgoCDCommitStatus`, `blockOwnerDeletion: true`), and spec
  `repositoryReference.name = ps.Spec.RepositoryReference.Name`, `sha = resolvedSha`, `name = <key>/<branch>`,
  `description`, `phase`, `publishTo` (only set when `spec.publishTo` is non-nil; an explicit empty list stays empty),
  and `url` when rendered (B12). Error → wrapped.
- **B12** URL: when `spec.url.template` is non-empty, render it with
  `utils.RenderStringTemplate(template, URLTemplateData{ArgoCDCommitStatus: acs, Environment: branch}, spec.url.options...)`;
  render error, `url.Parse` error, or a scheme other than `http`/`https` → error (`URL scheme is not http or https: <scheme>`).
- **B13** Phase-change event: before the apply, read the existing child CommitStatus (local client); its `spec.phase` is
  `previousPhase` (`""` if NotFound; other get errors → wrapped error). After a successful apply call
  `emitCommitStatusPhaseChangedEvent(r.Recorder, &acs, key, branch, previousPhase, phase)` (reason
  `CommitStatusPhaseChanged`, message contains `to <phase>`).
- **B14** Cleanup, after all branches: (a) legacy cleanup — list CommitStatuses in the ACS namespace labeled
  `promoter.argoproj.io/commit-status=argocd-health` (`promoterv1alpha1.CommitStatusLabel` = `ArgoCDCommitStatusDefaultKey`),
  and delete each one that is controlled by this ACS (`metav1.IsControlledBy`) and is not one of the CommitStatuses
  applied in this reconcile (NotFound on delete ignored), emitting a `Normal` event reason
  `constants.OrphanedCommitStatusDeletedReason`, action `CleaningOrphanedResources`, message
  `fmt.Sprintf(constants.OrphanedCommitStatusDeletedMessage, name)`; (b) then
  `utils.CleanupOrphanedCommitStatuses(ctx, r.localClient, r.Recorder, &acs, applied)` (deletes children of branches no
  longer selected, e.g. after an Application is deleted). Errors → wrapped.
- **B15** `utils.InheritNotReadyConditionFromObjects(&acs, conditions.CommitStatusesNotReady, applied...)`. Requeue:
  `d = settings.GetRequeueDuration[promoterv1alpha1.ArgoCDCommitStatusConfiguration]` (error → wrapped error); if the
  hysteresis candidate (B10) is `> 0` and `< d`, use it instead; return `ctrl.Result{RequeueAfter: d}`.
  This controller does not enqueue ChangeTransferPolicies.

Setup and watches

- **B16** `SetupWithManager(ctx, mcMgr)`: set `r.localClient = mcMgr.GetLocalManager().GetClient()`; register the
  controller-owner index on CommitStatuses with
  `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mcMgr.GetLocalManager().GetFieldIndexer(), &promoterv1alpha1.CommitStatus{})`
  (required: `utils.CleanupOrphanedCommitStatuses` in B14b lists children by `utils.ControllerOwnerUIDField`; a
  second registration on the same cache is a no-op; error wrapped `ArgoCDCommitStatus controller: %w`); read rate limiter
  `settings.GetRateLimiterDirect[promoterv1alpha1.ArgoCDCommitStatusConfiguration, mcreconcile.Request]`, max concurrency
  `settings.GetMaxConcurrentReconcilesDirect[promoterv1alpha1.ArgoCDCommitStatusConfiguration]`, and
  `r.watchLocalApplications = r.SettingsMgr.GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect(ctx)` (errors wrapped).
  Controller options (`sigs.k8s.io/multicluster-runtime/pkg/controller`): `MaxConcurrentReconciles`, `RateLimiter`,
  `UsePriorityQueue: ptr(true)`, and `SkipNameValidation` copied from
  `mcMgr.GetLocalManager().GetControllerOptions().SkipNameValidation` when non-nil (the test suite starts several managers).
- **B17** Build with `mcbuilder.ControllerManagedBy(mcMgr)`:
  - `For(&ArgoCDCommitStatus{}, WithEngageWithLocalCluster(true), WithEngageWithProviderClusters(false), WithPredicates(predicate.GenerationChangedPredicate{}))`;
  - `Watches(&argocd.Application{}, <app handler>, WithEngageWithLocalCluster(r.watchLocalApplications), WithEngageWithProviderClusters(true), WithPredicates(applicationPredicate))`;
  - `Watches(&PromotionStrategy{}, <ps handler>, WithEngageWithLocalCluster(true), WithEngageWithProviderClusters(false), WithPredicates(promotionStrategyCreatePredicate))`.
- **B18** Application handler (per cluster, `mchandler.TypedEventHandlerFunc`): increment
  `metrics.ApplicationWatchEventsHandled`; list **all** ACS objects on the local cluster with
  `client.UnsafeDisableDeepCopy` and `client.DisableReadYourWritesConsistency` (the items are only read; the handler
  runs on the informer's single delivery goroutine and MUST NOT wait for in-flight ACS status writes to round-trip; a
  gate the cache has not seen yet is reconciled by its own create event); list error → logged, no requests. Return one
  request `{NamespacedName of the ACS, ClusterName: <event's cluster>}` for **every** ACS whose selector matches the
  event object's labels (labels from the event object itself, so deletions still enqueue), in List order. Selector
  parse errors are logged and that ACS is skipped.
  `applicationPredicate`: Create, Delete, Generic → true; Update → true iff health status, sync status, sync revision or
  `health.lastTransitionTime` changed, or when either the old or the new object is not an `*argocd.Application`.
  An Application selected by several ACSs (two strategies, or two keys over the same apps) MUST wake all of them
  (EX9).
- **B19** PromotionStrategy handler: on **Create only** (`promotionStrategyCreatePredicate`: create true; update, delete,
  generic false), enqueue every ACS in the PS namespace whose `spec.promotionStrategyRef.name` equals the PS name, using
  `EnqueueCommitStatusGatesForPromotionStrategy[promoterv1alpha1.ArgoCDCommitStatusList](ctx, localClient, ps)` and wrapping
  each request as `mcreconcile.Request{Request: req}`. This makes an ACS that failed because its PromotionStrategy was
  missing recover promptly when the strategy is created, even after the rate limiter has backed off to minutes.

## Literals

| Id | Literal | Value |
|---|---|---|
| **L1** | default key | `argocd-health` |
| **L2** | hysteresis threshold | `5 * time.Second` (`lastTransitionTimeThreshold`) |
| **L3** | aggregate descriptions | `%d/%d apps are healthy`, `%d/%d apps are degraded`, `Waiting for apps to be healthy (%d healthy, %d degraded, %d pending)` |
| **L4** | error substrings asserted by tests | `failed to get PromotionStrategy object`; `spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision` |
| **L5** | metric | `metrics.ApplicationWatchEventsHandled` (`application_watch_events_handled_total`) |
| **L6** | Argo CD values | health `Healthy`/`Degraded` (`argocd.HealthStatusHealthy`, `argocd.HealthStatusDegraded`), sync `Synced` (`argocd.SyncStatusCodeSynced`) |

## Side Effects

- **X1** `git ls-remote` against the GitRepository once per reconcile (no clone).
- **X2** SSA of one CommitStatus per environment branch; deletes of orphaned/legacy children with
  `OrphanedCommitStatusDeleted` events; `CommitStatusPhaseChanged` events; Ready-transition events (B1).

## Examples

- **EX1** One Application with `spec.source{repoURL, targetRevision: environment/staging}`, Healthy+Synced at the staging
  head SHA, no lastTransitionTime, ACS key `argocd-health-non-hydrator` → `applicationsSelected` = one entry
  `{name, environment: environment/staging, sha: <head>, phase: success}`; exactly one CommitStatus labeled
  `promoter.argoproj.io/commit-status=argocd-health-non-hydrator` and environment label for staging, `spec.name`
  `argocd-health-non-hydrator/environment/staging`; a `CommitStatusPhaseChanged` event containing `to success`.
- **EX2** Application with `sourceHydrator.syncSource.targetBranch: ""` → Ready message contains
  `spec.sourceHydrator.syncSource.targetBranch or spec.source.targetRevision`.
- **EX3** ACS created before its PromotionStrategy → `Ready=False` containing `failed to get PromotionStrategy object`;
  creating the PS later (even minutes into backoff) leads to a successful reconcile within seconds (B19).
- **EX4** Application updated to OutOfSync with revision `environment/staging` → entry `sha: ""`, `phase: pending`;
  then Synced at a new SHA with unchanged health and lastTransitionTime → entry `sha: <new>`, `phase: success` (B18 predicate).
- **EX5** Apps for `env/argocd/west`, `env/argocd/east`, `env/argocd/north` against a non-existent repo → Ready message
  matches `env/argocd/east.*env/argocd/north.*env/argocd/west` and is byte-identical across repeated reconciles.
- **EX6** Two Applications (development, staging); deleting the staging Application removes the staging child CommitStatus.
- **EX7** A pre-existing CommitStatus controlled by the ACS, labeled only `promoter.argoproj.io/commit-status=argocd-health`
  with a legacy name, is deleted on the next reconcile; the current child keeps its parent-gate label.
- **EX8** `spec.publishTo: []` → child `spec.publishTo` is an empty list and (after the CommitStatus controller runs)
  `status.phase == spec.phase`.
- **EX9** Two ACSs on the same PS (keys `argocd-health-by-app`, `argocd-health-by-team`) selecting by labels `app` and
  `team`; an Application carrying both labels → both settle with one `applicationsSelected` entry. Creating a second
  matching Application (after both gates' error backoff has finished) → both ACSs are reconciled by that Application's
  create event and show two entries.

## Freedom

- Log messages; helper decomposition and names other than those listed in the API.
- Exact wording of errors not listed in L4 (but B8's message MUST be deterministic for the same inputs).
- Whether the PromotionStrategy is fetched once or twice per reconcile.

## Notes

- `lastTransitionTimeThreshold` is also read by `promotionstrategy_controller_test.go`; keep the name and value.
- Held-out test helpers used by other units' tests. `testArgoCDCommitStatusYAML` is defined in
  `internal/controller/argocdcommitstatus_controller_test.go` (held out with this unit) and used by
  `promotionstrategy_controller_test.go`; a rewriter of this unit who wants to compile or vet the
  package before verification must provide a stand-in with exactly this declaration:
  ```go
  //go:embed testdata/ArgoCDCommitStatus.yaml
  var testArgoCDCommitStatusYAML string
  ```
  (`testdata/ArgoCDCommitStatus.yaml` is not held out.)
- The legacy cleanup (B14a) is slated for removal (#1460) once old clusters are migrated.
