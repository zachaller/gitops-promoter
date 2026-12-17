---
specmd: 1
id: internal.controller--clusterscmprovider
title: ClusterScmProvider controller (finalizers on the provider and its Secret)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/clusterscmprovider_controller.go
generated: []
tests:
  - internal/controller/clusterscmprovider_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.controller--core
  - internal.controller--scmprovider
  - internal.settings
  - internal.utils
  - internal.types.constants
---

## Purpose

Cluster-scoped twin of [[internal.controller--scmprovider]]. It keeps a finalizer on every
`ClusterScmProvider` while any GitRepository (in any namespace) references it, keeps a finalizer on
the referenced `Secret` — which lives in the **controller namespace** — and releases the Secret
finalizer when no ClusterScmProvider references that Secret any more. Status is written only by the
shared deferred SSA handler.

## Concepts

- **controller namespace**: `r.SettingsMgr.GetControllerNamespace()` ([[internal.settings]]). In the
  test suite it is `default`.
- **referencing GitRepository**: any GitRepository in **any** namespace with
  `spec.scmProviderRef.name == provider.Name` and `spec.scmProviderRef.kind == "ClusterScmProvider"`
  (`promoterv1alpha1.ClusterScmProviderKind`). Terminating ones still count. Dependents are identified
  as `<namespace>/<name>`.
- **core helpers**: the same four helpers from `finalizer_utils.go` ([[internal.controller--core]])
  described in [[internal.controller--scmprovider]] Concepts: `handleResourceFinalizerWithDependencies`,
  `ensureSecretFinalizerForProvider`, `removeSecretFinalizerForProvider`,
  `removeUnreferencedSecretFinalizers`. Use them; Secrets are only written by `Patch`.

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

// ClusterScmProviderReconciler reconciles a ClusterScmProvider object.
// Constructed with exactly these four fields by cmd/main.go and the test suite.
type ClusterScmProviderReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	Recorder    events.EventRecorder
	SettingsMgr *settings.Manager
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders,verbs=get;list;watch;update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=clusterscmproviders/finalizers,verbs=update
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=gitrepositories,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;patch

// Reconcile handles one ClusterScmProvider (B1–B8).
func (r *ClusterScmProviderReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B10).
func (r *ClusterScmProviderReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// handleFinalizer: deletion/finalizer logic of B5 (deleted=true while being deleted).
func (r *ClusterScmProviderReconciler) handleFinalizer(ctx context.Context, clusterScmProvider *promoterv1alpha1.ClusterScmProvider) (bool, error)

// ensureSecretFinalizer: B7.
func (r *ClusterScmProviderReconciler) ensureSecretFinalizer(ctx context.Context, clusterScmProvider *promoterv1alpha1.ClusterScmProvider) error

// removeSecretFinalizer: B9.
func (r *ClusterScmProviderReconciler) removeSecretFinalizer(ctx context.Context, clusterScmProvider *promoterv1alpha1.ClusterScmProvider) error

// removeStaleSecretFinalizers: B8.
func (r *ClusterScmProviderReconciler) removeStaleSecretFinalizers(ctx context.Context) error

// enqueueClusterScmProviderForGitRepository maps a deleted GitRepository to its ClusterScmProvider (B10).
func (r *ClusterScmProviderReconciler) enqueueClusterScmProviderForGitRepository(_ context.Context, obj client.Object) []reconcile.Request
```

## Behavior

- **B1** Reconcile first registers a deferred
  `utils.HandleReconciliationResult(ctx, startTime, &clusterScmProvider, r.Client, r.Recorder,
  constants.ClusterScmProviderControllerFieldOwner, &result, &err, &previousReady)`; it is the only
  writer of status.
- **B2** Get the ClusterScmProvider by `req.NamespacedName` (Name only matters; it is cluster-scoped).
  NotFound → `ctrl.Result{}`, nil; other errors → `failed to get ClusterScmProvider: %w`.
- **B3** `ensureControllerInstanceIDStable(ctx, r.SettingsMgr)`; return its error unchanged.
- **B4** `handleFinalizer`; WHEN error or `deleted` THEN return immediately with that error.
- **B5** `handleFinalizer`: `checkDependencies` lists GitRepositories **cluster-wide** (no namespace
  option; `failed to list GitRepositories: %w`) and returns `"<ns>/<name>"` for each referencing
  repository. GIVEN deletionTimestamp set AND `ClusterScmProviderFinalizer` present: run
  `checkDependencies` (error → `(false, wrapped)`); with no dependents call `removeSecretFinalizer`
  first and on failure return `(false, wrapped error)` leaving the provider finalizer in place. Then
  return `handleResourceFinalizerWithDependencies(ctx, r.Client, r.Recorder, provider,
  promoterv1alpha1.ClusterScmProviderFinalizer, "ClusterScmProvider", checkDependencies)`. (For a
  cluster-scoped object the helper's message is `ClusterScmProvider <name> still has dependent resource: <ns>/<repo>`.)
- **B6** Then `previousReady = utils.RemoveReadyCondition(&clusterScmProvider)`.
- **B7** `ensureSecretFinalizer`: nil secretRef → nothing; else
  `ensureSecretFinalizerForProvider(ctx, r.Client, r.SettingsMgr.GetControllerNamespace(),
  spec.secretRef.name, promoterv1alpha1.ClusterScmProviderSecretFinalizer)`. Error →
  `failed to ensure Secret finalizer: %w` (prefix added in Reconcile; the helper returns the core
  helper's error unwrapped).
- **B8** `removeStaleSecretFinalizers`: list all ClusterScmProviders (`failed to list ClusterScmProviders: %w`),
  collect every non-nil `spec.secretRef.name`, and call `removeUnreferencedSecretFinalizers(ctx,
  r.Client, <controller namespace>, ClusterScmProviderSecretFinalizer, referenced)`. Error →
  `failed to remove stale Secret finalizers: %w` (added in Reconcile around both the List error and
  the core helper's error). Return `ctrl.Result{}`, nil. Effect (tested): after
  `spec.secretRef` switches from Secret A to Secret B (both in the controller namespace), B gains and
  A loses `clusterscmprovider.promoter.argoproj.io/secret-finalizer`.
- **B9** `removeSecretFinalizer`: nil secretRef → nil; else `removeSecretFinalizerForProvider(ctx,
  r.Client, <controller namespace>, spec.secretRef.name, ClusterScmProviderSecretFinalizer,
  checkOtherProviders)` where `checkOtherProviders` lists all ClusterScmProviders and returns true if
  any other one (different name) references the same Secret name.
- **B10** `SetupWithManager`: `For(&ClusterScmProvider{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))`,
  `.Named("clusterscmprovider")`, and a GitRepository watch with
  `handler.EnqueueRequestsFromMapFunc(r.enqueueClusterScmProviderForGitRepository)` filtered to
  Delete events only. The map function returns `[{Name: ref.Name}]` (no namespace) only for a
  GitRepository whose ref name is non-empty and kind is `ClusterScmProviderKind`; else nil. Builder
  error → `failed to create controller: %w`.

## Literals

| Item | Value |
|---|---|
| Provider finalizer | `promoterv1alpha1.ClusterScmProviderFinalizer` = `clusterscmprovider.promoter.argoproj.io/finalizer` |
| Secret finalizer | `promoterv1alpha1.ClusterScmProviderSecretFinalizer` = `clusterscmprovider.promoter.argoproj.io/secret-finalizer` |
| SSA field owner | `constants.ClusterScmProviderControllerFieldOwner` = `promoter.argoproj.io/clusterscmprovider-controller` |
| Controller name | `clusterscmprovider` |
| resourceType for the core helper | `ClusterScmProvider` |

## Side Effects

- **X1** `Update` of the ClusterScmProvider (finalizers), merge `Patch` of Secrets in the controller
  namespace (finalizers), `DeletionBlocked` event and dependent-count gauge while blocked.

## Freedom

- Logging and wrapped-error wording.
- Helper decomposition.

## Notes

- The test file's `azureDevOps.workloadIdentity` cases (CRD validation messages
  `secretRef must not be set when azureDevOps.workloadIdentity is used`,
  `workloadIdentity is only supported for Azure DevOps Services`, and
  `utils.GetScmProviderAndSecretFromRepositoryReference` returning `has no secretRef` / an empty
  Secret) are owned by [[api.v1alpha1]] and [[internal.utils]]; this controller only needs to not
  interfere (a provider without secretRef gets its own finalizer and nothing else). Strict unmarshal
  of `testdata/ClusterScmProvider.yaml` is [[api.v1alpha1]].
- The cluster controller is only registered by cmd/main.go when ClusterScmProvider support is
  enabled; the test suite always registers it.
