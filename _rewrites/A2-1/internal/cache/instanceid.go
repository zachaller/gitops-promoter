package cache

import (
	"fmt"
	"maps"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/kinds"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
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
)

// Stable ByObject keys: cache.Options.ByObject is matched by pointer identity.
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

// UnpartitionedObjects returns the keys that always opt out of instance-id filtering: types read
// through the manager cache that never carry the instance-id label. Argo CD Application is not
// included (see WithArgoCDApplicationIfInstalled).
func UnpartitionedObjects() []client.Object {
	return []client.Object{namespaceObject}
}

// PartitionedControllerConfigurationObject returns the stable ControllerConfiguration key from
// kinds.All. It panics when the scheme has no ControllerConfiguration kind.
func PartitionedControllerConfigurationObject() client.Object {
	scheme := utils.GetScheme()
	for _, obj := range kinds.All(scheme) {
		if kinds.Kind(scheme, obj) == kinds.ControllerConfigurationKind {
			return obj
		}
	}
	panic(fmt.Sprintf("kind %s is not registered on the promoter scheme", kinds.ControllerConfigurationKind))
}

// PartitionedObjects returns every ByObject key scoped by the instance-id label: every promoter
// root kind except ControllerConfiguration, followed by the Secret key.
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

// instanceIDSelector selects objects of this install: label absent for the default install,
// label equal to the instance id otherwise.
func instanceIDSelector(instanceID *string) labels.Selector {
	var (
		req *labels.Requirement
		err error
	)
	if instanceID == nil {
		req, err = labels.NewRequirement(promoterv1alpha1.InstanceIDLabel, selection.DoesNotExist, nil)
	} else {
		req, err = labels.NewRequirement(promoterv1alpha1.InstanceIDLabel, selection.Equals, []string{*instanceID})
	}
	if err != nil {
		panic(fmt.Errorf("invalid instance-id label selector: %w", err))
	}
	return labels.NewSelector().Add(*req)
}

// OptionsForInstanceID returns cache options partitioned by the instance-id label.
func OptionsForInstanceID(instanceID *string, controllerNamespace string) ctrlcache.Options {
	sel := instanceIDSelector(instanceID)
	partitioned := PartitionedObjects()
	unpartitioned := UnpartitionedObjects()

	byObject := make(map[client.Object]ctrlcache.ByObject, len(partitioned)+len(unpartitioned)+1)
	secretKey := PartitionedSecretObject()
	for _, obj := range partitioned {
		if obj == secretKey {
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

// WithArgoCDApplicationIfInstalled returns a copy of opts that also caches Argo CD Applications
// (unfiltered) when the Application CRD is served by the cluster at cfg.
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
	byObject[UnpartitionedApplicationObject()] = ctrlcache.ByObject{Label: labels.Everything()}
	opts.ByObject = byObject
	return opts, nil
}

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
		return false, fmt.Errorf("failed to discover Argo CD Application REST mapping: %w", err)
	}
	return true, nil
}

// ProviderClusterCacheOptions returns cache options for kubeconfig provider clusters, which only
// cache Argo CD Applications.
func ProviderClusterCacheOptions() ctrlcache.Options {
	return ctrlcache.Options{
		ByObject: map[client.Object]ctrlcache.ByObject{
			UnpartitionedApplicationObject(): {UnsafeDisableDeepCopy: ptr.To(true)},
		},
	}
}
