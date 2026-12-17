---
specmd: 1
id: internal.cache
title: Manager cache and client options (instance-id partitioning, Secret trimming)
package: github.com/argoproj-labs/gitops-promoter/internal/cache
dir: internal/cache
implements:
  - internal/cache/client.go
  - internal/cache/instanceid.go
  - internal/cache/secret_transform.go
generated: []
tests:
  - internal/cache/instanceid_test.go
  - internal/cache/secret_transform_test.go
test_cmd: go test ./internal/cache/
depends_on:
  - api.v1alpha1
  - internal.kinds
  - internal.settings
  - internal.types.argocd
  - internal.types.constants
  - internal.utils
  - internal.utils.httpauth
---

## Purpose

Builds the controller-runtime cache and client options used by the controller manager (`cmd/main.go`)
and the controller test suite. Several promoter installs can share a cluster; each install only
caches objects whose `promoter.argoproj.io/instance-id` label matches its own instance id (or, for
the default install, objects without that label). Secrets are additionally trimmed in cache to the
credential keys the promoter reads.

## Concepts

- **ByObject key**: controller-runtime's `cache.Options.ByObject` is a `map[client.Object]cache.ByObject`
  matched by **pointer identity**, so every key MUST be a package-level (stable) pointer, and keys for
  promoter CRDs MUST be the stable objects returned by [[internal.kinds]] `kinds.All`.
- **partitioned**: informer restricted by the instance-id label selector.
- **unpartitioned**: informer with `Label: labels.Everything()`, the controller-runtime sentinel that
  prevents `DefaultLabelSelector` from being copied onto that type.

## API

```go
package cache

import (
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions returns manager client options (B1).
func ClientOptions() client.Options

// OptionsForInstanceID returns cache options partitioned by instance-id label (B2–B7).
func OptionsForInstanceID(instanceID *string, controllerNamespace string) cache.Options

// WithArgoCDApplicationIfInstalled adds Argo CD Application (unfiltered) to a copy of opts when
// the Application CRD is served by the cluster at cfg (B8–B10).
func WithArgoCDApplicationIfInstalled(opts cache.Options, cfg *rest.Config) (cache.Options, error)

// ProviderClusterCacheOptions returns cache options for kubeconfig provider clusters (B11).
func ProviderClusterCacheOptions() cache.Options

// PartitionedObjects returns every ByObject key scoped by instance-id label (B3).
func PartitionedObjects() []client.Object

// PartitionedSecretObject returns the stable *corev1.Secret ByObject key.
func PartitionedSecretObject() client.Object

// UnpartitionedObjects returns the keys that always opt out of instance-id filtering (B6):
// exactly one element, the stable *corev1.Namespace key. Argo CD Application is NOT included.
func UnpartitionedObjects() []client.Object

// UnpartitionedApplicationObject returns the stable *argocd.Application ByObject key.
func UnpartitionedApplicationObject() client.Object

// PartitionedControllerConfigurationObject returns the ControllerConfiguration key: the object from
// kinds.All(utils.GetScheme()) whose Kind is kinds.ControllerConfigurationKind (panics if missing).
func PartitionedControllerConfigurationObject() client.Object

// SecretDataTransformForTest returns a new Secret data transform (B12–B15).
func SecretDataTransformForTest() toolscache.TransformFunc
```

## Behavior

- **B1** `ClientOptions` MUST return `client.Options{Cache: &client.CacheOptions{
  EnableReadYourWritesConsistency: <pointer to true>, Unstructured: true}}`. (Read-your-own-writes makes
  cached reads after a write wait for the informer; Unstructured makes unstructured Get/List use the
  cache so out-of-tree gate kinds are instance-id filtered via `DefaultLabelSelector`.)
- **B2** Instance-id selector: when `instanceID` is nil, the selector is "label does not exist"
  (`String()` == `!promoter.argoproj.io/instance-id`); otherwise equality (`String()` ==
  `promoter.argoproj.io/instance-id=<id>`, e.g. `promoter.argoproj.io/instance-id=wave-0`). The label key
  is `promoterv1alpha1.InstanceIDLabel`.
- **B3** `PartitionedObjects` returns every object of `kinds.All(utils.GetScheme())` except the one whose
  `kinds.Kind` is `ControllerConfiguration`, in that order, followed by the stable Secret key
  (`PartitionedSecretObject()`). It MUST be derived from `kinds.All`, never a hard-coded list.
- **B4** `OptionsForInstanceID` returns `cache.Options{ByObject: m, DefaultLabelSelector: sel}` where `m`
  has exactly `len(PartitionedObjects()) + len(UnpartitionedObjects()) + 1` entries:
  - every promoter CRD key from `PartitionedObjects` (non-Secret) → `cache.ByObject{Label: sel}` with no
    Transform;
  - the Secret key → `cache.ByObject{Label: sel, Transform: <secret data transform>}`;
  - the ControllerConfiguration key (B5);
  - each `UnpartitionedObjects()` key → `cache.ByObject{Label: labels.Everything()}`.
- **B5** ControllerConfiguration entry: `Namespaces: {controllerNamespace: {}}` (exactly one key),
  `Field: fields.OneTermEqualSelector("metadata.name", settings.ControllerConfigurationName)` (String
  `metadata.name=promoter-controller-configuration`), `Label: labels.Everything()`.
- **B6** Unpartitioned types are those read through the manager cache that never carry the instance-id
  label: `corev1.Namespace` (read by the WebRequestCommitStatus controller for template metadata).
- **B7** `OptionsForInstanceID` MUST NOT include the Argo CD Application key.
- **B8** `WithArgoCDApplicationIfInstalled` discovers whether the Application CRD is served: build an
  HTTP client with `rest.HTTPClientFor(cfg)`, a RESTMapper with `apiutil.NewDynamicRESTMapper(cfg, hc)`,
  and call `RESTMapping(GroupKind{Group: argocd.SchemeGroupVersion.Group, Kind: "Application"},
  argocd.SchemeGroupVersion.Version)`. Success → installed; `meta.IsNoMatchError(err)` → not installed;
  any other error (or client/mapper construction error) → return `cache.Options{}` and a wrapped error.
- **B9** When not installed, return `opts` unchanged (same map, Application key absent), nil error.
- **B10** When installed, return a copy of `opts` whose `ByObject` is a NEW map (the input map MUST NOT
  be mutated) containing all original entries plus `UnpartitionedApplicationObject()` →
  `cache.ByObject{Label: labels.Everything(), Transform: ctrlcache.TransformStripManagedFields()}`.
- **B11** `ProviderClusterCacheOptions` returns options whose `ByObject` has exactly one entry:
  `UnpartitionedApplicationObject()` → `cache.ByObject{UnsafeDisableDeepCopy: <pointer to true>,
  Transform: ctrlcache.TransformStripManagedFields()}` with `Label` nil and no `DefaultLabelSelector`.
  The Transform MUST be non-nil and, applied to an `*argocd.Application` with non-empty
  `ManagedFields`, MUST return an `*argocd.Application` (no error) whose `ManagedFields` is empty.
- **B12** The Secret transform first applies `ctrlcache.TransformStripManagedFields()` (returning its
  error if any). Non-`*corev1.Secret` results are returned as is (the identical object).
- **B13** For a Secret with empty `Data` and empty `StringData`, return it unchanged.
- **B14** Otherwise keep only `Data` entries whose key is in the allowed set (L1); if none remain set
  `Data = nil`, else `Data` = the filtered map. Always set `StringData = nil`. Metadata (name,
  namespace, labels…) is preserved. The same (mutated) secret pointer is returned.
- **B15** Each call to `SecretDataTransformForTest` / the internal constructor returns a new transform
  function; behavior is identical to the one installed on the Secret ByObject entry.
- **B16** Both Argo CD Application entries (host, B10, and provider clusters, B11) strip
  `metadata.managedFields` before objects enter the informer store; the controller never reads them.

## Literals

- **L1** Allowed Secret data keys: `username`, `password`, `token`, `clientID`, `clientSecret`,
  `tls.crt`, `tls.key`, `ca.crt` (the `httpauth.*Key` constants), `kubeconfig`
  (`constants.KubeconfigSecretKey`), `githubAppPrivateKey`.

## Examples

- **EX1** Secret `{Name: scm-creds, Data: {token: pat, unrelated-config: x, kubeconfig: k, githubAppPrivateKey: p}, StringData: {ignored: value}}`
  → `Data == {token: pat, kubeconfig: k, githubAppPrivateKey: p}`, `StringData == nil`, name kept.
- **EX2** Secret `{Name: app-config, Namespace: default, Data: {database-url: .., api-key: ..}}` →
  `Data == nil`, namespace kept.

## Freedom

- Helper names and file split; how the selector is constructed as long as its `String()` matches B2.

## Notes

- Argo CD Application is only added on the host manager because `cache.New` resolves a RESTMapping for
  every ByObject key; listing it when the CRD is absent would stop the manager from starting. Provider
  clusters are assumed to be Argo CD clusters.
