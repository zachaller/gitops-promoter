---
specmd: 1
id: internal.controller--gitrepository
title: GitRepository controller (finalizer guarding referencing PullRequests)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/gitrepository_controller.go
generated: []
tests:
  - internal/controller/gitrepository_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.controller--core
  - internal.settings
  - internal.utils
  - internal.types.constants
---

## Purpose

The GitRepository reconciler does no git work. Its only job is lifecycle: it puts a finalizer on
every GitRepository and, when a GitRepository is deleted, holds that finalizer until no PullRequest
in the same namespace references the repository any more. Status is written only through the shared
deferred Server-Side-Apply handler (`utils.HandleReconciliationResult`), which sets the `Ready`
condition.

## Concepts

- **referencing PullRequest**: a `PullRequest` in the GitRepository's namespace whose
  `spec.repositoryReference.name` equals the GitRepository name. A PullRequest that is terminating
  (has a `deletionTimestamp`) but still exists in the API **is still referencing**.
- **core finalizer helper**: `handleResourceFinalizerWithDependencies` in
  [[internal.controller--core]] (file `finalizer_utils.go`, not part of this unit; it is present in
  the rewrite workspace). It adds the finalizer, blocks deletion while dependents exist (event
  `DeletionBlocked`, gauge `promoter_finalizer_dependent_resources`, error
  `<Type> <ns>/<name> still has dependent resource: <first>` / `... resource <first> and <n> more`),
  and removes the finalizer with `Update` when none remain.

## API

```go
package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// GitRepositoryReconciler reconciles a GitRepository object.
// Constructed by cmd/main.go and the test suite with exactly these four fields.
type GitRepositoryReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=pullrequests,verbs=get;list;watch

// Reconcile handles one GitRepository (B1–B6).
func (r *GitRepositoryReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B7, B8).
func (r *GitRepositoryReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// handleFinalizer adds/holds/removes GitRepositoryFinalizer; returns deleted=true when the object
// is being deleted (whether or not deletion is still blocked) (B4, B5).
func (r *GitRepositoryReconciler) handleFinalizer(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository) (bool, error)

// enqueueGitRepositoryForPullRequest maps a PullRequest to its GitRepository request (B8).
func (r *GitRepositoryReconciler) enqueueGitRepositoryForPullRequest(_ context.Context, obj client.Object) []reconcile.Request
```

## Behavior

- **B1** Reconcile MUST register, before anything else that can fail, a deferred call to
  `utils.HandleReconciliationResult(ctx, startTime, &gitRepo, r.Client, r.Recorder,
  constants.GitRepositoryControllerFieldOwner, &result, &err, &previousReady)` where `previousReady`
  is a `*metav1.Condition` variable filled in by B6. All status writes happen through this handler
  (it sets `Ready=True` on success and `Ready=False` with message `Reconciliation failed: <err>` on
  error). The reconciler MUST NOT write status itself.
- **B2** WHEN the GitRepository is not found THEN return `ctrl.Result{}` and nil error. Any other
  Get error → error wrapping it (`failed to get GitRepository: %w`).
- **B3** After a successful Get, call `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`
  ([[internal.controller--core]]); on error return it unchanged.
- **B4** Then call `handleFinalizer`. It MUST delegate to `handleResourceFinalizerWithDependencies(ctx,
  r.Client, r.Recorder, gitRepo, promoterv1alpha1.GitRepositoryFinalizer, "GitRepository",
  checkDependencies)` where `checkDependencies` lists **all** PullRequests in the GitRepository's
  namespace (`client.InNamespace`) and returns the names of those whose
  `spec.repositoryReference.name == gitRepo.Name`. PullRequests with a deletionTimestamp MUST NOT be
  excluded (the test holds a PullRequest in terminating state with a foreign finalizer and requires
  the GitRepository to stay, with its finalizer, for at least 5 s). A list error → error
  `failed to list PullRequests: %w`.
- **B5** WHEN `handleFinalizer` returns an error OR `deleted == true` THEN Reconcile returns
  `ctrl.Result{}` with that error (nil when deletion completed) without doing anything else.
- **B6** Otherwise set `previousReady = utils.RemoveReadyCondition(&gitRepo)` (after finalizer
  handling, so the finalizer `Update` cannot re-introduce a stale Ready condition) and return
  `ctrl.Result{}`, nil. No requeue.
- **B7** `SetupWithManager` builds the controller with
  `ctrl.NewControllerManagedBy(mgr).For(&GitRepository{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`
  and the PullRequest watch of B8; a builder error → `failed to create controller: %w`. No explicit
  `Named(...)` (default name).
- **B8** The controller MUST watch `PullRequest` objects with
  `handler.EnqueueRequestsFromMapFunc(r.enqueueGitRepositoryForPullRequest)` and a predicate that
  passes **only Delete events** (Create/Update/Generic → false). The map function returns
  `{Namespace: pr.Namespace, Name: pr.Spec.RepositoryReference.Name}`; it returns nil for a non-
  PullRequest object or an empty repository reference name. This makes a blocked GitRepository
  deletion finish promptly once the last referencing PullRequest leaves the API (the blocked
  reconcile otherwise only retries with error backoff).

## Errors

- **E1** Blocked deletion is reported as a reconcile error whose text comes from the core helper,
  e.g. `GitRepository default/foo still has dependent resource: foo`; it surfaces in the `Ready`
  condition message via B1. Wording of the other wrapped errors is free.

## Literals

| Item | Value |
|---|---|
| Finalizer | `promoterv1alpha1.GitRepositoryFinalizer` = `gitrepository.promoter.argoproj.io/finalizer` |
| SSA field owner | `constants.GitRepositoryControllerFieldOwner` = `promoter.argoproj.io/gitrepository-controller` |
| resourceType passed to the core helper | `GitRepository` |

## Side Effects

- **X1** `Update` of the GitRepository to add/remove its finalizer (via the core helper).
- **X2** While deletion is blocked: Warning event `DeletionBlocked` on the GitRepository and the
  `promoter_finalizer_dependent_resources{resource_type="GitRepository",...}` gauge (core helper).

## Examples

- **EX1** Given GitRepository `r` and PullRequest `p` (repositoryReference `r`) with an extra foreign
  finalizer, when `p` is deleted (terminating) and then `r` is deleted, `r` MUST keep
  `GitRepositoryFinalizer` and exist; once the foreign finalizer is removed and `p` disappears, `r`
  MUST be deleted (driven by the Delete watch of B8).

## Freedom

- Log messages and wording of wrapped errors (except the core helper's blocked-deletion message).
- Whether the dependency check is an inline closure or a method.

## Notes

- The test file also asserts that `testdata/GitRepository.yaml` strictly unmarshals into
  `GitRepository`; that depends on [[api.v1alpha1]], not on this unit.
