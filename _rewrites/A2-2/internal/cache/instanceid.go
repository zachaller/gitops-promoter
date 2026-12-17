package cache

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/kinds"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// Stable ByObject keys. cache.Options.ByObject is matched by pointer identity, so these must never be
// re-allocated.
var (
	secretObject      client.Object = &corev1.Secret{}
	namespaceObject   client.Object = &corev1.Namespace{}
	applicationObject client.Object = &argocd.Application{}
)

// PartitionedSecretObject returns the stable *corev1.Secret ByObject key.
func PartitionedSecretObject() client.Object {
	return secretObject
}

// UnpartitionedApplicationObject returns the stable *argocd.Application ByObject key.
func UnpartitionedApplicationObject() client.Object {
	return applicationObject
}

// UnpartitionedObjects returns the keys that always opt out of instance-id filtering: exactly the stable
// *corev1.Namespace key. Argo CD Application is not included.
func UnpartitionedObjects() []client.Object {
	return []client.Object{namespaceObject}
}

// PartitionedControllerConfigurationObject returns the ControllerConfiguration key from kinds.All.
func PartitionedControllerConfigurationObject() client.Object {
	scheme := utils.GetScheme()
	for _, obj := range kinds.All(scheme) {
		if kinds.Kind(scheme, obj) == kinds.ControllerConfigurationKind {
			return obj
		}
	}
	panic(fmt.Sprintf("%s not found in scheme", kinds.ControllerConfigurationKind))
}

// PartitionedObjects returns every ByObject key scoped by the instance-id label: every promoter kind except
// ControllerConfiguration (in kinds.All order), followed by the Secret key.
func PartitionedObjects() []client.Object {
	scheme := utils.GetScheme()
	all := kinds.All(scheme)
	out := make([]client.Object, 0, len(all)+1)
	for _, obj := range all {
		if kinds.Kind(scheme, obj) == kinds.ControllerConfigurationKind {
			continue
		}
		out = append(out, obj)
	}
	return append(out, PartitionedSecretObject())
}

// instanceIDSelector returns the label selector for the given instance id: "label absent" when nil,
// equality otherwise.
func instanceIDSelector(instanceID *string) labels.Selector {
	if instanceID == nil {
		req, err := labels.NewRequirement(promoterv1alpha1.InstanceIDLabel, selection.DoesNotExist, nil)
		if err != nil {
			panic(fmt.Sprintf("invalid instance-id requirement: %v", err))
		}
		return labels.NewSelector().Add(*req)
	}
	return labels.SelectorFromSet(labels.Set{promoterv1alpha1.InstanceIDLabel: *instanceID})
}

// OptionsForInstanceID returns cache options partitioned by the instance-id label.
func OptionsForInstanceID(instanceID *string, controllerNamespace string) cache.Options {
	sel := instanceIDSelector(instanceID)
	partitioned := PartitionedObjects()
	unpartitioned := UnpartitionedObjects()
	byObject := make(map[client.Object]cache.ByObject, len(partitioned)+len(unpartitioned)+1)

	secretKey := PartitionedSecretObject()
	for _, obj := range partitioned {
		if obj == secretKey {
			byObject[obj] = cache.ByObject{Label: sel, Transform: newSecretDataTransform()}
			continue
		}
		byObject[obj] = cache.ByObject{Label: sel}
	}

	byObject[PartitionedControllerConfigurationObject()] = cache.ByObject{
		Namespaces: map[string]cache.Config{controllerNamespace: {}},
		Field:      fields.OneTermEqualSelector("metadata.name", settings.ControllerConfigurationName),
		Label:      labels.Everything(),
	}

	for _, obj := range unpartitioned {
		byObject[obj] = cache.ByObject{Label: labels.Everything()}
	}

	return cache.Options{
		ByObject:             byObject,
		DefaultLabelSelector: sel,
	}
}

// WithArgoCDApplicationIfInstalled adds Argo CD Application (unfiltered) to a copy of opts when the
// Application CRD is served by the cluster at cfg.
func WithArgoCDApplicationIfInstalled(opts cache.Options, cfg *rest.Config) (cache.Options, error) {
	installed, err := argoCDApplicationInstalled(cfg)
	if err != nil {
		return cache.Options{}, err
	}
	if !installed {
		return opts, nil
	}

	byObject := make(map[client.Object]cache.ByObject, len(opts.ByObject)+1)
	for k, v := range opts.ByObject {
		byObject[k] = v
	}
	byObject[UnpartitionedApplicationObject()] = cache.ByObject{Label: labels.Everything()}

	out := opts
	out.ByObject = byObject
	return out, nil
}

// argoCDApplicationInstalled reports whether the cluster serves the Argo CD Application kind.
func argoCDApplicationInstalled(cfg *rest.Config) (bool, error) {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return false, fmt.Errorf("failed to create HTTP client for Argo CD Application discovery: %w", err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	if err != nil {
		return false, fmt.Errorf("failed to create REST mapper for Argo CD Application discovery: %w", err)
	}
	gk := schema.GroupKind{Group: argocd.SchemeGroupVersion.Group, Kind: "Application"}
	if _, err := mapper.RESTMapping(gk, argocd.SchemeGroupVersion.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to discover Argo CD Application CRD: %w", err)
	}
	return true, nil
}

// ProviderClusterCacheOptions returns cache options for kubeconfig provider clusters.
func ProviderClusterCacheOptions() cache.Options {
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			UnpartitionedApplicationObject(): {UnsafeDisableDeepCopy: ptr.To(true)},
		},
	}
}
