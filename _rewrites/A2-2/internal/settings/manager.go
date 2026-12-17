// Package settings reads the global ControllerConfiguration resource and exposes typed accessors for
// per-controller settings.
package settings

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/time/rate"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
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
func NewManager(client client.Client, apiReader client.Reader, config ManagerConfig) *Manager {
	return &Manager{
		client:    client,
		apiReader: apiReader,
		config:    config,
	}
}

// GetControllerNamespace returns the namespace the controller runs in.
func (m *Manager) GetControllerNamespace() string {
	return m.config.ControllerNamespace
}

func (m *Manager) configurationKey() client.ObjectKey {
	return client.ObjectKey{Name: ControllerConfigurationName, Namespace: m.config.ControllerNamespace}
}

// getControllerConfiguration reads the ControllerConfiguration through the cached client.
func (m *Manager) getControllerConfiguration(ctx context.Context) (*promoterv1alpha1.ControllerConfiguration, error) {
	return getControllerConfigurationFrom(ctx, m.client, m.configurationKey())
}

// getControllerConfigurationDirect reads the ControllerConfiguration through the non-cached reader.
func (m *Manager) getControllerConfigurationDirect(ctx context.Context) (*promoterv1alpha1.ControllerConfiguration, error) {
	return getControllerConfigurationFrom(ctx, m.apiReader, m.configurationKey())
}

func getControllerConfigurationFrom(ctx context.Context, reader client.Reader, key client.ObjectKey) (*promoterv1alpha1.ControllerConfiguration, error) {
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := reader.Get(ctx, key, cc); err != nil {
		return nil, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return cc, nil
}

// GetInstanceID returns spec.instanceID from the ControllerConfiguration (cached read).
func (m *Manager) GetInstanceID(ctx context.Context) (*string, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	return cc.Spec.InstanceID, nil
}

// EnsureInstanceIDStable returns an error when the live spec.instanceID differs from the id bootstrapped at
// startup.
func (m *Manager) EnsureInstanceIDStable(ctx context.Context) error {
	live, err := m.GetInstanceID(ctx)
	if err != nil {
		return fmt.Errorf("read live ControllerConfiguration instanceID: %w", err)
	}
	cached := ControllerInstanceID()
	if instanceIDsEqual(cached, live) {
		return nil
	}
	return errors.New(DriftMessage(cached, live))
}

func instanceIDsEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect returns
// spec.argocdCommitStatus.watchLocalApplications (direct read).
func (m *Manager) GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect(ctx context.Context) (bool, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ArgoCDCommitStatus.WatchLocalApplications, nil
}

// GetPullRequestControllersTemplate returns spec.pullRequest.template (cached read).
func (m *Manager) GetPullRequestControllersTemplate(ctx context.Context) (promoterv1alpha1.PullRequestTemplate, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return promoterv1alpha1.PullRequestTemplate{}, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.PullRequest.Template, nil
}

// GetScopeDirect returns spec.scope (direct read).
func (m *Manager) GetScopeDirect(ctx context.Context) (promoterv1alpha1.ControllerScope, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return "", fmt.Errorf("ControllerConfiguration %q not found in namespace %q (required before controller start): %w",
				ControllerConfigurationName, m.config.ControllerNamespace, err)
		}
		return "", err
	}
	return cc.Spec.Scope, nil
}

// GetClusterScmProviderModeDirect returns spec.clusterScmProvider.mode (direct read).
func (m *Manager) GetClusterScmProviderModeDirect(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ClusterScmProvider.Mode, nil
}

// GetClusterScmProviderMode returns spec.clusterScmProvider.mode (cached read).
func (m *Manager) GetClusterScmProviderMode(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ClusterScmProvider.Mode, nil
}

// GetWebRequestCommitStatusNamespaceMetadata returns spec.webRequestCommitStatus.namespaceMetadata (cached read).
func (m *Manager) GetWebRequestCommitStatusNamespaceMetadata(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.WebRequestCommitStatus.NamespaceMetadata, nil
}

// workQueueFor selects the WorkQueue of controller configuration type T from spec.
func workQueueFor[T ControllerConfigurationTypes](spec promoterv1alpha1.ControllerConfigurationSpec) (promoterv1alpha1.WorkQueue, error) {
	var zero T
	switch any(zero).(type) {
	case promoterv1alpha1.PromotionStrategyConfiguration:
		return spec.PromotionStrategy.WorkQueue, nil
	case promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration:
		return spec.ChangeTransferPolicyHistory.WorkQueue, nil
	case promoterv1alpha1.ChangeTransferPolicyConfiguration:
		return spec.ChangeTransferPolicy.WorkQueue, nil
	case promoterv1alpha1.PullRequestConfiguration:
		return spec.PullRequest.WorkQueue, nil
	case promoterv1alpha1.CommitStatusConfiguration:
		return spec.CommitStatus.WorkQueue, nil
	case promoterv1alpha1.ArgoCDCommitStatusConfiguration:
		return spec.ArgoCDCommitStatus.WorkQueue, nil
	case promoterv1alpha1.TimedCommitStatusConfiguration:
		return spec.TimedCommitStatus.WorkQueue, nil
	case promoterv1alpha1.GitCommitStatusConfiguration:
		return spec.GitCommitStatus.WorkQueue, nil
	case promoterv1alpha1.WebRequestCommitStatusConfiguration:
		return spec.WebRequestCommitStatus.WorkQueue, nil
	case promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration:
		return spec.DependentsSuccessfulCommitStatus.WorkQueue, nil
	case promoterv1alpha1.ScheduledCommitStatusConfiguration:
		return spec.ScheduledCommitStatus.WorkQueue, nil
	case promoterv1alpha1.RestoreActiveCommitConfiguration:
		return spec.RestoreActiveCommit.WorkQueue, nil
	default:
		return promoterv1alpha1.WorkQueue{}, fmt.Errorf("unsupported configuration type: %T", zero)
	}
}

// GetRequeueDuration returns WorkQueue.RequeueDuration for controller type T (cached read).
func GetRequeueDuration[T ControllerConfigurationTypes](ctx context.Context, m *Manager) (time.Duration, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	wq, err := workQueueFor[T](cc.Spec)
	if err != nil {
		return 0, err
	}
	return wq.RequeueDuration.Duration, nil
}

// GetMaxConcurrentReconcilesDirect returns WorkQueue.MaxConcurrentReconciles for T (direct read).
func GetMaxConcurrentReconcilesDirect[T ControllerConfigurationTypes](ctx context.Context, m *Manager) (int, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	wq, err := workQueueFor[T](cc.Spec)
	if err != nil {
		return 0, err
	}
	return wq.MaxConcurrentReconciles, nil
}

// GetRateLimiterDirect builds the rate limiter configured for T (direct read).
func GetRateLimiterDirect[T ControllerConfigurationTypes, R ControllerResultTypes](ctx context.Context, m *Manager) (workqueue.TypedRateLimiter[R], error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	wq, err := workQueueFor[T](cc.Spec)
	if err != nil {
		return nil, err
	}
	limiter, err := buildRateLimiter[R](wq.RateLimiter)
	if err != nil {
		return nil, fmt.Errorf("failed to build rate limiter: %w", err)
	}
	return limiter, nil
}

// buildRateLimiter builds a typed rate limiter from its API representation.
func buildRateLimiter[R ControllerResultTypes](rl promoterv1alpha1.RateLimiter) (workqueue.TypedRateLimiter[R], error) {
	if rl.FastSlow != nil || rl.ExponentialFailure != nil || rl.Bucket != nil {
		return buildLeafRateLimiter[R](rl.RateLimiterTypes)
	}
	if len(rl.MaxOf) > 0 {
		limiters := make([]workqueue.TypedRateLimiter[R], 0, len(rl.MaxOf))
		for _, entry := range rl.MaxOf {
			l, err := buildLeafRateLimiter[R](entry)
			if err != nil {
				return nil, fmt.Errorf("failed to build nested rate limiter: %w", err)
			}
			limiters = append(limiters, l)
		}
		return workqueue.NewTypedMaxOfRateLimiter(limiters...), nil
	}
	return nil, errors.New("no valid rate limiter configuration found")
}

// buildLeafRateLimiter builds the first configured leaf rate limiter (FastSlow, ExponentialFailure, Bucket).
func buildLeafRateLimiter[R ControllerResultTypes](rl promoterv1alpha1.RateLimiterTypes) (workqueue.TypedRateLimiter[R], error) {
	switch {
	case rl.FastSlow != nil:
		return workqueue.NewTypedItemFastSlowRateLimiter[R](rl.FastSlow.FastDelay.Duration, rl.FastSlow.SlowDelay.Duration, rl.FastSlow.MaxFastAttempts), nil
	case rl.ExponentialFailure != nil:
		return workqueue.NewTypedItemExponentialFailureRateLimiter[R](rl.ExponentialFailure.BaseDelay.Duration, rl.ExponentialFailure.MaxDelay.Duration), nil
	case rl.Bucket != nil:
		return &workqueue.TypedBucketRateLimiter[R]{Limiter: rate.NewLimiter(rate.Limit(rl.Bucket.Qps), rl.Bucket.Bucket)}, nil
	default:
		return nil, errors.New("no valid rate limiter configuration found")
	}
}
