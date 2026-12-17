/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package settings reads the ControllerConfiguration resource and exposes typed accessors for the
// controllers' settings, plus the process-wide controller instance id.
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

// errNoValidRateLimiter is returned when a rate limiter configuration sets no limiter.
var errNoValidRateLimiter = errors.New("no valid rate limiter configuration found")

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

// GetInstanceID returns a copy of spec.instanceID (nil when unset), using a cached read.
func (m *Manager) GetInstanceID(ctx context.Context) (*string, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	if cc.Spec.InstanceID == nil {
		return nil, nil
	}
	id := *cc.Spec.InstanceID
	return &id, nil
}

// GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect returns
// spec.argocdCommitStatus.watchLocalApplications, using a direct read.
func (m *Manager) GetArgoCDCommitStatusControllersWatchLocalApplicationsDirect(ctx context.Context) (bool, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ArgoCDCommitStatus.WatchLocalApplications, nil
}

// GetPullRequestControllersTemplate returns spec.pullRequest.template, using a cached read.
func (m *Manager) GetPullRequestControllersTemplate(ctx context.Context) (promoterv1alpha1.PullRequestTemplate, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return promoterv1alpha1.PullRequestTemplate{}, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.PullRequest.Template, nil
}

// GetScopeDirect returns spec.scope, using a direct read.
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

// GetClusterScmProviderModeDirect returns spec.clusterScmProvider.mode, using a direct read.
func (m *Manager) GetClusterScmProviderModeDirect(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfigurationDirect(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ClusterScmProvider.Mode, nil
}

// GetClusterScmProviderMode returns spec.clusterScmProvider.mode, using a cached read.
func (m *Manager) GetClusterScmProviderMode(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.ClusterScmProvider.Mode, nil
}

// GetWebRequestCommitStatusNamespaceMetadata returns spec.webRequestCommitStatus.namespaceMetadata,
// using a cached read.
func (m *Manager) GetWebRequestCommitStatusNamespaceMetadata(ctx context.Context) (promoterv1alpha1.FeatureMode, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get controller configuration: %w", err)
	}
	return cc.Spec.WebRequestCommitStatus.NamespaceMetadata, nil
}

// GetRequeueDuration returns WorkQueue.RequeueDuration for controller type T (cached read).
func GetRequeueDuration[T ControllerConfigurationTypes](ctx context.Context, m *Manager) (time.Duration, error) {
	cc, err := m.getControllerConfiguration(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get controller configuration: %w", err)
	}
	wq, err := workQueueFor[T](cc)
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
	wq, err := workQueueFor[T](cc)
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
	wq, err := workQueueFor[T](cc)
	if err != nil {
		return nil, err
	}
	limiter, err := buildRateLimiter[R](wq.RateLimiter)
	if err != nil {
		return nil, fmt.Errorf("failed to build rate limiter: %w", err)
	}
	return limiter, nil
}

// getControllerConfiguration reads the ControllerConfiguration through the manager cache. The returned
// object is shared with the informer cache and MUST NOT be mutated or aliased by callers.
func (m *Manager) getControllerConfiguration(ctx context.Context) (*promoterv1alpha1.ControllerConfiguration, error) {
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := m.client.Get(ctx, m.configurationKey(), cc, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return cc, nil
}

// getControllerConfigurationDirect reads the ControllerConfiguration through the non-cached reader.
func (m *Manager) getControllerConfigurationDirect(ctx context.Context) (*promoterv1alpha1.ControllerConfiguration, error) {
	cc := &promoterv1alpha1.ControllerConfiguration{}
	if err := m.apiReader.Get(ctx, m.configurationKey(), cc); err != nil {
		return nil, fmt.Errorf("failed to get global promotion configuration: %w", err)
	}
	return cc, nil
}

func (m *Manager) configurationKey() client.ObjectKey {
	return client.ObjectKey{Name: ControllerConfigurationName, Namespace: m.config.ControllerNamespace}
}

// workQueueFor returns a deep copy of the WorkQueue configured for controller type T.
func workQueueFor[T ControllerConfigurationTypes](cc *promoterv1alpha1.ControllerConfiguration) (promoterv1alpha1.WorkQueue, error) {
	var src *promoterv1alpha1.WorkQueue
	var zero T
	switch any(zero).(type) {
	case promoterv1alpha1.PromotionStrategyConfiguration:
		src = &cc.Spec.PromotionStrategy.WorkQueue
	case promoterv1alpha1.ChangeTransferPolicyHistoryConfiguration:
		src = &cc.Spec.ChangeTransferPolicyHistory.WorkQueue
	case promoterv1alpha1.ChangeTransferPolicyConfiguration:
		src = &cc.Spec.ChangeTransferPolicy.WorkQueue
	case promoterv1alpha1.PullRequestConfiguration:
		src = &cc.Spec.PullRequest.WorkQueue
	case promoterv1alpha1.CommitStatusConfiguration:
		src = &cc.Spec.CommitStatus.WorkQueue
	case promoterv1alpha1.ArgoCDCommitStatusConfiguration:
		src = &cc.Spec.ArgoCDCommitStatus.WorkQueue
	case promoterv1alpha1.TimedCommitStatusConfiguration:
		src = &cc.Spec.TimedCommitStatus.WorkQueue
	case promoterv1alpha1.GitCommitStatusConfiguration:
		src = &cc.Spec.GitCommitStatus.WorkQueue
	case promoterv1alpha1.WebRequestCommitStatusConfiguration:
		src = &cc.Spec.WebRequestCommitStatus.WorkQueue
	case promoterv1alpha1.DependentsSuccessfulCommitStatusConfiguration:
		src = &cc.Spec.DependentsSuccessfulCommitStatus.WorkQueue
	case promoterv1alpha1.ScheduledCommitStatusConfiguration:
		src = &cc.Spec.ScheduledCommitStatus.WorkQueue
	case promoterv1alpha1.RestoreActiveCommitConfiguration:
		src = &cc.Spec.RestoreActiveCommit.WorkQueue
	default:
		return promoterv1alpha1.WorkQueue{}, fmt.Errorf("unsupported configuration type: %T", zero)
	}

	var out promoterv1alpha1.WorkQueue
	src.DeepCopyInto(&out)
	return out, nil
}

// buildRateLimiter builds the rate limiter described by cfg: a top-level leaf if one is set, otherwise
// the maximum of every MaxOf entry.
func buildRateLimiter[R ControllerResultTypes](cfg promoterv1alpha1.RateLimiter) (workqueue.TypedRateLimiter[R], error) {
	if cfg.FastSlow != nil || cfg.ExponentialFailure != nil || cfg.Bucket != nil {
		return buildLeafRateLimiter[R](cfg.RateLimiterTypes)
	}

	if len(cfg.MaxOf) > 0 {
		limiters := make([]workqueue.TypedRateLimiter[R], 0, len(cfg.MaxOf))
		for _, entry := range cfg.MaxOf {
			limiter, err := buildLeafRateLimiter[R](entry)
			if err != nil {
				return nil, fmt.Errorf("failed to build nested rate limiter: %w", err)
			}
			limiters = append(limiters, limiter)
		}
		return workqueue.NewTypedMaxOfRateLimiter(limiters...), nil
	}

	return nil, errNoValidRateLimiter
}

// buildLeafRateLimiter builds a single (non-composite) rate limiter; the first set field wins.
func buildLeafRateLimiter[R ControllerResultTypes](cfg promoterv1alpha1.RateLimiterTypes) (workqueue.TypedRateLimiter[R], error) {
	switch {
	case cfg.FastSlow != nil:
		return workqueue.NewTypedItemFastSlowRateLimiter[R](
			cfg.FastSlow.FastDelay.Duration,
			cfg.FastSlow.SlowDelay.Duration,
			cfg.FastSlow.MaxFastAttempts,
		), nil
	case cfg.ExponentialFailure != nil:
		return workqueue.NewTypedItemExponentialFailureRateLimiter[R](
			cfg.ExponentialFailure.BaseDelay.Duration,
			cfg.ExponentialFailure.MaxDelay.Duration,
		), nil
	case cfg.Bucket != nil:
		return &workqueue.TypedBucketRateLimiter[R]{
			Limiter: rate.NewLimiter(rate.Limit(cfg.Bucket.Qps), cfg.Bucket.Bucket),
		}, nil
	default:
		return nil, errNoValidRateLimiter
	}
}
