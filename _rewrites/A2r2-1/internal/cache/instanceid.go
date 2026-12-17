package cache

import (
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/kinds"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	argocd "github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// Stable ByObject keys. cache.Options.ByObject is matched by pointer identity, so these MUST be
// package-level pointers that never change.
var (
	secretObject      client.Object = &corev1.Secret{}
	namespaceObject   client.Object = &corev1.Namespace{}
	applicationObject client.Object = &argocd.Application{}
)

// PartitionedObjects returns every ByObject key scoped by the instance-id label: every promoter root kind
// except ControllerConfiguration (in kinds.All order), followed by the stable Secret key.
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

// PartitionedSecretObject returns the stable *corev1.Secret ByObject key.
func PartitionedSecretObject() client.Object {
	return secretObject
}

// UnpartitionedObjects returns the keys that always opt out of instance-id filtering: the stable
// *corev1.Namespace key. Argo CD Application is NOT included.
func UnpartitionedObjects() []client.Object {
	return []client.Object{namespaceObject}
}

// UnpartitionedApplicationObject returns the stable *argocd.Application ByObject key.
func UnpartitionedApplicationObject() client.Object {
	return applicationObject
}

// PartitionedControllerConfigurationObject returns the ControllerConfiguration ByObject key from
// kinds.All(utils.GetScheme()). It panics when the kind is not registered.
func PartitionedControllerConfigurationObject() client.Object {
	scheme := utils.GetScheme()
	for _, obj := range kinds.All(scheme) {
		if kinds.Kind(scheme, obj) == kinds.ControllerConfigurationKind {
			return obj
		}
	}
	panic(fmt.Sprintf("%s is not registered in the scheme", kinds.ControllerConfigurationKind))
}

// instanceIDSelector returns the label selector for an instance id: "label absent" when nil, equality otherwise.
func instanceIDSelector(instanceID *string) labels.Selector {
	if instanceID != nil {
		return labels.SelectorFromValidatedSet(labels.Set{promoterv1alpha1.InstanceIDLabel: *instanceID})
	}
	req, err := labels.NewRequirement(promoterv1alpha1.InstanceIDLabel, selection.DoesNotExist, nil)
	if err != nil {
		// The label key is a valid constant, so this cannot happen.
		panic(fmt.Sprintf("invalid instance-id label selector: %v", err))
	}
	return labels.NewSelector().Add(*req)
}

// OptionsForInstanceID returns cache options partitioned by the instance-id label.
func OptionsForInstanceID(instanceID *string, controllerNamespace string) ctrlcache.Options {
	sel := instanceIDSelector(instanceID)
	partitioned := PartitionedObjects()
	unpartitioned := UnpartitionedObjects()

	byObject := make(map[client.Object]ctrlcache.ByObject, len(partitioned)+len(unpartitioned)+1)
	for _, obj := range partitioned {
		if obj == PartitionedSecretObject() {
			byObject[obj] = ctrlcache.ByObject{Label: sel, Transform: newSecretDataTransform()}
			continue
		}
		byObject[obj] = ctrlcache.ByObject{Label: sel}
	}

	byObject[PartitionedControllerConfigurationObject()] = ctrlcache.ByObject{
		Namespaces: map[string]ctrlcache.Config{controllerNamespace: {}},
		Field:      fields.OneTermEqualSelector("metadata.name", settings.ControllerConfigurationName),
		Label:      labels.Everything(),
	}

	for _, obj := range unpartitioned {
		byObject[obj] = ctrlcache.ByObject{Label: labels.Everything()}
	}

	return ctrlcache.Options{
		ByObject:             byObject,
		DefaultLabelSelector: sel,
	}
}

// WithArgoCDApplicationIfInstalled adds Argo CD Application (unfiltered) to a copy of opts when the
// Application CRD is served by the cluster at cfg.
func WithArgoCDApplicationIfInstalled(opts ctrlcache.Options, cfg *rest.Config) (ctrlcache.Options, error) {
	installed, err := argoCDApplicationInstalled(cfg)
	if err != nil {
		return ctrlcache.Options{}, err
	}
	if !installed {
		return opts, nil
	}

	byObject := make(map[client.Object]ctrlcache.ByObject, len(opts.ByObject)+1)
	maps.Copy(byObject, opts.ByObject)
	byObject[UnpartitionedApplicationObject()] = ctrlcache.ByObject{
		Label:     labels.Everything(),
		Transform: ctrlcache.TransformStripManagedFields(),
	}
	opts.ByObject = byObject
	return opts, nil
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

// ProviderClusterCacheOptions returns cache options for kubeconfig provider clusters: only Argo CD
// Applications are cached, unfiltered, with managedFields stripped.
func ProviderClusterCacheOptions() ctrlcache.Options {
	return ctrlcache.Options{
		ByObject: map[client.Object]ctrlcache.ByObject{
			UnpartitionedApplicationObject(): {
				UnsafeDisableDeepCopy: ptr.To(true),
				Transform:             ctrlcache.TransformStripManagedFields(),
			},
		},
	}
}
