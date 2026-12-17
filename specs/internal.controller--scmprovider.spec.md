---
specmd: 1
id: internal.controller--scmprovider
title: ScmProvider controller (finalizers on the provider and its Secret)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/scmprovider_controller.go
generated: []
tests:
  - internal/controller/scmprovider_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.controller--core
  - internal.settings
  - internal.utils
  - internal.types.constants
---

## Purpose

The ScmProvider reconciler manages lifecycle only: it keeps a finalizer on every namespaced
`ScmProvider` so it cannot disappear while a GitRepository references it, and it keeps a finalizer on
the `Secret` named by `spec.secretRef` so the credentials cannot be deleted while a provider uses
them. It also releases the Secret finalizer when the provider stops referencing a Secret (secretRef
changed) or is deleted. Status is written only by the shared deferred SSA handler. The sibling
[[internal.controller--clusterscmprovider]] is the cluster-scoped twin.

## Concepts

- **referencing GitRepository**: a GitRepository in the provider's namespace with
  `spec.scmProviderRef.name == provider.Name` **and** `spec.scmProviderRef.kind == "ScmProvider"`
  (`promoterv1alpha1.ScmProviderKind`, compared literally: an empty kind does not match; the CRD
  defaults an omitted kind to `ScmProvider`, so stored objects never carry `""`). Terminating
  GitRepositories that still exist count.
- **core helpers** (file `finalizer_utils.go`, owned by [[internal.controller--core]], present in the
  rewrite workspace; use them, do not re-implement):
  - `handleResourceFinalizerWithDependencies(ctx, c, recorder, obj, finalizer, resourceType, checkDependencies) (deleted bool, err error)`
    — adds the finalizer with `Update` when missing (returns false,nil); when the object is being
    deleted and still has the finalizer: dependents → `DeletionBlocked` event, gauge, returns
    `(true, error "<Type> <ns>/<name> still has dependent resource: ...")`; no dependents → removes
    the finalizer with `Update` and returns `(true, nil)`.
  - `ensureSecretFinalizerForProvider(ctx, c, secretNamespace, secretName, finalizer) error` — Get
    the Secret; NotFound or terminating → nil (skip); else add the finalizer with a single merge
    `Patch` (optimistic lock).
  - `removeSecretFinalizerForProvider(ctx, c, secretNamespace, secretName, finalizer, checkOtherProviders func() (bool, error)) error`
    — Get the Secret (NotFound → nil); finalizer absent → nil; `checkOtherProviders()` true → keep;
    else remove with a single merge `Patch`. Errors are wrapped
    (`failed to remove finalizer from Secret: %w`).
  - `removeUnreferencedSecretFinalizers(ctx, c, secretNamespace, finalizer, referenced map[string]bool) error`
    — lists Secrets in the namespace and removes `finalizer` from every Secret not in `referenced`.
  Secrets MUST only be written with `Patch` (never `Update`): the cached Secret is stripped of data
  keys, and the held-out test intercepts `Patch` on Secrets to inject failures.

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

// ScmProviderReconciler reconciles a ScmProvider object.
// Constructed with these four fields by cmd/main.go and the test suite; a unit test constructs it
// with only Client and Recorder (SettingsMgr nil) and calls handleFinalizer directly, so
// handleFinalizer MUST NOT touch SettingsMgr.
type ScmProviderReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=scmproviders/finalizers,verbs=update
//+kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;patch

// Reconcile handles one ScmProvider (B1–B8).
func (r *ScmProviderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B10).
func (r *ScmProviderReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// handleFinalizer runs the deletion/finalizer logic of B4–B5. Returns deleted=true when the
// provider is being deleted (blocked or completed). Called directly by a unit test with a fake client.
func (r *ScmProviderReconciler) handleFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) (bool, error)

// ensureSecretFinalizer adds ScmProviderSecretFinalizer to the referenced Secret (B7).
func (r *ScmProviderReconciler) ensureSecretFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error

// removeSecretFinalizer releases ScmProviderSecretFinalizer from the referenced Secret unless
// another ScmProvider in the namespace references the same Secret (B9).
func (r *ScmProviderReconciler) removeSecretFinalizer(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error

// removeStaleSecretFinalizers releases the Secret finalizer from Secrets no ScmProvider in the
// namespace references any more (B8).
func (r *ScmProviderReconciler) removeStaleSecretFinalizers(ctx context.Context, scmProvider *promoterv1alpha1.ScmProvider) error

// enqueueScmProviderForGitRepository maps a deleted GitRepository to its ScmProvider (B10).
func (r *ScmProviderReconciler) enqueueScmProviderForGitRepository(_ context.Context, obj client.Object) []reconcile.Request
```

## Behavior

- **B1** Reconcile MUST first register a deferred
  `utils.HandleReconciliationResult(ctx, startTime, &scmProvider, r.Client, r.Recorder,
  constants.ScmProviderControllerFieldOwner, &result, &err, &previousReady)`; all status (the
  `Ready` condition) is written by it. The reconciler MUST NOT write status itself.
- **B2** Get the ScmProvider; NotFound → `ctrl.Result{}`, nil. Other errors →
  `failed to get ScmProvider: %w`.
- **B3** Call `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`; return its error unchanged.
- **B4** Call `handleFinalizer`; WHEN it returns an error or `deleted == true` THEN return
  `ctrl.Result{}` with that error immediately.
- **B5** `handleFinalizer` with `checkDependencies` = list GitRepositories in the provider's
  namespace (`failed to list GitRepositories: %w` on error) and return the names of referencing
  GitRepositories (see Concepts). Order of operations, which a test checks with a fake client:
  1. GIVEN the provider has a deletionTimestamp AND still carries `ScmProviderFinalizer`:
     run `checkDependencies` (error → `failed to check for dependent resources: %w`, return
     `(false, err)`); WHEN there are **no** dependents THEN call `removeSecretFinalizer` FIRST; WHEN
     that fails THEN return `(false, error wrapping it)` (e.g. prefix
     `failed to remove Secret finalizer: `) **without** touching the provider's own finalizer — the
     underlying Patch error text (e.g. `simulated update failure`) MUST be preserved in the chain.
  2. Then delegate to `handleResourceFinalizerWithDependencies(ctx, r.Client, r.Recorder,
     scmProvider, promoterv1alpha1.ScmProviderFinalizer, "ScmProvider", checkDependencies)` and
     return its result. With no dependents this removes the provider finalizer (via `Update`), so
     the API server deletes the provider.
  Rationale: once the provider's finalizer list is empty the object is gone and nothing would retry
  the Secret cleanup.
- **B6** After `handleFinalizer` returns `(false, nil)`: `previousReady = utils.RemoveReadyCondition(&scmProvider)`.
- **B7** Then `ensureSecretFinalizer`: when `spec.secretRef` is nil do nothing; else call
  `ensureSecretFinalizerForProvider(ctx, r.Client, provider.Namespace, spec.secretRef.name,
  promoterv1alpha1.ScmProviderSecretFinalizer)`. Error → `failed to ensure Secret finalizer: %w`
  (this prefix is added in Reconcile; the helper returns the core helper's error unwrapped).
- **B8** Then `removeStaleSecretFinalizers`: list ScmProviders in the provider's namespace
  (`failed to list ScmProviders: %w`), build the set of all `spec.secretRef.name` values (non-nil
  refs), and call `removeUnreferencedSecretFinalizers(ctx, r.Client, provider.Namespace,
  ScmProviderSecretFinalizer, referenced)`. Error → `failed to remove stale Secret finalizers: %w`
  (added in Reconcile around both the List error and the core helper's error, so a List failure
  reads `failed to remove stale Secret finalizers: failed to list ScmProviders: <err>`).
  Effect (tested): after `spec.secretRef` changes from Secret A to Secret B, B gains and A loses
  `scmprovider.promoter.argoproj.io/secret-finalizer`. Return `ctrl.Result{}`, nil (no requeue).
- **B9** `removeSecretFinalizer`: when `spec.secretRef` is nil → nil. Else call
  `removeSecretFinalizerForProvider(ctx, r.Client, provider.Namespace, spec.secretRef.name,
  ScmProviderSecretFinalizer, checkOtherProviders)` where `checkOtherProviders` lists ScmProviders in
  the namespace and returns true if any provider **other than this one (by name)** has a non-nil
  secretRef with the same name.
- **B10** `SetupWithManager`: `For(&ScmProvider{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`,
  and `Watches(&GitRepository{}, handler.EnqueueRequestsFromMapFunc(r.enqueueScmProviderForGitRepository),
  <predicate passing only Delete events>)`. No `Named(...)`. Builder error →
  `failed to create controller: %w`. The map function returns
  `[{Namespace: repo.Namespace, Name: repo.Spec.ScmProviderRef.Name}]` only when the object is a
  GitRepository, the ref name is non-empty and the ref kind is `ScmProviderKind`; otherwise nil.

## Errors

- **E1** Deletion blocked by GitRepositories: error from the core helper, e.g.
  `ScmProvider default/p still has dependent resource: repo1` (surfaces in `Ready` message). The
  provider keeps `ScmProviderFinalizer` until the last referencing GitRepository has left the API
  (terminating ones still block).
- **E2** Secret Patch failures propagate (wrapped) so the workqueue retries.

## Literals

| Item | Value |
|---|---|
| Provider finalizer | `promoterv1alpha1.ScmProviderFinalizer` = `scmprovider.promoter.argoproj.io/finalizer` |
| Secret finalizer | `promoterv1alpha1.ScmProviderSecretFinalizer` = `scmprovider.promoter.argoproj.io/secret-finalizer` |
| SSA field owner | `constants.ScmProviderControllerFieldOwner` = `promoter.argoproj.io/scmprovider-controller` |
| resourceType for the core helper | `ScmProvider` |

## Side Effects

- **X1** `Update` on the ScmProvider (finalizer add/remove, via core helper).
- **X2** merge `Patch` with optimistic lock on Secrets (finalizer add/remove, via core helpers).
- **X3** Warning event `DeletionBlocked` and gauge `promoter_finalizer_dependent_resources` while
  deletion is blocked (core helper).

## Examples

- **EX1** Fake client holding Secret `s` (finalizer `ScmProviderSecretFinalizer`) and ScmProvider
  `p` (deletionTimestamp set, finalizer `ScmProviderFinalizer`, secretRef `s`), Secret Patch
  failing: `handleFinalizer(p)` returns an error containing `simulated update failure`; `p` still
  exists with its finalizer. Patch succeeding now: `handleFinalizer(p)` returns nil; `s` has no
  Secret finalizer; `p` is NotFound.

## Freedom

- Logging; wording of wrapped errors beyond preserving the cause.
- Inline closures vs. methods for the dependency/other-provider checks.

## Notes

- Other tests in the file are owned elsewhere: strict unmarshal of `testdata/ScmProvider.yaml` and
  CRD rejection of `spec.azureDevOps.workloadIdentity` on a namespaced ScmProvider (`unknown field`)
  are [[api.v1alpha1]] behavior.
