---
specmd: 1
id: internal.controller--core
title: Shared controller helpers (gate enqueue, gate field index, finalizer and event helpers) and the controller test suite
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/enqueue.go
  - internal/controller/event_utils.go
  - internal/controller/fieldindex.go
  - internal/controller/finalizer_utils.go
generated: []
tests:
  - internal/controller/suite_test.go
  - internal/controller/test_manager_test.go
  - internal/controller/enqueue_test.go
  - internal/controller/fieldindex_test.go
  - internal/controller/finalizer_utils_test.go
  - internal/controller/finalizer_secret_cache_test.go
  - internal/controller/cache_application_crd_test.go
  - internal/controller/instanceid_drift_test.go
  - internal/controller/instanceid_gate_added_test.go
  - internal/controller/instanceid_migration_test.go
  - internal/controller/scmtarget_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.types.constants
  - internal.metrics
  - internal.settings
  - internal.cache
  - internal.utils
---

## Purpose

Small helpers shared by every reconciler in package `controller`:

- a generic watch handler that maps a `PromotionStrategy` event to reconcile requests for every
  commit-status *gate* object in the same namespace whose `spec.promotionStrategyRef.name` names it;
- reflection-based discovery of those gate kinds and the field index (`.spec.promotionStrategyRef.name`)
  the handler queries (also used by [[internal.apiserver]] and [[internal.controller--promotionstrategy]]);
- finalizer helpers for Secrets referenced by SCM providers and for resources that must not be deleted
  while dependents exist ([[internal.controller--scmprovider]], [[internal.controller--clusterscmprovider]],
  [[internal.controller--gitrepository]]);
- the `CommitStatusPhaseChanged` event helper used by gate controllers;
- the controller-instance-ID stability check every reconciler runs after its Get.

This unit also owns the shared Ginkgo/envtest scaffolding of the package (`suite_test.go`,
`test_manager_test.go`): it starts envtest, a git HTTP server, the fake SCM, and wires every reconciler
of the package. Those test files are not re-implemented; they constrain the public shape of other units
(see Notes).

## Concepts

- **gate kind**: a promoter API kind (group/version `promoter.argoproj.io/v1alpha1`) whose kind name
  ends in `CommitStatus`, is not a `...List`, and whose `Spec` struct has a field named
  `PromotionStrategyRef`. With the current API these are exactly `ArgoCDCommitStatus`,
  `DependentsSuccessfulCommitStatus`, `GitCommitStatus`, `ScheduledCommitStatus`, `TimedCommitStatus`,
  `WebRequestCommitStatus`. `CommitStatus`, `RestoreActiveCommit`, `PromotionStrategy`,
  `ChangeTransferPolicy`, `PullRequest`, `GitRepository` are not gate kinds.
- **dependents**: names of objects that still reference a resource being deleted; returned by a
  caller-supplied callback.

## API

```go
package controller

import (
	"context"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// ---- enqueue.go ----

// EnqueueCommitStatusGatesForPromotionStrategy lists GateList objects in ps.Namespace whose
// PromotionStrategyRefField index equals ps.Name and returns one request per item.
func EnqueueCommitStatusGatesForPromotionStrategy[
	GateList any,
	GateListPtr interface {
		*GateList
		client.ObjectList
	},
](ctx context.Context, c client.Client, ps *promoterv1alpha1.PromotionStrategy) []reconcile.Request

// CommitStatusGatePromotionStrategyWatchHandler is used as
// Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[XCommitStatusList](r.Client)).
func CommitStatusGatePromotionStrategyWatchHandler[
	GateList any,
	GateListPtr interface {
		*GateList
		client.ObjectList
	},
](c client.Client) handler.EventHandler

// ---- event_utils.go ----

func emitCommitStatusPhaseChangedEvent(recorder events.EventRecorder, obj client.Object, key, branch, previousPhase, phase string)

// ---- fieldindex.go ----

const PromotionStrategyRefField = ".spec.promotionStrategyRef.name"

func GateCommitStatusKinds() []client.Object
func PromotionStrategyRefName(obj client.Object) string
func PromotionStrategyRefIndexValues(rawObj client.Object) []string
func RegisterGatePromotionStrategyRefFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error

// internal helpers (names recommended, not required)
func discoverPromotionStrategyRefGateKinds(scheme *runtime.Scheme) []client.Object
func typeHasPromotionStrategyRef(t reflect.Type) bool

// ---- finalizer_utils.go ----

func ensureSecretFinalizerForProvider(ctx context.Context, c client.Client, secretNamespace string, secretName string, finalizer string) error
func removeSecretFinalizerForProvider(ctx context.Context, c client.Client, secretNamespace string, secretName string, finalizer string, checkOtherProviders func() (bool, error)) error
func removeUnreferencedSecretFinalizers(ctx context.Context, c client.Client, secretNamespace string, finalizer string, referenced map[string]bool) error
func handleResourceFinalizerWithDependencies(ctx context.Context, c client.Client, recorder events.EventRecorder, obj client.Object, finalizer string, resourceType string, checkDependencies func() ([]string, error)) (deleted bool, err error)
func ensureControllerInstanceIDStable(ctx context.Context, settingsMgr *settings.Manager) error

// internal helpers (names recommended, not required)
func patchSecretFinalizers(ctx context.Context, c client.Client, secret *v1.Secret, mutate func(*v1.Secret) bool) error
func formatDependentResourceError(obj client.Object, resourceType string, dependents []string) string
```

## Behavior

### Gate enqueue

- **B1** `EnqueueCommitStatusGatesForPromotionStrategy` MUST list a new `GateListPtr` with
  `client.InNamespace(ps.Namespace)` and `client.MatchingFields{PromotionStrategyRefField: ps.Name}`.
  If List fails it MUST log the error and return `nil`.
- **B2** It MUST extract items with `meta.ExtractList` (on failure: log, return `nil`) and return one
  `reconcile.Request{NamespacedName: client.ObjectKeyFromObject(item)}` per item, in list order. Items
  that do not implement `client.Object` are skipped silently (cannot happen for promoter list types). When
  nothing matches it returns an empty (non-nil or nil) slice; callers only test emptiness.
- **B3** `CommitStatusGatePromotionStrategyWatchHandler` MUST return
  `handler.EnqueueRequestsFromMapFunc(...)` whose map function returns `nil` for objects that are not
  `*PromotionStrategy` and otherwise delegates to B1 with the same type parameters.

### Gate kinds and field index

- **B4** `GateCommitStatusKinds` MUST compute the gate kinds once per process (`sync.Once`) from a fresh
  `runtime.Scheme` with `promoterv1alpha1.AddToScheme` (a failure panics, via `utilruntime.Must`;
  `SchemeGroupVersion` and `GroupVersion` are the same value in [[api.v1alpha1]], either may be used):
  iterate `scheme.KnownTypes(SchemeGroupVersion)`,
  keep kinds per the **gate kind** definition (pointer-to-struct dereferenced; `Spec` may be a struct or
  pointer-to-struct), sort by kind name ascending, and instantiate a zero object of each type.
- **B5** Every call MUST return a new slice of `DeepCopyObject()` copies so callers cannot mutate the
  cached objects. A registered type that does not implement `client.Object` is a programming error
  (panic).
- **B6** `PromotionStrategyRefName(obj)` MUST return `obj.Spec.PromotionStrategyRef.Name` via
  reflection for any object whose type has that field (gate kinds, and also e.g. RestoreActiveCommit),
  and `""` for a nil interface, a nil pointer, or a type without the field (e.g. `*PromotionStrategy`),
  or when `Name` is missing or not a string. Every current API type has a struct-valued `Spec` and a
  struct-valued `PromotionStrategyRef`; the original reads through them with `FieldByName` and would
  panic on a pointer-valued `Spec`/`PromotionStrategyRef`. No such type exists, so behaviour for
  pointer fields (including a nil pointer `Spec`) is free.
- **B7** `PromotionStrategyRefIndexValues(obj)` MUST return `[]string{name}` when B6 gives a non-empty
  name, else `nil`.
- **B8** `RegisterGatePromotionStrategyRefFieldIndexes` MUST call
  `indexer.IndexField(ctx, obj, PromotionStrategyRefField, PromotionStrategyRefIndexValues)` for each
  object of `GateCommitStatusKinds()` and return the first error wrapped as
  `"failed to set field index %s for %T: %w"` (field, object, err).

### Commit status phase event

- **B9** `emitCommitStatusPhaseChangedEvent` MUST do nothing when `previousPhase == phase`. Otherwise an
  empty `previousPhase` is replaced by `constants.CommitStatusNoPreviousPhase`, and it MUST call
  `recorder.Eventf(obj, nil, type, constants.CommitStatusPhaseChangedReason, "EvaluatingCommitStatus",
  constants.CommitStatusPhaseChangedMessage, key, branch, previousPhase, phase)` where `type` is
  `"Warning"` if `phase == "failure"` and `"Normal"` otherwise.

### Secret finalizers (SCM provider credentials)

- **B10** `patchSecretFinalizers` MUST deep-copy the secret, apply `mutate`; if `mutate` returns false it
  returns nil without any API call; otherwise it MUST send a JSON merge patch
  (`client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})`). It MUST NOT use
  `Update`: the manager cache strips Secret `data` (see [[internal.cache]]), and an Update from a
  cached object would erase keys such as `token` and `unrelated-key`. The error is returned unwrapped.
- **B11** `ensureSecretFinalizerForProvider`: Get the Secret; NotFound → return nil; other error →
  `"failed to get Secret: %w"`. If the Secret has a deletion timestamp, return nil. Otherwise add the
  finalizer through B10 (no-op if present); error → `"failed to add finalizer to Secret: %w"`.
- **B12** `removeSecretFinalizerForProvider`: Get as in B11 (same NotFound/err handling). If the finalizer
  is absent return nil without calling `checkOtherProviders`. Call `checkOtherProviders`; error →
  `"failed to check for other providers: %w"`; `true` → return nil (secret still in use). Otherwise
  remove the finalizer through B10; error → `"failed to remove finalizer from Secret: %w"`.
- **B13** `removeUnreferencedSecretFinalizers`: List Secrets in `secretNamespace` (error →
  `"failed to list Secrets: %w"`). For every Secret whose name is not `true` in `referenced` and that
  carries `finalizer`, call B12 with a callback returning `(false, nil)`; each collected error is B12's
  error as returned (no extra per-Secret wrap). A failure on one Secret MUST be
  logged and collected, and processing MUST continue with the remaining Secrets; the result is
  `errors.Join` of the collected errors (nil when none), so the joined message contains each underlying
  error text.

### Finalizers with dependents

- **B14** `handleResourceFinalizerWithDependencies`, object not being deleted: add `finalizer`; if it was
  already present return `(false, nil)` without an API call; else `c.Update(obj)` once (error →
  `"failed to add finalizer: %w"`) and return `(false, nil)`.
- **B15** Being deleted without the finalizer: return `(false, nil)`.
- **B16** Being deleted with the finalizer: call `checkDependencies` (error →
  `(false, "failed to check for dependent resources: %w")`). If it returns names: sort them (the
  original sorts the returned slice in place with `slices.Sort`; sorting a copy is equivalent), build the
  message with `formatDependentResourceError` (L1), emit
  `recorder.Eventf(obj, nil, "Warning", "DeletionBlocked", "Deletion", msg)`, set the gauge
  `metrics.FinalizerDependentCount.WithLabelValues(resourceType, obj.GetName(), obj.GetNamespace())` to
  the number of dependents, and return `(true, errors.New(msg))`.
- **B17** With no dependents: remove the finalizer and `c.Update(obj)` (error →
  `(true, "failed to remove finalizer: %w")`), then `DeleteLabelValues` the same gauge series and return
  `(true, nil)`.

### Instance ID

- **B18** `ensureControllerInstanceIDStable` MUST call `settingsMgr.EnsureInstanceIDStable(ctx)` and wrap
  a failure as `"controller instance ID is not stable: %w"`. Every reconciler calls it right after its
  Get/finalizer handling and returns the error, so its Ready condition becomes False with a message
  containing the settings error (which contains `drifted since startup` when the instance ID changed).

## Literals

- **L1** Dependent message: resource id is `"<resourceType> <namespace>/<name>"`, or
  `"<resourceType> <name>"` when the namespace is empty. One dependent:
  `"<id> still has dependent resource: <first>"`. More: `"<id> still has dependent resource <first> and
  <n-1> more"` where `<first>` is the lexicographically smallest name.
- **L2** Event reason `DeletionBlocked`, action `Deletion`; phase event action `EvaluatingCommitStatus`. Event types are the
  string literals `"Normal"` and `"Warning"` (equal to `corev1.EventTypeNormal`/`EventTypeWarning`; either form is fine).

## State and Concurrency

- **S1** The gate kind list is computed once and shared; returned objects are always fresh copies, so
  `GateCommitStatusKinds` is safe for concurrent use.
- **S2** Secret finalizer patches use optimistic locking and are not retried; a conflict surfaces as an
  error to the calling reconciler, which requeues.

## Side Effects

- **X1** Kubernetes API: Secret Get/List/Patch (B10–B13), Update of the finalized object (B14–B17),
  events through the given recorder, and the `FinalizerDependentCount` Prometheus gauge.

## Examples

- **EX1** A `ScheduledCommitStatus` `ns/gate-a` with `spec.promotionStrategyRef.name: ps1` and one in
  another namespace: `EnqueueCommitStatusGatesForPromotionStrategy[ScheduledCommitStatusList](ctx, c, ps1)`
  with `ps1` in `ns` returns only `ns/gate-a`.
- **EX2** Secrets `a-stuck`, `b-ok` (both with the finalizer, both unreferenced) where patching `a-stuck`
  fails with "simulated update failure": the call returns an error containing that text and `b-ok` has
  lost the finalizer.
- **EX3** Deleting GitRepository `default/repo` with dependents `ctp-b`, `ctp-a`:
  error/event `GitRepository default/repo still has dependent resource ctp-a and 1 more`.

## Freedom

- Internal helper names (`patchSecretFinalizers`, `formatDependentResourceError`,
  `discoverPromotionStrategyRefGateKinds`, `typeHasPromotionStrategyRef`) and log text are free.
- Whether B2 returns `nil` or an empty slice for zero matches is free.

## Notes

- Shared test scaffolding (owned here, restored verbatim during rewrites) relies on other units'
  public shapes: reconciler structs with exported fields `Client`, `Scheme`, `Recorder`, `SettingsMgr`;
  `EnqueueCTP` only on `PromotionStrategyReconciler` (the CommitStatus reconciler and the gate reconcilers
  — Timed, Git, WebRequest, Scheduled, DependentsSuccessful, ArgoCD — have no `EnqueueCTP` field and are built
  without one); `EnqueuePR`/`EnqueueCTPH` and the unexported field
  `legacyPullRequestNameOnly func(*promoterv1alpha1.ChangeTransferPolicy) bool` on
  `ChangeTransferPolicyReconciler` (the suite sets it to report CTPs whose UID is stored in the test variable
  `legacyPullRequestNamePolicies sync.Map`; see [[internal.controller--changetransferpolicy]]);
  `GetEnqueueFunc()` on the PR, CTPH and CTP reconcilers, and `SetupWithManager(ctx, mgr)` on all of
  them; package-level test variables `enqueueCTP CTPEnqueueFunc` and `managerClient client.Client` (the suite
  manager's cache-backed client, carrying every registered field index; specs use it to call a reconciler
  directly) are declared in the tests. Reconciler wiring order in the suite: PullRequest,
  ChangeTransferPolicyHistory, ChangeTransferPolicy, then the rest. `startPartitionedManager` builds a
  ChangeTransferPolicyReconciler with `EnqueuePR` and `EnqueueCTPH` nil, so implementations must tolerate nil
  enqueue funcs.
- Shared test helpers in `suite_test.go` / `scmtarget_test.go` called by other units' tests (signatures as
  declared there):
  ```go
  // Starts an envtest control plane with the given CRD directories, retrying up to envtestStartAttempts (3)
  // fresh control planes; fails the spec if none starts.
  func startTestEnv(crdPaths ...string) (*envtest.Environment, *rest.Config)
  // makeChangeAndHydrateRepo = makeChangeAndHydrateRepoWithReferences(..., defaultHydratorReferences()).
  func makeChangeAndHydrateRepo(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string) (string, string)
  func makeChangeAndHydrateRepoWithReferences(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string, references []promoterv1alpha1.RevisionReference) (string, string)
  // Same, with hydrator.metadata references {Commit: {Sha: "not-a-valid-sha", RepoURL: "ftp://invalid.example.com/repo", Subject: "Bad ref"}}.
  func makeChangeAndHydrateRepoWithBadHydratorReferences(gitPath string, repo *promoterv1alpha1.GitRepository, dryCommitMessage string, hydratedCommitMessage string) (string, string)
  func defaultHydratorReferences() []promoterv1alpha1.RevisionReference
  func badHydratorReferences() []promoterv1alpha1.RevisionReference
  // Pushes a new hydrated commit on branch that writes relPath=content but keeps hydrator.metadata (same dry
  // SHA), adds a git note for that dry SHA, sends a push webhook; returns the new hydrated SHA.
  func rehydrateEnvironmentWithoutDryChange(ctx context.Context, gitPath, branch, relPath, content string) (hydratedSha string, err error)
  // scmTarget.prName returns the PullRequest object name utils.PullRequestName(gitRepo, proposed, active)
  // (already kube-safe; callers no longer wrap it in KubeSafeUniqueName).
  func (t *scmTestTarget) prName(gitRepo *promoterv1alpha1.GitRepository, proposed, active string) string
  // Forks parent on the GitHub scmserver into "<parent name>-fork" under the same owner (GitHub only),
  // registers the webhook, deletes it via DeferCleanup.
  func (t *scmTestTarget) newFork(ctx context.Context, parent testRepo) testRepo
  ```
- `instanceid_drift_test.go` covers every reconciled kind including `DependentsSuccessfulCommitStatus`
  (whose PromotionStrategy does not exist): each must report `Ready=False` from B18 on instance-ID drift.
- `cache_application_crd_test.go` asserts the host cache's `ByObject` entry for Argo CD Applications has a
  non-nil `Transform` (managedFields stripped, [[internal.cache]]) and starts its CRD-less control plane with
  `startTestEnv`.
- `instanceid_gate_added_test.go` requires every `GateCommitStatusKinds()` kind to be listed in
  `promotercache.PartitionedObjects` ([[internal.cache]]).
- `scmtarget_test.go` expects a controller-merged PR on the fake SCM to produce a merge commit authored
  `GitOps Promoter` with a subject containing `Promote` and a body containing
  `This commit promotes changes to` ([[internal.scms.fake]]).
