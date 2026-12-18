---
specmd: 1
id: internal.controller--promotionstrategy
title: PromotionStrategy controller (fan-out to ChangeTransferPolicies, status aggregation, note nudging)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/promotionstrategy_controller.go
generated: []
tests:
  - internal/controller/promotionstrategy_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - applyconfiguration.api.v1alpha1
  - internal.settings
  - internal.utils
  - internal.utils.ordercommitstatusgate
  - internal.types.conditions
  - internal.types.constants
  - internal.controller--core
  - internal.controller--changetransferpolicy
---

## Purpose

A `PromotionStrategy` (PS) declares an ordered list of environments (active branches) of one
GitRepository. This controller turns it into one `ChangeTransferPolicy` (CTP) per environment (created
and kept in sync with Server-Side Apply, owned by the PS), deletes CTPs for environments that were
removed or renamed, mirrors each CTP's status into `status.environments[i]`, inherits a not-ready
Ready condition from its CTPs, and — because SCMs send no webhooks for git-note pushes — nudges CTPs
whose view of the hydrator output lags their siblings'. All promotion logic (PRs, merging, gates,
history) lives in the CTP controller ([[internal.controller--changetransferpolicy]]) and other units;
most integration tests in this unit's test file exercise that whole system through the shared envtest
suite and only need this controller to create correct CTPs and mirror their status faithfully.

## Concepts

- **effective proposed dry SHA** of a CTP: `status.proposed.note.drySha` when `status.proposed.note`
  is non-nil and its `drySha` is non-empty; else `status.proposed.dry.sha`.
- **batch target** (newest effective dry SHA): among the given CTPs with a non-empty effective SHA,
  the effective SHA of the one with the latest `status.proposed.hydrated.commitTime`; the first such
  CTP in slice order wins unless a later one has a strictly later (`After`) commit time.
- **note-based hydrator PS**: a PS UID for which any reconcile ever saw a CTP with a non-empty
  `status.proposed.note.drySha`. Remembered for the process lifetime, per PS UID.
- **disagreement**: the pair (CTP effective SHA, batch target) for one CTP that is out of sync.
- **enqueue threshold**: minimum spacing between enqueues of one CTP and the retry-chain period;
  `enqueueThreshold` field when > 0, else `defaultEnqueueThreshold` (15s).

## API

```go
package controller

import (
	"context"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// defaultEnqueueThreshold is the production enqueue spacing / retry period (S2).
const defaultEnqueueThreshold = 15 * time.Second

// PromotionStrategyReconciler reconciles a PromotionStrategy object. The zero value of the
// unexported fields MUST be ready to use (tests build the struct with only EnqueueCTP and
// enqueueThreshold set and call enqueueOutOfSyncCTPs directly).
type PromotionStrategyReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	RESTMapper  meta.RESTMapper
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager

	// EnqueueCTP enqueues a CTP reconcile without modifying the CTP (CTPEnqueueFunc is declared by
	// the ChangeTransferPolicy unit: func(namespace, name string)). May be nil (then enqueues are no-ops).
	EnqueueCTP CTPEnqueueFunc

	// enqueueThreshold overrides defaultEnqueueThreshold when > 0. Set by tests (e.g. 500ms).
	enqueueThreshold time.Duration

	// Private state for S1–S4. The two fields below are how the original holds it; their names,
	// types, and any additional private fields (e.g. a map[client.ObjectKey]*state) are free,
	// provided the zero value works.
	enqueueStateMutex                    sync.Mutex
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

// Reconcile implements B1–B12.
func (r *PromotionStrategyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers field indexes and the controller (B13).
func (r *PromotionStrategyReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// enqueueOutOfSyncCTPs implements B20–B28 for one PS (identified by UID) and its CTPs.
// Called by Reconcile and directly by unit tests. Never blocks on timers.
func (r *PromotionStrategyReconciler) enqueueOutOfSyncCTPs(ctx context.Context, promotionStrategyUID types.UID, ctps []*promoterv1alpha1.ChangeTransferPolicy)

// calculateStatus rebuilds ps.Status.Environments from ctps (same length/order as
// ps.Spec.Environments) and inherits the Ready condition (B9–B10).
func (r *PromotionStrategyReconciler) calculateStatus(ps *promoterv1alpha1.PromotionStrategy, ctps []*promoterv1alpha1.ChangeTransferPolicy)
```

## Behavior

### Reconcile

- **B1** Status pattern: capture the start time and defer a function that, unless the deletion
  fast-path (B3) set a skip flag, calls `utils.HandleReconciliationResult(ctx, startTime, &ps,
  r.Client, r.Recorder, constants.PromotionStrategyControllerFieldOwner, &result, &err,
  &previousReady)` ([[internal.utils]]). That handler writes status by SSA and sets Ready: if
  Reconcile set a Ready condition in memory (B10) it is kept; otherwise Ready=True
  (`ReconciliationSuccess`); on a returned error Ready=False, reason `ReconciliationError`, message
  `Reconciliation failed: <err>`.
- **B2** Get the PS; NotFound → `ctrl.Result{}`, nil; other errors are returned wrapped.
- **B3** WHEN `deletionTimestamp` is set THEN return `ctrl.Result{}`, nil immediately and skip the
  deferred status write entirely (no status patch, no Ready event). The PS has no finalizer; CTPs are
  removed by Kubernetes garbage collection through their owner reference.
- **B4** `previousReady = utils.RemoveReadyCondition(&ps)`.
- **B5** Resolve the ordering gate: `gateKey, err := ordercommitstatusgate.Resolve(ctx, r.Client,
  r.RESTMapper, &ps)` ([[internal.utils.ordercommitstatusgate]]). Error → return
  `failed to resolve orderCommitStatusRef: %w`. (The resolver's messages contain
  `orderCommitStatusRef` and `was not found` for a missing gate object, and `promotionStrategyRef.name`
  when the gate points at another PS.) This happens **before** any CTP is created: a PS whose gate
  does not exist never gets CTPs (tests rely on this to own a CTP themselves). There is no watch on the gate
  kind (B13), so such a PS recovers only when the controller's rate limiter retries the failed reconcile, or a
  later PS/CTP event arrives; tests create the gate right after the PS so the early, short backoff steps pick it up.
- **B6** `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`; error returned.
- **B7** Upsert one CTP per `ps.Spec.Environments[i]`, in order, keeping the returned (server-applied)
  objects in a slice aligned with the environments (B14–B19). Error →
  `failed to create ChangeTransferPolicy for branch %q: %w`.
- **B8** Delete orphaned CTPs (B19). Error → `failed to cleanup orphaned ChangeTransferPolicies: %w`.
- **B9** Status environments (`calculateStatus`): build a new slice of length
  `len(ps.Spec.Environments)`; for each environment, start from the existing
  `ps.Status.Environments` entry with the same `Branch` (zero value when none — removed environments
  disappear, new ones start empty, order follows spec). Then for each i set `Branch =
  ctps[i].Spec.ActiveBranch`, `Active = ctps[i].Status.Active`, `Proposed = ctps[i].Status.Proposed`,
  `PullRequest = ctps[i].Status.PullRequest` (other fields such as `LastHealthyDryShas` are kept; if
  `LastHealthyDryShas` has more than 10 entries it is truncated to the first 10). Because the CTP keeps
  its `status.pullRequest` after the PullRequest object is deleted (merged/unknown outcome), the PS
  shows it too.
- **B10** Ready inheritance: `utils.InheritNotReadyConditionFromObjects(&ps,
  promoterConditions.ChangeTransferPolicyNotReady, ctps...)` — the first CTP by name whose Ready
  condition is missing, stale (observedGeneration ≠ generation) or not True makes the PS Ready
  condition non-True with reason `ChangeTransferPolicyNotReady` and a message carrying the CTP's
  reason and message (e.g. a CTP failing with `failed to get SHAs ...` surfaces that text). If all
  CTPs are ready, no condition is set and B1 yields Ready=True.
- **B11** Call `r.enqueueOutOfSyncCTPs(ctx, ps.UID, ctps)` after computing status (B20–B28).
- **B12** Return `ctrl.Result{RequeueAfter: d}` with `d =
  settings.GetRequeueDuration[promoterv1alpha1.PromotionStrategyConfiguration](ctx, r.SettingsMgr)`
  (error wrapped).

### Setup

- **B13** `SetupWithManager`, in order:
  1. Register a field index on `CommitStatus` named `.spec.sha` returning `[]string{cs.Spec.Sha}`
     (the CTP controller lists CommitStatuses with it; error `failed to set field index for
     .spec.sha: %w`).
  2. `RegisterGatePromotionStrategyRefFieldIndexes(ctx, mgr.GetFieldIndexer())`
     ([[internal.controller--core]]); its error is returned as is.
  3. `utils.RegisterControllerOwnerUIDFieldIndex(ctx, mgr.GetFieldIndexer(), &promoterv1alpha1.ChangeTransferPolicy{})`
     ([[internal.utils]]; registers the `utils.ControllerOwnerUIDField` index on CTPs, idempotent per indexer and
     type); error wrapped as `PromotionStrategy controller: %w`. B19 lists by this index, so it MUST be registered.
  4. Read rate limiter and max concurrent reconciles with
     `settings.GetRateLimiterDirect[PromotionStrategyConfiguration, ctrl.Request]` /
     `settings.GetMaxConcurrentReconcilesDirect[PromotionStrategyConfiguration]` (errors wrapped).
  5. `For(&PromotionStrategy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`,
     `Owns(&ChangeTransferPolicy{})` (any CTP change, including status, re-reconciles the owning PS),
     `WithOptions(controller.Options{MaxConcurrentReconciles, RateLimiter})`. No other watches.

### ChangeTransferPolicy upsert (B7)

- **B14** Name: `utils.ChangeTransferPolicyNameForEnvironment(ps.Name, env.Branch)` (equals
  `utils.KubeSafeUniqueName(utils.GetChangeTransferPolicyName(ps.Name, env.Branch))`); namespace = PS
  namespace.
- **B15** Effective active path: `env.ActivePath` if non-empty, else `ps.Spec.ActivePath`. Proposed
  branch: `env.Branch + "-next"`, then if the active path is non-empty `path.Join(that, activePath)`.
  E.g. `environment/staging` → `environment/staging-next`; with active path `apps/app-one` →
  `environment/staging-next/apps/app-one`.
- **B16** Spec applied (via `acv1alpha1` apply configurations):
  - `repositoryReference.name = ps.Spec.RepositoryReference.Name`;
  - `proposedBranch` (B15), `activeBranch = env.Branch`;
  - `activePath` only when non-empty;
  - `activeCommitStatuses`: keys of `env.ActiveCommitStatuses` then of `ps.Spec.ActiveCommitStatuses`
    (in that order, not deduplicated: the original sends a key that appears in both lists twice);
  - `proposedCommitStatuses`: keys of `env.ProposedCommitStatuses` then `ps.Spec.ProposedCommitStatuses`,
    then the gate key from B5 appended if non-empty and not already present (so the gate key, e.g.
    `dependents-successful`, is on every CTP even when the PS does not declare it); apart from that gate
    key check, env and PS keys are not deduplicated either;
  - both CTP lists are `listType=map` keyed by `key` in the CRD, so an apply that carries the same key
    twice (one key declared on both the environment and the PS) is rejected by the API server and
    surfaces as the B18 error (`failed to apply ChangeTransferPolicy ...`) → PS `Ready=False`. Within one
    level the PS CRD itself (also `listType=map`) already forbids duplicates. See Notes;
  - `autoMerge` only when `env.AutoMerge != nil` (copied value);
  - `pullRequest` only when `ps.Spec.PullRequest != nil`: an empty `PullRequestPolicySpec`, with
    `labels.expression = ps.Spec.PullRequest.Labels.Expression` when `Labels != nil`.
- **B17** Metadata applied: labels `utils.StampInstanceIDLabel(map{promoterv1alpha1.PromotionStrategyLabel:
  utils.KubeSafeLabel(ps.Name), promoterv1alpha1.EnvironmentLabel: utils.KubeSafeLabel(env.Branch)})`
  (adds the instance-id label when the controller runs with an instance ID); one owner reference
  {apiVersion `promoter.argoproj.io/v1alpha1`, kind `PromotionStrategy`, name, uid, controller=true,
  blockOwnerDeletion=true}.
- **B18** Apply with `r.Patch(ctx, ctp, utils.ApplyPatch{ApplyConfig: cfg},
  client.FieldOwner(constants.PromotionStrategyControllerFieldOwner), client.ForceOwnership)` into a
  bare object (name/namespace) and use the patched object (with its current status) for B9–B11. Error
  → `failed to apply ChangeTransferPolicy %q: %w`. The file `promotionstrategy_controller.go` MUST
  contain exactly one call expression `utils.StampInstanceIDLabel(...)` (a structural test counts it,
  with the utils package imported under the name `utils`).
- **B19** Orphans: list CTPs in the PS namespace with both
  `client.MatchingFields{utils.ControllerOwnerUIDField: string(ps.GetUID())}` (the controller-owner index from
  B13 step 3, so only CTPs this PS controls are visited) and label `PromotionStrategyLabel =
  utils.KubeSafeLabel(ps.Name)`; for each whose name is not one of the CTPs from B7 and that
  `metav1.IsControlledBy(ctp, ps)`: delete it (NotFound ignored; other error →
  `failed to delete orphaned ChangeTransferPolicy %q: %w`) and emit a `Normal` event on the PS,
  reason `constants.OrphanedChangeTransferPolicyDeletedReason`, action `CleaningOrphanedResources`,
  message `fmt.Sprintf(constants.OrphanedChangeTransferPolicyDeletedMessage, ctp.Name)`. A Delete that
  returns NotFound emits no event. List error → `failed to list ChangeTransferPolicies: %w`. CTPs not
  controlled by this PS are left alone. (The CTP's own finalizer logic then releases its PullRequests.)

### Out-of-sync CTP nudging (enqueueOutOfSyncCTPs)

- **B20** First, if any CTP in the slice has a non-empty proposed note dry SHA, remember the PS UID as
  note-based (never forgotten during the process). Then compute the batch target; if it is empty,
  return without enqueuing.
- **B21** For each CTP: it is **converged** when its effective SHA equals the target AND NOT (the PS
  UID is note-based AND the CTP's own proposed note dry SHA is empty). A converged CTP is marked
  converged (S3). Otherwise handle its disagreement (B22) with value (effective SHA, target).
- **B22** For an out-of-sync CTP (key = namespace/name), under the mutex: refresh its last-seen time;
  if the stored armed disagreement equals this disagreement, do nothing more (a retry chain is already
  running). Otherwise store it as the armed disagreement; then (outside the mutex) if the CTP was
  enqueued less than one threshold ago do **not** enqueue now, else enqueue it now (B24); in both
  cases start a retry chain (B23) for this disagreement.
- **B23** Retry chain: after one threshold, if the CTP's state still exists and its armed disagreement
  still equals the chain's disagreement, enqueue (B24) and schedule the next tick one threshold later;
  otherwise stop silently. Chains have no maximum length; they end only when the disagreement changes
  (a new chain replaces it), the CTP converges, or its state is swept (S4).
- **B24** Enqueue: record the enqueue time for the key, then call `r.EnqueueCTP(namespace, name)` if
  it is non-nil.
- **B25** There is no special case keyed on the number of environments. "Single-environment" means
  `len(ctps) == 1` in the call (the argument, not `ps.Spec.Environments`): that CTP's own effective SHA
  is the batch target, so it is converged by the SHA comparison and is enqueued only through the
  note-missing clause of B21 (PS UID remembered as note-based and this CTP's own note dry SHA empty,
  as in EX6's second call). A single CTP that has a note, or whose PS UID was never note-based, is
  never enqueued (EX1).
- **B26** Iteration order of enqueues within one call follows the slice order of `ctps`.
- **B27** A CTP with no state entry (never enqueued) counts as "not enqueued recently": its zero
  last-enqueue time is more than one threshold ago, so its first disagreement enqueues immediately.
  Retry-chain ticks (B23) enqueue unconditionally when they fire; they do not re-check the B22
  spacing. Disagreements are compared by value (the pair of SHAs), so a disagreement that changes
  A→B→A re-arms a fresh chain each time; an older chain whose value matches again simply keeps
  ticking alongside (both stop when the CTP converges).

## State and Concurrency

- **S1** Per-CTP enqueue state (last enqueue time, last seen time, armed disagreement), keyed by
  `client.ObjectKey`, lives in memory, is created lazily on first use, and is guarded by one mutex. The
  zero-value reconciler MUST work (lazy initialization).
- **S2** Thresholds: `defaultEnqueueThreshold = 15s`; tests set `enqueueThreshold` (500ms) and expect:
  immediate enqueue on first disagreement; no extra immediate enqueue for repeated identical calls;
  ≥4 delayed retries within ~5×threshold+slack while the disagreement persists; no further enqueues
  (beyond one tick already in flight) after convergence.
- **S3** Marking converged: if state exists, refresh last-seen and clear the armed disagreement to the
  zero value (this makes the running chain stop at its next tick). Does not enqueue.
- **S4** Cleanup: when the state map is first created, start a self-rescheduling hourly timer that
  deletes entries whose last-seen time is older than 1 hour.
- **S5** Retry timers run on their own goroutines (`time.AfterFunc` or equivalent); Reconcile and
  `enqueueOutOfSyncCTPs` never sleep or block on them. `EnqueueCTP` MUST NOT be called while holding
  the state mutex.

## Side Effects

- **X1** SSA create/update of CTPs (field owner `constants.PromotionStrategyControllerFieldOwner`,
  force ownership), deletes of orphaned CTPs, Events (`OrphanedChangeTransferPolicyDeleted`), PS
  status via the deferred handler, CTP enqueues via `EnqueueCTP`.

## Examples

Enqueue decisions (each row a fresh reconciler; CTPs in slice order; "newest" has the latest
hydrated commit time; notes shown as note.drySha, file as dry.sha):

- **EX1** [lonely: file abc123, note old123] → no enqueue (single environment).
- **EX2** [dev: file abc123 note newnote456 (older), prod: file abc123 note newnote456 (newest)] →
  none.
- **EX3** [lagging: abc123/abc123 (older), newest: abc123/newnote456] → `["lagging-ctp"]`.
- **EX4** [noteless: abc123/nil (older), newest: abc123/newnote456] → `["noteless-ctp"]`; two more
  identical calls → still `["noteless-ctp"]`.
- **EX5** [prd: abc123/nil (older), qal: abc123/abc123 (newest)] → `["prd-ctp"]` (note-based PS,
  prd has no note).
- **EX6** [prd: abc123/abc123, qal: abc123/abc123] → none; then call with only prd whose note is now
  nil, same PS UID → `["prd-ctp"]` (UID remembered).
- **EX7** [dev: abc123/nil, prd: abc123/nil] → none (PS never seen with notes). A different PS UID is
  unaffected by another UID being note-based.
- **EX8** [ctp-1 lagging, ctp-2 lagging, target] → `["ctp-1","ctp-2"]`; an immediate identical call
  adds nothing.
- **EX9** Call with [ctp-1 lagging, target] → `["ctp-1"]`; 100ms later call with [ctp-1, ctp-2
  lagging, target] → `["ctp-1","ctp-2"]` (ctp-1 already armed; ctp-2 fresh).
- **EX10** Lagging note changes within the threshold (old123 → older999), repeated 5 times → no
  immediate enqueue (rate limited), but the new chain delivers delayed enqueues.

## Freedom

- Data structures for the per-CTP state and the note-based UID set; log messages.
- Whether `calculateStatus`/upsert/cleanup are separate methods (only `calculateStatus` and
  `enqueueOutOfSyncCTPs` are named in API; `calculateStatus` may stay a method or become a function
  only if no other file uses it).
- Wording of wrapped errors beyond the prefixes given.

## Notes

- Large parts of `promotionstrategy_controller_test.go` are end-to-end tests of the whole promoter
  (CTP promotion, PR lifecycle, commit statuses, Argo CD commit statuses, DAG ordering gates,
  git-note hydrators, out-of-order hydration protection, restore interaction). They pass as long as
  this controller creates CTPs exactly as in B14–B18, mirrors status per B9, deletes orphans per B19,
  and nudges per B20–B26. The `upstreamsPending` truth tables call `buildDAG`, `upstreamsPending`
  and `buildUpstreamSnapshots`, which belong to the CTP unit.
- Held-out test helpers used by other units' tests. They are defined in
  `internal/controller/promotionstrategy_controller_test.go` (held out with this unit); other units'
  tests (and `suite_test.go`) call them, so a rewriter of this unit that wants to compile or vet the
  package before verification must provide stand-ins with exactly these signatures (imports:
  `v1 "k8s.io/api/core/v1"`, `promoterv1alpha1`):
  ```go
  // Builds (does not create) objects named <name>-<random>-{sec,scm,gr,ps} in namespace: a SCM Secret,
  // ScmProvider and GitRepository from the shared scmTarget, CommitStatuses "development-<gr>" and
  // "staging-<gr>" (phase pending), and a PS with environments development/staging/production whose
  // orderCommitStatusRef is {Group: promoter.argoproj.io, Kind: DependentsSuccessfulCommitStatus, Name: <ps name>}.
  // Returns the PS name first.
  func promotionStrategyResource(ctx context.Context, name, namespace string) (string, *v1.Secret, *promoterv1alpha1.ScmProvider, *promoterv1alpha1.GitRepository, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.CommitStatus, *promoterv1alpha1.PromotionStrategy)
  // Sets ps.Spec.OrderCommitStatusRef to {promoter.argoproj.io, DependentsSuccessfulCommitStatus, ps.Name}.
  func declareDependentsSuccessfulGate(ps *promoterv1alpha1.PromotionStrategy)
  // Creates (Expect Succeed) the DependentsSuccessfulCommitStatus named by orderCommitStatusRef.Name
  // (ps.Name when empty) with promotionStrategyRef ps.Name and key DependentsSuccessfulCommitStatusKey.
  func createDependentsSuccessfulCommitStatus(ctx context.Context, ps *promoterv1alpha1.PromotionStrategy)
  ```
  `argocdApplications`, `linearUpstreamsPending` and `testPromotionStrategyYAML` are used only by this
  unit's own tests.
- Original behaviour: Reconcile defers a closure (needed for the B3 skip flag) that calls
  `utils.HandleReconciliationResult`. Because `recover()` inside that function is then not called
  directly by the deferred function, it returns nil, so the panic recovery of [[internal.utils#B21]] is
  silently disabled for this controller (controller-runtime still recovers the panic, but no
  `Ready=False` status or event is written). Tests do not observe this. B1 keeps the closure; a rewrite
  MAY add its own `recover()` in the closure that converts a panic into `err` before calling the handler.
- Original behaviour: B16 does not deduplicate commit-status keys shared by an environment and the PS
  level, so such a PS fails to apply its CTPs (API server rejects the duplicate map key) instead of
  merging them.
- Original behaviour: the hourly sweep timer (S4) is never stopped; it lives as long as the process.
- The `PromotionStrategy commit status key validation` table in the test file (keys such as `argocd-health`,
  `soak.time`, `my_check`, `a--b`, `Deploy.Freeze`, `x` accepted; `env_`, `env-`, `-env`, `.env`, `my key`,
  `team/check` rejected as Invalid mentioning `spec.activeCommitStatuses[0].key`) is CRD validation from
  [[api.v1alpha1]] markers (keys must be valid label values), not behaviour of this controller.
- The `re-hydration without a new dry SHA` end-to-end specs (re-hydrated manifests and note-only advances wait
  on the proposed branch and open no PR until a manifest-changing dry commit promotes them) exercise the CTP
  unit; they use the shared suite helpers `rehydrateEnvironmentWithoutDryChange`, `gitShowPathAtRef`,
  `addNoteToEnvironment` ([[internal.controller--core]]). PullRequest names in this file are looked up as
  `scmTarget.prName(...)` directly (the helper already returns the object name).
- `DependentsSuccessfulCommitStatusKey` must stay `dependents-successful` (asserted; defined in
  [[api.v1alpha1]]).
