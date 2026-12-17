---
specmd: 1
id: internal.controller--controllerconfiguration
title: ControllerConfiguration controller (metrics labels and instanceID drift shutdown)
package: github.com/argoproj-labs/gitops-promoter/internal/controller
dir: internal/controller
implements:
  - internal/controller/controllerconfiguration_controller.go
generated: []
tests:
  - internal/controller/controllerconfiguration_controller_test.go
test_cmd: go test ./internal/controller/ -timeout 40m
depends_on:
  - api.v1alpha1
  - internal.utils
  - internal.metrics
  - internal.settings
  - internal.types.constants
  - internal.controller--core
---

## Purpose

Reconciles the singleton `ControllerConfiguration` in the controller's install namespace. It applies
runtime-tunable settings that are not read lazily (today: `spec.metrics.labels.gitRepository`) and
detects when `spec.instanceID` changed since process start; on drift it calls a shutdown function so
the process restarts and rebuilds its informer cache partition for the new instance ID. All other
ControllerConfiguration fields are read on demand by other controllers through [[internal.settings]].

## Concepts

- **startup instance ID**: the value of `spec.instanceID` read at bootstrap (`StartupInstanceID`,
  `nil` when unset). It is fixed for the life of the process.
- **drift**: the live `spec.instanceID` differs from the startup instance ID, where `nil` and a
  non-nil pointer are different and two non-nil pointers compare by pointed-to string.

## API

```go
package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// ControllerConfigurationReconciler reconciles a ControllerConfiguration object.
// Field names and types are used by cmd/ and by the tests (composite literals).
type ControllerConfigurationReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Shutdown is called (at most once per Reconcile) when instanceID drift is detected. May be nil.
	Shutdown context.CancelFunc
	// StartupInstanceID is spec.instanceID as read at process start; nil means "unset".
	StartupInstanceID *string
	// ControllerNamespace is the install namespace; only objects in it are watched (B7).
	ControllerNamespace string
}

// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=controllerconfigurations,resourceNames=promoter-controller-configuration,verbs=get;list;watch
// +kubebuilder:rbac:groups=promoter.argoproj.io,resources=controllerconfigurations/status,resourceNames=promoter-controller-configuration,verbs=get;update;patch

// Reconcile applies spec.metrics and detects spec.instanceID drift (B1–B6).
func (r *ControllerConfigurationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, err error)

// SetupWithManager registers the controller (B7). Returns an error wrapping
// "failed to create controller" when the builder fails.
func (r *ControllerConfigurationReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error

// controllerConfigurationInstallNamespacePredicate admits only objects whose namespace equals namespace.
func controllerConfigurationInstallNamespacePredicate(namespace string) predicate.Predicate
```

## Behavior

- **B1** Reconcile MUST use the standard status pattern: capture the start time, and `defer
  utils.HandleReconciliationResult(ctx, startTime, &cc, r.Client, r.Recorder,
  constants.ControllerConfigurationControllerFieldOwner, &result, &err, &previousReady)` (see
  [[internal.utils]]), which writes the Ready condition and status via Server-Side Apply after
  Reconcile returns. Reconcile itself never writes status.
- **B2** WHEN the requested object does not exist (any name or namespace that is not found) THEN
  Reconcile MUST return `ctrl.Result{}` and a nil error, and MUST NOT call `Shutdown`. Any other Get
  error is returned wrapped (`get ControllerConfiguration: %w`).
- **B3** After a successful Get, Reconcile MUST call `utils.RemoveReadyCondition(&cc)` and keep its
  return value as `previousReady` (so the deferred handler can decide whether to emit a Ready
  transition event).
- **B4** Reconcile MUST call `metrics.SetGitRepositoryLabels(cc.Spec.Metrics.Labels.GitRepository)`
  on every successful reconcile, before the drift check. (Effect, defined by [[internal.metrics]]:
  with mode `Counters`, `git_operations_duration_seconds` series are recorded with an empty
  `git_repository` label; with `All` they keep the repository name.)
- **B5** WHEN `StartupInstanceID` and `cc.Spec.InstanceID` are equal under pointer-aware equality
  (both nil, or both non-nil with equal strings) THEN Reconcile returns `ctrl.Result{}`, nil and MUST
  NOT call `Shutdown`.
- **B6** WHEN they differ (nil → "wave-0", "wave-0" → "wave-1", "wave-0" → nil, ...) THEN Reconcile
  MUST log the drift, return `ctrl.Result{}` with a nil error, and call `Shutdown` exactly once —
  **after** the deferred status apply of B1 has run (Shutdown cancels the manager context, which would
  abort the status write). A nil `Shutdown` is tolerated (no call, no panic). Drift is not an error:
  the Ready condition stays successful.
- **B7** `SetupWithManager` MUST register a controller named `controllerconfiguration` with
  `For(&ControllerConfiguration{})` filtered by `predicate.And(predicate.GenerationChangedPredicate{},
  controllerConfigurationInstallNamespacePredicate(r.ControllerNamespace))`. It does not read rate
  limiter settings and sets no custom controller options.

## Side Effects

- **X1** Status of the ControllerConfiguration is written only by the deferred
  `HandleReconciliationResult` (Ready condition, observedGeneration, instanceID stamp).
- **X2** Process-global metrics label mode is changed via `metrics.SetGitRepositoryLabels`.
- **X3** `Shutdown()` is invoked on drift (B6).

## Examples

| StartupInstanceID | spec.instanceID | Shutdown calls |
|---|---|---|
| nil | nil | 0 |
| nil | "wave-0" | 1 |
| "wave-0" | "wave-0" | 0 |
| "wave-0" | "wave-1" | 1 |
| "wave-0" | nil | 1 |
| any | object not found | 0 |

## Freedom

- Log wording and log levels.
- How pointer equality is implemented (`ptr.Equal` or hand-written).
- Mechanism for running Shutdown after the status apply (an extra defer registered first, a flag, ...),
  as long as the order in B6 holds.

## Notes

- The CRD CEL validation errors exercised in the tests (rate limiter "exactly one of ..." and
  "should have at least 1 items") come from the CRD schema in [[api.v1alpha1]], not from this
  controller. The test helpers `loadShippedControllerConfigurationForTests` and
  `testControllerConfigurationYAML` live in the test file and read `config/config/controllerconfiguration.yaml`.
- Held-out test helpers used by other units' tests. `loadShippedControllerConfigurationForTests` is
  defined in `internal/controller/controllerconfiguration_controller_test.go` (held out with this
  unit) but called by `suite_test.go` (core) and `changetransferpolicy_controller_test.go`, so a
  rewriter of this unit who wants to compile or vet the package before verification must provide a
  stand-in with exactly this signature:
  ```go
  // Reads ../../config/config/controllerconfiguration.yaml (relative to internal/controller),
  // strict-unmarshals it (unmarshalYamlStrict, suite_test.go) into a ControllerConfiguration and
  // replaces its ObjectMeta with {Namespace: "default", Name: name, Labels/Annotations kept}.
  // Read error: "read shipped controller configuration <path>: <err>".
  func loadShippedControllerConfigurationForTests(name string) (*promoterv1alpha1.ControllerConfiguration, error)
  ```
- The tests call `Reconcile` directly with a fake recorder; this reconciler is not registered in the
  shared envtest suite.
- The context `When HandleReconciliationResult repeats an unchanged reconcile` does not call this reconciler:
  it creates a ControllerConfiguration in namespace `ready-transition-time` and drives
  `utils.RemoveReadyCondition` + `utils.HandleReconciliationResult` by hand to check that an unchanged
  reconcile keeps the Ready `lastTransitionTime` and `resourceVersion` ([[internal.utils]] behaviour). It
  relies only on B7's namespace predicate (objects outside the install namespace are never reconciled) and on
  `loadShippedControllerConfigurationForTests`.
