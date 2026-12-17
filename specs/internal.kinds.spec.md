---
specmd: 1
id: internal.kinds
title: Discovery of promoter root API kinds from a runtime.Scheme
package: github.com/argoproj-labs/gitops-promoter/internal/kinds
dir: internal/kinds
implements:
  - internal/kinds/kinds.go
generated: []
tests:
  - internal/kinds/kinds_test.go
test_cmd: go test ./internal/kinds/
depends_on:
  - api.v1alpha1
  - internal.utils
---

## Purpose

Enumerates every root (non-List) kind of the `promoter.argoproj.io/v1alpha1` API group that is
registered on a `runtime.Scheme`, so that cache partitioning ([[internal.cache]]) and resource-count
metrics ([[internal.metrics]]) pick up new CRDs automatically without hard-coded lists.

## API

```go
package kinds

import (
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ControllerConfigurationKind is the Kind for ControllerConfiguration.
const ControllerConfigurationKind = "ControllerConfiguration"

// All returns a stable empty instance of every promoter.argoproj.io/v1alpha1 root kind
// registered on scheme (List types excluded), sorted by Kind name (see B1–B4).
func All(scheme *runtime.Scheme) []client.Object

// Kind returns the Kubernetes Kind for obj using scheme, falling back to the Go type name (B5).
func Kind(scheme *runtime.Scheme, obj client.Object) string
```

## Behavior

- **B1** `All` MUST iterate `scheme.AllKnownTypes()` and keep only entries whose GVK group is
  `promoterv1alpha1.GroupVersion.Group` (`promoter.argoproj.io`) and version
  `promoterv1alpha1.GroupVersion.Version` (`v1alpha1`), and whose Kind does NOT end in `List`.
- **B2** For each kept Go type, `All` returns a pointer to a zero value of that type that implements
  `client.Object` (types that don't implement it are skipped). Each Go pointer type appears at most
  once in the result even if registered under several kinds.
- **B3** Pointer identity MUST be stable across calls and across schemes within the process: the
  object returned for a given Go type is created once and reused (process-wide cache keyed by
  pointer type, safe for concurrent use). Two calls to `All` return slices whose i-th elements are
  identical pointers (`BeIdenticalTo`). This matters because controller-runtime's `cache.ByObject`
  map matches keys by pointer identity.
- **B4** The result MUST be sorted ascending by `Kind(scheme, obj)`.
- **B5** `Kind` returns the first GVK's Kind from `scheme.ObjectKinds(obj)`. If that call errors or
  returns none, it returns the Go type name of `obj` (dereferencing a pointer type), e.g.
  `Secret` for `*corev1.Secret`.

## State and Concurrency

- **S1** The stable-object cache is a package-level, concurrency-safe map (e.g. `sync.Map`) from
  `reflect.Type` (pointer type) to `client.Object`; first writer wins (`LoadOrStore` semantics).

## Examples

- **EX1** With `utils.GetScheme()`, `All` includes kinds `ControllerConfiguration`,
  `PromotionStrategy` and `ScheduledCommitStatus`, all with group-version
  `promoter.argoproj.io/v1alpha1`, with no duplicate kinds.

## Freedom

- How objects are instantiated (reflection is expected) and the cache's data structure.
- Sort implementation.

## Notes

- Gate-manager discovery (kinds that have `Spec.PromotionStrategyRef`) lives in
  `internal/controller.GateCommitStatusKinds`, not here.
