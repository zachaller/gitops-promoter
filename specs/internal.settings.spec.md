---
specmd: 1
id: internal.settings
title: Controller settings from the ControllerConfiguration resource; instance-id bootstrap
package: github.com/argoproj-labs/gitops-promoter/internal/settings
dir: internal/settings
implements:
  - internal/settings/instanceid.go
  - internal/settings/manager.go
generated: []
tests:
  - internal/settings/instanceid_test.go
test_cmd: go test ./internal/settings/
depends_on:
  - api.v1alpha1
---

## Purpose

Reads the singleton `ControllerConfiguration` (name `promoter-controller-configuration`, in the
controller's namespace) and exposes typed accessors for per-controller work-queue settings (requeue
duration, max concurrent reconciles, rate limiter), the PullRequest template, scope, feature modes and
the instance id. Also holds the process-wide controller instance id read once at startup
(`BootstrapControllerInstanceID`) that cache partitioning ([[internal.cache]]) and controllers use.

## Concepts

- **cached read**: through `Manager.client` (manager cache); requires the cache to be started (use in
  Reconcile).
- **direct read**: through `Manager.apiReader` (non-cached); safe during `SetupWithManager`. Methods
  named `...Direct` use it.

## API

```go
package settings

import (
	"context"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ControllerConfigurationName is the name of the global controller configuration resource.
const ControllerConfigurationName = "promoter-controller-configuration"

// ControllerConfigurationTypes is the set of per-controller configuration types with a WorkQueue.
type ControllerConfigurationTypes interface {
	promoterv1alpha1.PromotionStrategyConfiguration |
		promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration |
		promoterv1alpha1.ChangeTransferPolicyConfiguration |
		promoterv1alpha1.PullRequestConfiguration |
		promoterv1alpha1.CommitStatusConfiguration |
		promoterv1alpha1.ArgoCDCommitStatusConfiguration |
		promoterv1alpha1.TimedCommitStatusConfiguration |
		promoterv1alpha1.GitCommitStatusConfiguration |
		promoterv1alpha1.WebRequestCommitStatusConfiguration |
		promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration |
		promoterv1alpha1.ScheduledCommitStatusConfiguration |
		promoterv1alpha1.RestoreActiveCommitConfiguration
}

// ControllerResultTypes constrains rate-limiter request types (ctrl.Request, mcreconcile.Request).
type ControllerResultTypes interface {
	comparable
}

// ManagerConfig holds static configuration for the Manager.
type ManagerConfig struct {
	// ControllerNamespace is where the controller runs and where ControllerConfiguration lives.
	ControllerNamespace string
}

// Manager reads the ControllerConfiguration.
type Manager struct {
	client    client.Client // cached client
	apiReader client.Reader // non-cached reader
	config    ManagerConfig
}

// NewManager returns a Manager using client for cached reads and apiReader for direct reads.
func NewManager(client client.Client, apiReader client.Reader, config ManagerConfig) *Manager

func (m *Manager) GetControllerNamespace() string
func (m *Manager) GetInstanceID(ctx context.Context) (*string, error)                         // cached; copy of spec.instanceID (B2, S2)
func (m *Manager) EnsureInstanceIDStable(ctx context.Context) error                           // B9
func (m *Manager) GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect(ctx context.Context) (bool, error)
func (m *Manager) GetPullRequestControllersTemplate(ctx context.Context) (promoterv1alpha1.PullRequestTemplate, error)
func (m *Manager) GetScopeDirect(ctx context.Context) (promoterv1alpha1.ControllerScope, error) // B5
func (m *Manager) GetClusterScmProviderModeDirect(ctx context.Context) (promoterv1alpha1.FeatureMode, error)
func (m *Manager) GetClusterScmProviderMode(ctx context.Context) (promoterv1alpha1.FeatureMode, error)
func (m *Manager) GetWebRequestCommitStatusNamespaceMetadata(ctx context.Context) (promoterv1alpha1.FeatureMode, error)

// GetRequeueDuration returns WorkQueue.RequeueDuration for controller type T (cached read).
func GetRequeueDuration[T ControllerConfigurationTypes](ctx context.Context, m *Manager) (time.Duration, error)

// GetMaxConcurrentReconcilesDirect returns WorkQueue.MaxConcurrentReconciles for T (direct read).
func GetMaxConcurrentReconcilesDirect[T ControllerConfigurationTypes](ctx context.Context, m *Manager) (int, error)

// GetRateLimiterDirect builds the rate limiter configured for T (direct read; B7, B8).
func GetRateLimiterDirect[T ControllerConfigurationTypes, R ControllerResultTypes](ctx context.Context, m *Manager) (workqueue.TypedRateLimiter[R], error)

// BootstrapControllerInstanceID reads spec.instanceID once via a direct API client and caches it (B10).
func BootstrapControllerInstanceID(ctx context.Context, cfg *rest.Config, namespace string) error

// ControllerInstanceID returns the bootstrapped instance id (nil when unset). Panics before bootstrap (B11).
func ControllerInstanceID() *string

// SetControllerInstanceIDForTest marks bootstrapped with id and returns a restore func (B12).
func SetControllerInstanceIDForTest(id *string) (restore func())

// ResetControllerInstanceIDForTest clears the bootstrap cache (B12).
func ResetControllerInstanceIDForTest()

// DriftMessage formats a drift error message for cached vs live instance IDs (L2).
func DriftMessage(cached, live *string) string
```

## Behavior

- **B1** All reads `Get` the `ControllerConfiguration` with key `{Name: ControllerConfigurationName,
  Namespace: m.config.ControllerNamespace}`; cached reads via `m.client`, direct reads via
  `m.apiReader`. Cached reads pass `client.UnsafeDisableDeepCopy` as a Get option, so the object they
  fill is shared with the informer cache (see S2). A Get failure is wrapped (`failed to get global promotion configuration: %w`), and
  accessors wrap again (`failed to get controller configuration: %w`), keeping the cause (so
  `k8serrors.IsNotFound` still works on the result).
- **B2** Accessors return these spec fields:
  `GetInstanceID` → a new pointer to a copy of `*Spec.InstanceID`, or nil when it is nil (cached,
  errors not further wrapped);
  `GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect` → `Spec.ArgoCDCommitStatus.WatchLocalApplications` (direct);
  `GetPullRequestControllersTemplate` → `Spec.PullRequest.Template` (cached);
  `GetClusterScmProviderModeDirect` → `Spec.ClusterScmProvider.Mode` (direct);
  `GetClusterScmProviderMode` → `Spec.ClusterScmProvider.Mode` (cached);
  `GetWebRequestCommitStatusNamespaceMetadata` → `Spec.WebRequestCommitStatus.NamespaceMetadata` (cached);
  `GetControllerNamespace` → `config.ControllerNamespace` (no read).
- **B3** The WorkQueue for type T is selected from the spec field of the same name:
  `PromotionStrategyConfiguration`→`Spec.PromotionStrategy`, `ChangeTransferPolicyHistoryConfiguration`→`Spec.ChangeTransferPolicyHistory`,
  `ChangeTransferPolicyConfiguration`→`Spec.ChangeTransferPolicy`, `PullRequestConfiguration`→`Spec.PullRequest`,
  `CommitStatusConfiguration`→`Spec.CommitStatus`, `ArgoCDCommitStatusConfiguration`→`Spec.ArgoCDCommitStatus`,
  `TimedCommitStatusConfiguration`→`Spec.TimedCommitStatus`, `GitCommitStatusConfiguration`→`Spec.GitCommitStatus`,
  `WebRequestCommitStatusConfiguration`→`Spec.WebRequestCommitStatus`,
  `DependentsSuccessfulCommitStatusConfiguration`→`Spec.DependentsSuccessfulCommitStatus`,
  `ScheduledCommitStatusConfiguration`→`Spec.ScheduledCommitStatus`, `RestoreActiveCommitConfiguration`→`Spec.RestoreActiveCommit`;
  each `.WorkQueue`, returned as a deep copy (`DeepCopyInto` a fresh `WorkQueue`) so the result shares
  no slices or pointers with the cached object.
- **B4** `GetRequeueDuration` returns `WorkQueue.RequeueDuration.Duration` (cached read);
  `GetMaxConcurrentReconcilesDirect` returns `WorkQueue.MaxConcurrentReconciles` (direct read).
- **B5** `GetScopeDirect` returns `Spec.Scope` (direct). When the Get fails with NotFound, the error MUST
  wrap the cause and read
  `ControllerConfiguration "promoter-controller-configuration" not found in namespace "<ns>" (required before controller start): <cause>`;
  other errors are returned as is (already wrapped per B1).
- **B6** `GetRateLimiterDirect` reads `WorkQueue.RateLimiter` (direct) and builds a limiter (B7);
  build failures → `failed to build rate limiter: %w`.
- **B7** Rate limiter construction from `promoterv1alpha1.RateLimiter`:
  - if any leaf (`FastSlow`, `ExponentialFailure`, `Bucket`) is set on the top level, build the leaf
    (first non-nil in that order wins);
  - else if `MaxOf` is non-empty, build each entry as a leaf and combine with
    `workqueue.NewTypedMaxOfRateLimiter`; a failing entry → `failed to build nested rate limiter: %w`;
  - else error `no valid rate limiter configuration found`.
- **B8** Leaves: FastSlow → `workqueue.NewTypedItemFastSlowRateLimiter[R](FastDelay.Duration,
  SlowDelay.Duration, MaxFastAttempts)`; ExponentialFailure →
  `workqueue.NewTypedItemExponentialFailureRateLimiter[R](BaseDelay.Duration, MaxDelay.Duration)`;
  Bucket → `&workqueue.TypedBucketRateLimiter[R]{Limiter: rate.NewLimiter(rate.Limit(Qps), Bucket)}`;
  none set → `no valid rate limiter configuration found`.
- **B9** `EnsureInstanceIDStable`: read live id with `GetInstanceID` (error →
  `read live ControllerConfiguration instanceID: %w`); compare with `ControllerInstanceID()` using
  pointer-value equality (both nil equal; both non-nil equal when strings equal). Equal → nil;
  otherwise an error whose message is exactly `DriftMessage(cached, live)`.
- **B10** `BootstrapControllerInstanceID`: if already bootstrapped return nil immediately WITHOUT using
  `cfg` (tests pass a nil cfg). Otherwise build a fresh scheme with `promoterv1alpha1.AddToScheme`, a
  direct `client.New(cfg, …)` (error → `failed to create bootstrap client: %w`), Get the
  ControllerConfiguration in `namespace` (error →
  `failed to get ControllerConfiguration "promoter-controller-configuration": %w`), then cache
  `Spec.InstanceID` (may be nil) and mark bootstrapped.
- **B11** `ControllerInstanceID` returns the cached pointer; if not bootstrapped it MUST panic (message
  `settings.ControllerInstanceID called before settings.BootstrapControllerInstanceID`).
- **B12** `SetControllerInstanceIDForTest(id)` sets the cached id and bootstrapped=true, returning a func
  that restores the previous id and bootstrapped flag. `ResetControllerInstanceIDForTest` sets id=nil and
  bootstrapped=false.

## Errors

- **E1** Unsupported T in the WorkQueue switch (unreachable via the constraint) →
  `unsupported configuration type: %T`.

## Literals

- **L1** `ControllerConfigurationName` = `promoter-controller-configuration`.
- **L2** `DriftMessage` = `ControllerConfiguration.spec.instanceID drifted since startup (cached <c>, live <l>)`
  where a nil pointer renders as `<unset>`.

## State and Concurrency

- **S1** The bootstrapped instance id and flag are package globals guarded by a `sync.RWMutex`; tests
  swap them while reconciler goroutines read concurrently.
- **S2** The ControllerConfiguration obtained by cached reads is the informer's own object and MUST be
  treated as read-only: no accessor mutates it or returns anything that aliases it (scalars, value
  copies, `GetInstanceID`'s copied pointer, the deep-copied WorkQueue; `PullRequestTemplate` is
  returned by value). Direct (`apiReader`) reads and `BootstrapControllerInstanceID` are unaffected.

## Freedom

- Wrapping text other than B5, B10 prefixes and L2; helper decomposition (generic helper with a type
  switch is natural).
