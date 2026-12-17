---
specmd: 1
id: internal.apiserver
title: Dashboard aggregated API server (PromotionStrategyDetails view)
package: github.com/argoproj-labs/gitops-promoter/internal/apiserver
dir: internal/apiserver
implements:
  - internal/apiserver/builder.go
  - internal/apiserver/cache_transform.go
  - internal/apiserver/index.go
  - internal/apiserver/options.go
  - internal/apiserver/run.go
  - internal/apiserver/scheme.go
  - internal/apiserver/server.go
  - internal/apiserver/storage.go
generated: []
tests:
  - internal/apiserver/builder_test.go
  - internal/apiserver/cache_transform_test.go
  - internal/apiserver/index_test.go
  - internal/apiserver/run_test.go
  - internal/apiserver/server_test.go
  - internal/apiserver/serving_cert_wait_test.go
  - internal/apiserver/storage_test.go
  - internal/apiserver/suite_test.go
  - internal/apiserver/view_added_test.go
  - internal/apiserver/watch_behavior_test.go
test_cmd: go test ./internal/apiserver/ -timeout 20m
depends_on:
  - api.v1alpha1
  - api.view.v1alpha1
  - api.view.install
  - internal.controller--core
  - internal.utils
---

## Purpose

An extension (aggregated) Kubernetes API server, built on `k8s.io/apiserver`'s generic server, that
serves one **read-only, virtual** resource: `promotionstrategydetails` in group
`view.promoter.argoproj.io/v1alpha1` (types in [[api.view.v1alpha1]]). Each object is a
server-computed "bundle" joining one PromotionStrategy with every related promoter resource. There is
no etcd: objects are built on demand from a read-only controller-runtime cache, and watch events are
produced by a fan-out that rebuilds a bundle whenever a related object changes. The `cmd` binary runs it
as the `apiserver` subcommand ([[cmd]]). The package doc comment is:
"Package apiserver implements the view aggregation layer: an extension apiserver that serves a
read-only, server-computed PromotionStrategyDetails bundle backed by a controller-runtime cache (no etcd)."

## Concepts

- **bundle**: a `viewv1alpha1.PromotionStrategyDetails` for one PromotionStrategy (PS).
- **key**: `types.NamespacedName` of a PS. All bundle events are keyed by PS.
- **PS label**: `promoterv1alpha1.PromotionStrategyLabel` (`promoter.argoproj.io/promotion-strategy`),
  whose value is the PS name; carried by CTPs, CTP histories, PullRequests and base CommitStatuses.
- **gate kinds**: `controller.GateCommitStatusKinds()` from [[internal.controller--core]] — commit-status
  manager kinds (ArgoCD/Git/Timed/WebRequest/Scheduled/DependentsSuccessful CommitStatus) that reference a
  PS by `spec.promotionStrategyRef.name`, indexed under `controller.PromotionStrategyRefField`.
- **synthetic resourceVersion (RV)**: a process-local monotonically increasing counter, starts at 1.
- **known set**: PS keys that have already been broadcast as ADDED, with their last broadcast labels.

## API

```go
package apiserver

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/pflag"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	clientrest "k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

// ---- scheme.go ----

var (
	// Scheme contains the view types (via viewinstall.Install), promoter v1alpha1 types,
	// and the unversioned meta types (see B1).
	Scheme = runtime.NewScheme()
	// Codecs provides serialization for the view apiserver.
	Codecs = serializer.NewCodecFactory(Scheme)
	// ParameterCodec handles query-parameter (e.g. ListOptions) decoding.
	ParameterCodec = runtime.NewParameterCodec(Scheme)
)

// ---- options.go ----

// Options configures the dashboard extension apiserver (see B2–B5).
type Options struct {
	RecommendedOptions *genericoptions.RecommendedOptions
	// Namespace, when set, restricts the read cache to this namespace.
	Namespace string
	// ClusterScmProviderMode controls whether ClusterScmProviders are read. Empty means enabled.
	ClusterScmProviderMode promoterv1alpha1.FeatureMode
}

func NewOptions() *Options                                  // B2
func (o *Options) AddFlags(fs *pflag.FlagSet)               // B3
func (o *Options) Validate() error                          // B4
func (o *Options) Config(provider *BundleProvider) (*Config, error) // B5

// ---- server.go ----

// ExtraConfig holds dashboard-specific apiserver configuration.
type ExtraConfig struct {
	// Provider backs the REST storage and the watch fan-out.
	Provider *BundleProvider
}

// Config is the configuration for the dashboard extension apiserver.
type Config struct {
	GenericConfig *genericapiserver.RecommendedConfig
	ExtraConfig   ExtraConfig
}

type completedConfig struct {
	GenericConfig genericapiserver.CompletedConfig
	ExtraConfig   *ExtraConfig
}

// CompletedConfig is a completed Config, ready to build a server. It embeds a private
// pointer so it cannot be instantiated outside this package.
type CompletedConfig struct {
	*completedConfig
}

// PromoterAPIServer is the dashboard extension apiserver.
type PromoterAPIServer struct {
	GenericAPIServer *genericapiserver.GenericAPIServer
	Provider         *BundleProvider
}

func (c *Config) Complete() CompletedConfig                 // B6
func (c CompletedConfig) New() (*PromoterAPIServer, error)  // B7

// ---- storage.go ----

// REST is a hand-rolled, read-only rest.Storage for PromotionStrategyDetails.
// Tests read the unexported field `provider`.
type REST struct {
	provider       *BundleProvider
	tableConvertor rest.TableConvertor
}

// REST MUST implement rest.Storage, rest.Getter, rest.Lister, rest.Watcher, rest.Scoper,
// rest.SingularNameProvider and rest.TableConvertor (compile-time assertions).
var (
	_ rest.Storage              = &REST{}
	_ rest.Getter               = &REST{}
	_ rest.Lister               = &REST{}
	_ rest.Watcher              = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
	_ rest.TableConvertor       = &REST{}
)

func NewREST(provider *BundleProvider) *REST                                                            // B30
func (r *REST) New() runtime.Object                                                                     // B30
func (r *REST) Destroy()                                                                                // B30
func (r *REST) NewList() runtime.Object                                                                 // B30
func (r *REST) NamespaceScoped() bool                                                                   // B30
func (r *REST) GetSingularName() string                                                                 // B30
func (r *REST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error)      // B31
func (r *REST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) // B32
func (r *REST) Watch(ctx context.Context, options *metainternalversion.ListOptions) (watch.Interface, error) // B33
func (r *REST) ConvertToTable(ctx context.Context, object runtime.Object, tableOptions runtime.Object) (*metav1.Table, error) // B35

// labelSelectorFromOptions returns nil for nil options / nil or empty selector, else the selector.
func labelSelectorFromOptions(options *metainternalversion.ListOptions) labels.Selector
// nameFromFieldSelector extracts an exact metadata.name match (B34).
func nameFromFieldSelector(options *metainternalversion.ListOptions) (string, error)

// ---- cache_transform.go ----

// lastAppliedAnnotation is stripped from cached objects (B40). Tests reference it.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// cacheTransform returns the cache DefaultTransform (B40).
func cacheTransform() toolscache.TransformFunc

// ---- builder.go ----

// detailsUIDNamespace seeds the UUIDv5 derivation of bundle UIDs (B12).
var detailsUIDNamespace = uuid.MustParse("6f0c3b9e-1c2d-4f7a-9b5e-2a1d3c4e5f60")

// detailsUID derives the bundle UID from the PS UID (B12).
func detailsUID(psUID types.UID) types.UID

// buildBundle assembles the bundle for one PS (B10–B19).
func buildBundle(ctx context.Context, reader client.Reader, namespace, name, resourceVersion string, clusterScmProviderEnabled bool) (*viewv1alpha1.PromotionStrategyDetails, error)

// attachGitConfig / attachScmProvider resolve GitRepository and (Cluster)ScmProvider (B17–B18).
func attachGitConfig(ctx context.Context, reader client.Reader, namespace string, ps *promoterv1alpha1.PromotionStrategy, bundle *viewv1alpha1.PromotionStrategyDetails, clusterScmProviderEnabled bool) error
func attachScmProvider(ctx context.Context, reader client.Reader, namespace string, gitRepo *promoterv1alpha1.GitRepository, bundle *viewv1alpha1.PromotionStrategyDetails, clusterScmProviderEnabled bool) error

// nilIfEmpty returns nil for an empty slice so bundle JSON omits empty arrays.
func nilIfEmpty[T any](items []T) []T

// ---- index.go ----

var log = ctrl.Log.WithName("dashboard-apiserver")

// debounceInterval coalesces bursts of child changes for the same PS (B22).
const debounceInterval = 250 * time.Millisecond

// watcherBufferSize is the per-watcher headroom for delta events beyond the initial snapshot (B26, B28).
const watcherBufferSize = 64

// BundleProvider builds bundles from a read-only cache and fans out watch events.
// Tests access the unexported fields `queue` and `namespace` directly and construct it
// via newProviderWithReader, so these fields (names and types) are part of the API.
type BundleProvider struct {
	cache  cache.Cache
	reader client.Reader
	queue  workqueue.TypedRateLimitingInterface[types.NamespacedName]
	// watchers keyed by a unique id assigned from nextID.
	watchers map[int]*bundleWatcher
	// known: last-broadcast labels of PS keys that have emitted ADDED (B23).
	known map[types.NamespacedName]labels.Set
	// namespace, when set, is the only namespace the cache holds.
	namespace string
	// clusterScmProviderEnabled controls whether ClusterScmProviders are watched and resolved.
	clusterScmProviderEnabled bool

	mu     sync.RWMutex
	rv     atomic.Uint64
	nextID int
}

func NewBundleProvider(c cache.Cache, namespace string, clusterScmProviderEnabled bool) *BundleProvider // B20
func newProviderWithReader(reader client.Reader) *BundleProvider                                       // B20

func (p *BundleProvider) outOfScope(namespace string) bool         // B24
func (p *BundleProvider) nextResourceVersion() string               // B21
func (p *BundleProvider) currentResourceVersion() string            // B21
func (p *BundleProvider) childKinds() []client.Object               // B22
func (p *BundleProvider) SetupInformers(ctx context.Context) error  // B22
func (p *BundleProvider) Run(ctx context.Context)                   // B22
func (p *BundleProvider) processNext(ctx context.Context) bool      // B22
func (p *BundleProvider) reconcileKey(ctx context.Context, key types.NamespacedName) error // B23
func (p *BundleProvider) enqueueForObject(ctx context.Context, obj any)                    // B22
func (p *BundleProvider) mapObjectToPromotionStrategies(ctx context.Context, obj client.Object) []types.NamespacedName // B25
func keyFromLabel(namespace string, labels map[string]string) []types.NamespacedName
func keyFromRef(namespace, name string) []types.NamespacedName
func (p *BundleProvider) keysReferencingGitRepository(ctx context.Context, namespace, repoName string) []types.NamespacedName
func (p *BundleProvider) keysReferencingScmProvider(ctx context.Context, providerKind, providerNamespace, providerName string) []types.NamespacedName

func (p *BundleProvider) Get(ctx context.Context, namespace, name string) (*viewv1alpha1.PromotionStrategyDetails, error) // B24
func (p *BundleProvider) List(ctx context.Context, namespace, name string, labelSelector labels.Selector) (*viewv1alpha1.PromotionStrategyDetailsList, error) // B24
func (p *BundleProvider) Watch(ctx context.Context, namespace, name string, labelSelector labels.Selector, sendInitial, sendInitialEventsBookmark bool) (watch.Interface, error) // B26
func (p *BundleProvider) broadcast(ev watch.Event, key types.NamespacedName, prevLabels, curLabels labels.Set) // B27, B28
func (p *BundleProvider) removeWatcher(id int)

// matchesLabels: nil selector matches everything.
func matchesLabels(selector labels.Selector, lbls map[string]string) bool

// bundleWatcher implements watch.Interface for one registered watcher (B26–B29).
type bundleWatcher struct {
	provider      *BundleProvider
	input         chan watch.Event
	result        chan watch.Event
	done          chan struct{}
	labelSelector labels.Selector
	namespace     string
	name          string
	stopOnce      sync.Once
	id            int
}

func (w *bundleWatcher) process()
func (w *bundleWatcher) matchesKey(namespace, name string) bool
func (w *bundleWatcher) matchesLabels(lbls labels.Set) bool
func (w *bundleWatcher) Stop()
func (w *bundleWatcher) ResultChan() <-chan watch.Event

// ---- run.go ----

// dashboardRuntime holds the components started by run. Tests read `server`.
type dashboardRuntime struct {
	readCache cache.Cache
	provider  *BundleProvider
	server    *PromoterAPIServer
}

// newDashboardRuntime wires cache, provider and server; authz, when non-nil, overrides
// delegated authorization (B50).
func newDashboardRuntime(ctx context.Context, restConfig *clientrest.Config, opts *Options, authz authorizer.Authorizer) (*dashboardRuntime, error)
func (d *dashboardRuntime) run(ctx context.Context) error // B51

// Run validates options, waits for the serving cert, wires and runs everything (B52).
func Run(ctx context.Context, restConfig *clientrest.Config, opts *Options) error

const servingCertPollInterval = 2 * time.Second

// waitForServingCert blocks until both files exist and are non-empty, or ctx is done (B53).
func waitForServingCert(ctx context.Context, certFile, keyFile string, interval time.Duration) error
```

## Behavior

### Scheme and options

- **B1** At package init, `Scheme` MUST have registered: the view types via
  `viewinstall.Install(Scheme)` ([[api.view.install]]); `promoterv1alpha1.AddToScheme`;
  `metav1.AddToGroupVersion(Scheme, schema.GroupVersion{Version: "v1"})`; and, as unversioned types in
  group `""` version `v1`: `metav1.Status`, `metav1.APIVersions`, `metav1.APIGroupList`, `metav1.APIGroup`,
  `metav1.APIResourceList`.
- **B2** `NewOptions` MUST return `genericoptions.NewRecommendedOptions("", Codecs.LegacyCodec(viewv1alpha1.SchemeGroupVersion))`
  with: `Etcd = nil` (virtual resource), `Admission = nil`, `CoreAPI = nil` (its `--kubeconfig` flag would
  collide with the root command's persistent `--kubeconfig`), `Features.EnablePriorityAndFairness = false`,
  and `ExtraAdmissionInitializers` set to a no-op function returning `(nil, nil)` (ApplyTo calls it even
  with Admission nil). `Namespace` and `ClusterScmProviderMode` are left empty.
- **B3** `AddFlags` MUST only delegate to `RecommendedOptions.AddFlags`. In particular there MUST NOT be a
  `wait-for-serving-cert` flag nor a `cert-rotation` flag.
- **B4** `Validate` MUST return `nil` when `RecommendedOptions.Validate()` returns no errors; otherwise an
  error formatted `invalid apiserver options: %v` with the error slice. (e.g. `SecureServing.BindPort = -1`
  is invalid.)
- **B5** `Config(provider)` MUST, in order:
  1. call `RecommendedOptions.SecureServing.MaybeDefaultWithSelfSignedCerts("localhost", nil, []net.IP{127.0.0.1})`
     (error → `error creating self-signed certificates: %w`);
  2. create `genericapiserver.NewRecommendedConfig(Codecs)` and set `EffectiveVersion =
     utilcompatibility.DefaultBuildEffectiveVersion()` (otherwise `Complete()` nil-derefs);
  3. set `OpenAPIConfig = genericapiserver.DefaultOpenAPIConfig(viewv1alpha1.GetOpenAPIDefinitions,
     openapinamer.NewDefinitionNamer(Scheme))` and `OpenAPIV3Config = DefaultOpenAPIV3Config(...)` with the same
     arguments; both `Info.Title = "gitops-promoter-dashboard"` and `Info.Version = "v1alpha1"`
     (InstallAPIGroup requires both to be non-nil);
  4. `RecommendedOptions.ApplyTo(serverConfig)` (error → `error applying recommended options: %w`);
  5. set `ShutdownWatchTerminationGracePeriod = 5 * time.Second` so a server with an open watch shuts down
     promptly (well under 20 s) when its context is cancelled;
  6. return `&Config{GenericConfig: serverConfig, ExtraConfig: ExtraConfig{Provider: provider}}`.
- **B6** `Complete` returns a `CompletedConfig` wrapping `GenericConfig.Complete()` and a pointer to
  `c.ExtraConfig`.
- **B7** `New` MUST create the generic server named `promoter-dashboard-apiserver` with
  `genericapiserver.NewEmptyDelegate()` (error → `failed to create generic apiserver: %w`), then install API
  group `viewv1alpha1.GroupName` (`view.promoter.argoproj.io`) using
  `genericapiserver.NewDefaultAPIGroupInfo(GroupName, Scheme, ParameterCodec, Codecs)` with
  `VersionedResourcesStorageMap["v1alpha1"] = {"promotionstrategydetails": NewREST(provider)}`
  (error → `failed to install dashboard API group: %w`). The returned server's `Provider` is the ExtraConfig
  provider. The served resource is reachable with a dynamic client at GVR
  `view.promoter.argoproj.io/v1alpha1, Resource=promotionstrategydetails` via the server's
  `LoopbackClientConfig`.

### Bundle building

- **B10** `buildBundle` MUST `Get` the PS `namespace/name` from `reader`. NotFound → return
  `apierrors.NewNotFound(viewv1alpha1.Resource("promotionstrategydetails"), name)` **unwrapped** (must satisfy
  `apierrors.IsNotFound` and be recognised by the apiserver). Any other error → wrapped
  `failed to get PromotionStrategy <ns>/<name>: %w`. Secrets are never read by any code path of this unit.
- **B11** The embedded PS has its `Status` reset to the zero `PromotionStrategyStatus` (consumers reconstruct
  per-environment state from CTPs). All other PS fields are kept as read.
- **B12** Bundle metadata: `Name = name`, `Namespace = namespace`, `ResourceVersion = resourceVersion`
  (argument), `CreationTimestamp` and `Labels` copied from the PS, `UID = detailsUID(ps.UID)`, and exactly one
  `OwnerReference{APIVersion: "promoter.argoproj.io/v1alpha1", Kind: "PromotionStrategy", Name: ps.Name, UID: ps.UID}`.
  `detailsUID(u)` MUST equal `types.UID(uuid.NewSHA1(detailsUIDNamespace, []byte(u)).String())` — deterministic and
  different from the PS UID.
- **B13** Children selected **in the same namespace** with label `PromotionStrategyLabel=<name>`:
  `ChangeTransferPolicies`, `ChangeTransferPolicyHistories`, `PullRequests`, `CommitStatuses`.
- **B14** `RestoreActiveCommits`: list all in the namespace and keep those whose
  `Spec.PromotionStrategyRef.Name == name`.
- **B15** Gate managers, listed in the namespace with
  `client.MatchingFields{controller.PromotionStrategyRefField: name}` (an indexed field; callers/tests register
  the index): `ArgoCDCommitStatuses`, `GitCommitStatuses`, `TimedCommitStatuses`, `WebRequestCommitStatuses`,
  `DependentsSuccessfulCommitStatuses`, `ScheduledCommitStatuses`. Every kind returned by
  `controller.GateCommitStatusKinds()` MUST end up in the `[]T` field of `PromotionStrategyDetails` whose element
  type is that kind.
- **B16** Every slice field is set via `nilIfEmpty` (nil when no items). Any list error → error wrapping it with
  prefix `failed to list <Kind plural>: ` (e.g. `failed to list ChangeTransferPolicies: `).
- **B17** Git config: if `ps.Spec.RepositoryReference.Name` is empty, skip. Otherwise Get the GitRepository in the
  namespace; NotFound → skip silently (no error); other error → wrapped `failed to get GitRepository <ns>/<name>: %w`.
  On success set `bundle.GitRepository` and resolve its provider (B18).
- **B18** Provider resolution by `gitRepo.Spec.ScmProviderRef.Kind`:
  - `"ClusterScmProvider"`: if `clusterScmProviderEnabled` is false, set nothing. Else Get the cluster-scoped
    `ClusterScmProvider` by name; NotFound → nothing; other error → wrapped `failed to get ClusterScmProvider <name>: %w`;
    success → `bundle.ClusterScmProvider`.
  - anything else (including `"ScmProvider"`, the default): Get the namespaced `ScmProvider`; NotFound → nothing;
    other error → wrapped `failed to get ScmProvider <ns>/<name>: %w`; success → `bundle.ScmProvider` (its
    `Spec.SecretRef` is kept as-is; the Secret itself is never fetched, so its data never appears in the bundle JSON).
- **B19** Only one of `ScmProvider` / `ClusterScmProvider` is ever set.

### BundleProvider

- **B20** `newProviderWithReader(reader)` MUST return a provider with `reader` set, `cache` nil, a
  `workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedControllerRateLimiter[types.NamespacedName](),
  {Name: "dashboard-bundles"})` queue, empty `watchers`/`known` maps, `clusterScmProviderEnabled = true`, empty
  `namespace`, and RV counter = 1. It is used by tests directly with a fake client. `NewBundleProvider(c, ns, enabled)`
  = `newProviderWithReader(c)` plus `cache = c`, `namespace = ns`, `clusterScmProviderEnabled = enabled`.
- **B21** `nextResourceVersion` atomically increments the counter and returns the new value in base 10;
  `currentResourceVersion` returns the current value without incrementing.
- **B22** Informers and queue:
  - `childKinds` = PromotionStrategy, ChangeTransferPolicyHistory, ChangeTransferPolicy, RestoreActiveCommit,
    PullRequest, CommitStatus, GitRepository, ScmProvider, then ClusterScmProvider only when
    `clusterScmProviderEnabled`, then all `controller.GateCommitStatusKinds()`.
  - `SetupInformers` gets an informer from `p.cache` for each child kind and adds a handler whose Add/Update(new)/Delete
    call `enqueueForObject` (for deletes, unwrap `toolscache.DeletedFinalStateUnknown` to its `Obj`). Errors →
    `failed to get informer for %T: %w` / `failed to add event handler for %T: %w`.
  - `enqueueForObject` ignores non-`client.Object` values and `queue.AddAfter(key, debounceInterval)` for every
    key from `mapObjectToPromotionStrategies`.
  - `Run(ctx)` loops `processNext` until the queue shuts down; it shuts the queue down when ctx is done and on return.
  - `processNext` gets one key (returns false on shutdown), calls `reconcileKey`; on error logs and
    `queue.AddRateLimited(key)` (so a transient failure is retried — the queue `Len()` becomes ≥ 1 shortly after),
    on success `queue.Forget(key)`; always `queue.Done(key)`; returns true.
- **B23** `reconcileKey(ctx, key)` builds the bundle with `nextResourceVersion()`:
  - NotFound: under the lock remove the key from `known`; if it **was** known, broadcast a `watch.Deleted` event whose
    object is a `PromotionStrategyDetails` tombstone with Name, Namespace, the last known Labels and
    `ResourceVersion = currentResourceVersion()`, with prevLabels = last labels, curLabels = nil. Return nil in both cases.
  - other error: return it (caller retries).
  - success: under the lock, event type is `watch.Added` if the key was not in `known`, else `watch.Modified`; store
    the bundle labels in `known`; then (outside the lock) broadcast with prevLabels = previous known labels (nil if
    none) and curLabels = the bundle's labels. Returns nil.
- **B24** `Get(ns, name)`: if `outOfScope(ns)` return the NotFound of B10; else `buildBundle` with
  `currentResourceVersion()`. `outOfScope(ns)` is true iff `p.namespace != ""`, `ns != ""` and `ns != p.namespace`.
  `List(ns, name, selector)`:
  - result `ResourceVersion` (ListMeta) = `currentResourceVersion()` taken once at the start;
  - out of scope → empty list, nil error;
  - `name != ""` → use `Get`; NotFound → empty list; other error → return it; include the bundle only if its labels
    match the selector;
  - otherwise list PromotionStrategies (in `ns`, or all namespaces when empty; error →
    `failed to list PromotionStrategies: %w`), skip those whose PS labels don't match the selector (nil selector
    matches all), build each bundle with the list RV, skip NotFound, return other errors. Items keep list order.
- **B25** `mapObjectToPromotionStrategies(obj)`:

  | Object | Keys |
  |---|---|
  | PromotionStrategy | itself |
  | ChangeTransferPolicy, ChangeTransferPolicyHistory, PullRequest, CommitStatus | `{obj.ns, labels[PromotionStrategyLabel]}` if that label is non-empty, else none |
  | RestoreActiveCommit | `{obj.ns, spec.promotionStrategyRef.name}` if non-empty |
  | GitRepository | every PS in the repo's namespace with `spec.repositoryReference.name == repo.name` |
  | ScmProvider | for every GitRepository in the provider's namespace with `scmProviderRef.kind == "ScmProvider"` and matching name: the GitRepository keys |
  | ClusterScmProvider | same, but GitRepositories in **all** namespaces with kind `"ClusterScmProvider"` |
  | anything else | `{obj.ns, controller.PromotionStrategyRefName(obj)}` if non-empty, else nil |

  The kind comparison in the ScmProvider/ClusterScmProvider rows is literal: a GitRepository whose
  `scmProviderRef.kind` is `""` matches neither (unlike B18, which treats `""` as `ScmProvider`). The CRD
  defaults the kind to `ScmProvider`, so this only matters for objects that bypass defaulting.
  List errors in reverse lookups are logged and yield no keys. For a single match the result MUST be exactly
  `[]types.NamespacedName{key}` (tests compare with `Equal`). A ClusterScmProvider whose only referencing
  GitRepository is used by no PS yields an empty result.

### Watch

- **B26** `Watch(ctx, ns, name, selector, sendInitial, sendInitialEventsBookmark)` runs entirely while holding the
  provider write lock (so no broadcast can interleave with snapshot + registration):
  1. if `sendInitial`, call `List(ns, name, selector)` (error → return it) and queue one `watch.Added` per item in list
     order; if also `sendInitialEventsBookmark`, append a `watch.Bookmark` event whose object is an empty
     `PromotionStrategyDetails` with `ResourceVersion` = the list RV and annotations
     `{metav1.InitialEventsAnnotationKey ("k8s.io/initial-events-end"): "true"}`;
  2. create a watcher with an input channel of capacity `len(initial) + watcherBufferSize` (so the whole snapshot is
     buffered — never truncated, e.g. 70 PSs produce 70 ADDED + bookmark), an unbuffered result channel and a done
     channel; push the initial events; assign `id = ++nextID`; register; start `process` goroutine.
- **B27** `broadcast(ev, key, prev, cur)` (under read lock) for each watcher whose `matchesKey` (namespace and name
  filters, empty = any) holds: `matchesPrev = ev.Type != Added && selector matches prev`;
  `matchesCur = ev.Type != Deleted && selector matches cur` (nil selector matches everything). Send type: both → the
  original type; only cur → `Added`; only prev → `Deleted`; neither → skip. Each watcher MUST receive its own
  `DeepCopyObject()` of the event object (the apiserver encoder mutates TypeMeta concurrently).
- **B28** Sending to a watcher's input is non-blocking; a watcher whose input buffer is full is collected and, after
  releasing the read lock, `Stop()`ped (logged), which closes its result channel so the client re-lists. Deltas are
  never silently dropped while the watcher stays open.
- **B29** `process` forwards input events to `result` until `done` is closed, then closes `result` (it is the only sender
  and closer). `Stop()` is idempotent (`sync.Once`): removes the watcher from the provider (taking the lock) and closes
  `done`. `ResultChan()` returns `result`.

### REST storage

- **B30** `NewREST` sets the provider and `rest.NewDefaultTableConvertor(viewv1alpha1.Resource("promotionstrategydetails"))`.
  `New()` → `&PromotionStrategyDetails{}`; `NewList()` → `&PromotionStrategyDetailsList{}`; `Destroy()` no-op;
  `NamespaceScoped()` → true; `GetSingularName()` → `"promotionstrategydetails"`.
- **B31** `Get` uses `genericapirequest.NamespaceValue(ctx)` and `provider.Get`.
- **B32** `List` uses the request namespace, `nameFromFieldSelector` (error → returned) and
  `labelSelectorFromOptions`, then `provider.List`. Listing another namespace returns an empty list.
- **B33** `Watch`: `sendInitialEvents = options != nil && options.SendInitialEvents != nil && *SendInitialEvents`;
  `sendInitial = sendInitialEvents || options == nil || ResourceVersion == "" || ResourceVersion == "0"`;
  field selector parsed as in B34 (error returned before registering); the bookmark is requested only when
  `sendInitialEvents && options.AllowWatchBookmarks` (an annotated bookmark on any other request makes the apiserver
  handler panic). So: a watch with `ResourceVersion: "5"` gets no snapshot; `SendInitialEvents` without
  `AllowWatchBookmarks` gets the snapshot but no bookmark.
- **B34** `nameFromFieldSelector`: nil options / nil or empty selector → `""`. Each requirement with field
  `metadata.name` and operator `=` or `==` sets the name; any other requirement → `apierrors.NewBadRequest(fmt.Sprintf(
  "field selector %q is not supported on promotionstrategydetails; only an exact metadata.name match is allowed", field))`,
  returned unwrapped.
- **B35** `ConvertToTable` delegates to the default table convertor (error → `failed to convert to table: %w`).

### Cache transform

- **B40** `cacheTransform()` returns a `TransformFunc` that first applies
  `ctrlcache.TransformStripManagedFields()` (errors returned), then, if the object has a meta accessor with annotations
  containing `lastAppliedAnnotation`, deletes that key and re-sets the annotations. Other annotations are preserved;
  objects without accessor/annotations pass through. It mutates and returns the same object (tests call it for its side
  effect on the input).

### Runtime

- **B50** `newDashboardRuntime(ctx, restConfig, opts, authz)`:
  1. `cache.New(restConfig, {Scheme: utils.GetScheme(), DefaultTransform: cacheTransform()})`, with
     `DefaultNamespaces = {opts.Namespace: {}}` when `opts.Namespace != ""` (error → `failed to create read cache: %w`);
  2. `controller.RegisterGatePromotionStrategyRefFieldIndexes(ctx, readCache)` (error → `failed to register gate field indexes: %w`);
  3. `NewBundleProvider(readCache, opts.Namespace, opts.ClusterScmProviderMode != promoterv1alpha1.FeatureModeDisabled)`
     and `SetupInformers(ctx)` (error → `failed to set up informers: %w`);
  4. `opts.Config(provider)` (error → `failed to build apiserver config: %w`); if `authz != nil` set
     `config.GenericConfig.Authorization.Authorizer = authz`;
  5. `config.Complete().New()` (error → `failed to create apiserver: %w`).
  It MUST work with an already-cancelled ctx (it does not wait for anything).
- **B51** `run(ctx)` uses an errgroup derived from ctx: start `readCache.Start` (error → `read cache stopped: %w`); then
  `WaitForCacheSync(ctx)`; if it returns false, wait for the group and return **exactly**
  `errors.New("failed to sync read cache")`. Otherwise start `provider.Run` and
  `server.GenericAPIServer.PrepareRun().RunWithContext(ctx)` (error → `apiserver stopped: %w`); wait for the group
  (error → `apiserver run group exited: %w`). On ctx cancellation everything stops and `run` returns nil — promptly
  (< 20 s) even with an open watch.
- **B52** `Run(ctx, restConfig, opts)`: `opts.Validate()` error returned as-is (contains `invalid apiserver options`);
  if both `SecureServing.ServerCert.CertKey.CertFile` and `.KeyFile` are set, `waitForServingCert(ctx, cert, key,
  servingCertPollInterval)` — a `context.Canceled` error makes Run return nil, other errors are returned; then
  `newDashboardRuntime(ctx, restConfig, opts, nil)` (error returned as-is) and `return runtime.run(ctx)` **without
  wrapping** (a ctx cancelled before sync yields error text exactly `failed to sync read cache`).
- **B53** `waitForServingCert`: "present" means both files stat successfully with size > 0. Present at entry → nil
  immediately (regardless of interval). Otherwise log, then `wait.PollUntilContextCancel(ctx, interval, false, present)`;
  error → `fmt.Errorf("waiting for serving certificate: %w", err)` (so `errors.Is(err, context.Canceled)` holds when
  ctx was cancelled); success → log and nil. An existing but empty key file is not ready.

## Errors

- **E1** NotFound and BadRequest errors (B10, B24, B34) MUST be returned unwrapped `*apierrors.StatusError`.
- **E2** `failed to sync read cache` (B51/B52) and the `invalid apiserver options` prefix (B4) are compared by tests.

## Literals

- **L1** Group `view.promoter.argoproj.io`, version `v1alpha1`, resource and singular name `promotionstrategydetails`.
- **L2** Generic server name `promoter-dashboard-apiserver`; OpenAPI title `gitops-promoter-dashboard`, version `v1alpha1`.
- **L3** Workqueue name `dashboard-bundles`; logger name `dashboard-apiserver`.
- **L4** UUID namespace `6f0c3b9e-1c2d-4f7a-9b5e-2a1d3c4e5f60`.
- **L5** Durations: debounce 250 ms, serving-cert poll 2 s, watch termination grace 5 s; watcher buffer 64.

## State and Concurrency

- **S1** `mu` guards `watchers`, `known`, `nextID`. `Watch` holds the write lock across snapshot + registration;
  `broadcast` holds the read lock while sending (non-blocking) and stops overflowed watchers only after releasing it
  (Stop takes the write lock).
- **S2** The RV counter is an `atomic.Uint64`; bundles produced by `reconcileKey` always carry a fresh RV.
- **S3** Each watcher has one forwarding goroutine; `Stop` may be called concurrently from the handler and the broadcaster.

## Side Effects

- **X1** Reads only (Get/List/Watch via the cache). No writes to Kubernetes. Never reads Secrets.
- **X2** `Options.Config` may write a self-signed cert into `SecureServing.ServerCert.CertDirectory`.

## Freedom

- Internal helper decomposition, log wording, file split.
- The order in which child lists are fetched in `buildBundle`.
- Exact wording of wrapped errors other than those named in E2.

## Notes

- The RBAC for the apiserver lives in `config/apiserver/base/rbac.yaml` (not part of this unit); a test checks that
  every gate kind's plural is listed on the `promoter-apiserver` ClusterRole.
