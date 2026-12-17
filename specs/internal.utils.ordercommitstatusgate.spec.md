---
specmd: 1
id: internal.utils.ordercommitstatusgate
title: Resolve a PromotionStrategy's ordering gate to its commit status key
package: github.com/argoproj-labs/gitops-promoter/internal/utils/ordercommitstatusgate
dir: internal/utils/ordercommitstatusgate
implements:
  - internal/utils/ordercommitstatusgate/gvk.go
  - internal/utils/ordercommitstatusgate/resolve.go
generated: []
tests:
  - internal/utils/ordercommitstatusgate/resolve_test.go
  - internal/utils/ordercommitstatusgate/suite_test.go
test_cmd: go test ./internal/utils/ordercommitstatusgate/
depends_on:
  - api.v1alpha1
---

## Purpose

`PromotionStrategy.spec.orderCommitStatusRef` names an "ordering gate" object (in-tree:
`DependentsSuccessfulCommitStatus`; out-of-tree: any CRD that follows the gate contract). The
PromotionStrategy controller ([[internal.controller--promotionstrategy]]) calls `Resolve` to read that
gate's `spec.key`, which it then injects as a required commit status on the strategy's
ChangeTransferPolicies.

## Concepts

- **gate contract**: the gate object lives in the PromotionStrategy's namespace, has the referenced
  name, and exposes string fields `spec.key` and `spec.promotionStrategyRef.name`.

## API

```go
package ordercommitstatusgate

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Resolve returns the spec.key of the gate referenced by ps.Spec.OrderCommitStatusRef (B1–B6).
// mapper may be nil.
func Resolve(ctx context.Context, c client.Client, mapper meta.RESTMapper, ps *promoterv1alpha1.PromotionStrategy) (string, error)
```

## Behavior

- **B1** `ref := ps.Spec.OrderCommitStatusRef.WithDefaults()` (empty group → `promoter.argoproj.io`,
  empty kind → `DependentsSuccessfulCommitStatus`). `ref.Name == ""` → error
  `PromotionStrategy "<ps.Name>" orderCommitStatusRef.name is required`.
- **B2** In-tree gate: when `ref.Group == v1alpha1.DefaultOrderCommitStatusGroup` and
  `ref.Kind == v1alpha1.DefaultOrderCommitStatusKind`, do a **typed** `c.Get` of
  `promoterv1alpha1.DependentsSuccessfulCommitStatus` at `{ps.Namespace, ref.Name}` (never an
  unstructured Get, so the instance-id-partitioned typed informer is used). NotFound → E1; other error →
  `failed to get <group>/<kind> "<name>" for PromotionStrategy "<ps>": <err>`. Then validate
  `gate.Spec.Key` and `gate.Spec.PromotionStrategyRef.Name` with B5.
- **B3** Out-of-tree gate: candidate GVKs are, when `mapper != nil` and `mapper.RESTMappings(ref.GroupKind())`
  succeeds with at least one mapping, the mappings' GVKs in the mapper's order (preferred first);
  otherwise the fallback list for the GroupKind with versions `v1`, `v1beta2`, `v1beta1`, `v1alpha2`,
  `v1alpha1` in that order. For each GVK, `c.Get` an `unstructured.Unstructured` with that GVK at
  `{ps.Namespace, ref.Name}`:
  - NotFound or `meta.IsNoMatchError` → remember the error and try the next GVK;
  - other error → `failed to get <gvk> "<name>" for PromotionStrategy "<ps>": <err>`;
  - success → read `spec.key` and `spec.promotionStrategyRef.name` with `unstructured.NestedString`
    (absent → `""`; wrong type → `PromotionStrategy "<ps>" orderCommitStatusRef.name "<name>": failed to read spec.key: <err>`
    resp. `... failed to read spec.promotionStrategyRef.name: <err>`) and validate with B5; the first
    found object decides (later GVKs are not tried).
- **B4** When no candidate GVK found an object: if the last remembered error is NotFound → E1; if it is
  a no-match error → `no API resource found for ordering gate <GroupKind.String()>: <err>`; with no
  remembered error → E1.
- **B5** Validation of (key, psRef): `key == ""` →
  `PromotionStrategy "<ps>" orderCommitStatusRef.name "<name>" points to <group>/<kind> with an empty spec.key`;
  `psRef != ps.Name` →
  `PromotionStrategy "<ps>" orderCommitStatusRef.name "<name>" points to <group>/<kind> whose promotionStrategyRef.name is "<psRef>"`
  (quoted with `%q`, so an empty one reads `promotionStrategyRef.name is ""`). Otherwise return key.
- **B6** `Resolve` never writes to the cluster.

## Errors

- **E1** Not found: `PromotionStrategy "<ps>" references <group>/<kind> "<name>" via orderCommitStatusRef, but it was not found`.
  E1 is a fresh error (`fmt.Errorf` without `%w`): the NotFound cause is not wrapped, so
  `apierrors.IsNotFound` on it is false. `<group>`/`<kind>` are `ref.Group`/`ref.Kind` as written in the
  ref (empty group prints as `/<kind>`).
- **E2** Tests match `empty spec.key`, `promotionStrategyRef.name is "other"` and
  `promotionStrategyRef.name is ""` by substring; all wrapping uses `%w`.

## Examples

- **EX1** Typed gate `{Key: v1alpha1.DependentsSuccessfulCommitStatusKey, PromotionStrategyRef: demo}` for ps `demo` → that key.
- **EX2** Out-of-tree `ordering.example.com/TeamOrderCommitStatus` stored only at `v1alpha1`, nil mapper,
  `spec.key: team-order`, `spec.promotionStrategyRef.name: demo` → `team-order` (v1…v1alpha2 return
  NotFound/NoMatch and are skipped).
- **EX3** Same kind stored at `v1` with a REST mapper that maps the GroupKind to `v1` → `team-order`.

## Freedom

- Helper decomposition and file split between `gvk.go` and `resolve.go`.
