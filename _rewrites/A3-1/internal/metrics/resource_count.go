package metrics

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/kinds"
	"github.com/argoproj-labs/gitops-promoter/internal/types/conditions"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// readinessBuckets enumerates all values of the `readiness` label, in this order.
var readinessBuckets = []string{"True", "False", "Unknown", ""}

const resourceCountInterval = 30 * time.Second

// conditionsGetter is implemented by promoter resources exposing their status conditions.
type conditionsGetter interface {
	GetConditions() *[]metav1.Condition
}

// readinessFromObject returns the status of obj's Ready condition, or "" when there is none.
func readinessFromObject(obj any) string {
	cg, ok := obj.(conditionsGetter)
	if !ok {
		return ""
	}
	conds := cg.GetConditions()
	if conds == nil {
		return ""
	}
	for _, c := range *conds {
		if c.Type == string(conditions.Ready) {
			return string(c.Status)
		}
	}
	return ""
}

// resourceCountInformerSource is the cache subset used for counting; cache.Cache satisfies it.
type resourceCountInformerSource interface {
	List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
}

// setResourceCounts sets every readiness bucket of kind from counts (missing buckets are 0).
func setResourceCounts(kind string, counts map[string]int) {
	for _, r := range readinessBuckets {
		kubernetesResources.WithLabelValues(kind, r).Set(float64(counts[r]))
	}
}

// countKind lists every object of obj's kind and counts them by readiness.
func countKind(ctx context.Context, c resourceCountInformerSource, obj client.Object) (map[string]int, error) {
	scheme := utils.GetScheme()
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return nil, fmt.Errorf("failed to get GVK: %w", err)
	}
	listObj, err := scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err != nil {
		return nil, fmt.Errorf("failed to create list object for %s: %w", gvk.Kind, err)
	}
	list, ok := listObj.(client.ObjectList)
	if !ok {
		return nil, fmt.Errorf("list type for %s is not a client.ObjectList", gvk.Kind)
	}
	if err := c.List(ctx, list, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("failed to list %s: %w", gvk.Kind, err)
	}
	counts := map[string]int{}
	if err := meta.EachListItem(list, func(item runtime.Object) error {
		counts[readinessFromObject(item)]++
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to iterate %s items: %w", gvk.Kind, err)
	}
	return counts, nil
}

// refreshKubernetesResourceCounts updates promoter_kubernetes_resources once.
func refreshKubernetesResourceCounts(ctx context.Context, c resourceCountInformerSource, log logr.Logger, clusterScmProviderEnabled bool) {
	scheme := utils.GetScheme()
	for _, obj := range kinds.All(scheme) {
		kind := kinds.Kind(scheme, obj)
		if kind == kinds.ControllerConfigurationKind {
			continue
		}
		if kind == v1alpha1.ClusterScmProviderKind && !clusterScmProviderEnabled {
			continue
		}
		counts, err := countKind(ctx, c, obj)
		if err != nil {
			log.Error(err, "counting resources for promoter_kubernetes_resources metric", "kind", kind)
			setResourceCounts(kind, nil)
			continue
		}
		setResourceCounts(kind, counts)
	}
}

// ResourceCountRunnable periodically refreshes promoter_kubernetes_resources. It implements manager.Runnable.
type ResourceCountRunnable struct {
	// Cache is the informer source the resources are counted from.
	Cache resourceCountInformerSource
	// ClusterScmProviderEnabled controls whether ClusterScmProviders are counted.
	ClusterScmProviderEnabled bool
	// tickInterval is the delay between refreshes; <= 0 means resourceCountInterval.
	tickInterval time.Duration
}

// NewResourceCountRunnable returns a runnable that counts resources from the given cache.
func NewResourceCountRunnable(c cache.Cache, clusterScmProviderEnabled bool) *ResourceCountRunnable {
	return &ResourceCountRunnable{
		Cache:                     c,
		ClusterScmProviderEnabled: clusterScmProviderEnabled,
	}
}

// Start refreshes the resource counts immediately and then periodically until ctx is done.
func (r *ResourceCountRunnable) Start(ctx context.Context) error {
	if r.Cache == nil {
		return errors.New("resource count runnable cache is nil")
	}
	log := ctrl.Log.WithName("promoter-resource-counts")
	refreshKubernetesResourceCounts(ctx, r.Cache, log, r.ClusterScmProviderEnabled)

	interval := r.tickInterval
	if interval <= 0 {
		interval = resourceCountInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			refreshKubernetesResourceCounts(ctx, r.Cache, log, r.ClusterScmProviderEnabled)
		}
	}
}
