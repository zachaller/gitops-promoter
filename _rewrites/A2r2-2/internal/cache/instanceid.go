/*
Copyright 2026.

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
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/kinds"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// Stable ByObject keys. cache.Options.ByObject matches keys by pointer identity, so these must be
// package-level values that never change.
var (
	secretKey      client.Object = &corev1.Secret{}
	namespaceKey   client.Object = &corev1.Namespace{}
	applicationKey client.Object = &argocd.Application{}
)

// argoCDApplicationKind is the Kind of the Argo CD Application CRD.
const argoCDApplicationKind = "Application"

// OptionsForInstanceID returns cache options partitioned by the instance-id label. With a nil
// instanceID only objects without the label are cached; otherwise only objects whose label equals
// *instanceID.
func OptionsForInstanceID(instanceID *string, controllerNamespace string) ctrlcache.Options {
	sel := instanceIDSelector(instanceID)

	partitioned := PartitionedObjects()
	unpartitioned := UnpartitionedObjects()
	byObject := make(map[client.Object]ctrlcache.ByObject, len(partitioned)+len(unpartitioned)+1)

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

// WithArgoCDApplicationIfInstalled returns opts with the Argo CD Application added (unfiltered) when
// the Application CRD is served by the cluster at cfg. The input ByObject map is never mutated.
func WithArgoCDApplicationIfInstalled(opts ctrlcache.Options, cfg *rest.Config) (ctrlcache.Options, error) {
	installed, err := argoCDApplicationInstalled(cfg)
	if err != nil {
		return ctrlcache.Options{}, err
	}
	if !installed {
		return opts, nil
	}

	out := opts
	out.ByObject = make(map[client.Object]ctrlcache.ByObject, len(opts.ByObject)+1)
	maps.Copy(out.ByObject, opts.ByObject)
	out.ByObject[UnpartitionedApplicationObject()] = ctrlcache.ByObject{
		Label:     labels.Everything(),
		Transform: ctrlcache.TransformStripManagedFields(),
	}
	return out, nil
}

// argoCDApplicationInstalled reports whether the Argo CD Application CRD is served by the cluster.
func argoCDApplicationInstalled(cfg *rest.Config) (bool, error) {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return false, fmt.Errorf("failed to create HTTP client for Argo CD Application discovery: %w", err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, hc)
	if err != nil {
		return false, fmt.Errorf("failed to create REST mapper for Argo CD Application discovery: %w", err)
	}

	gk := schema.GroupKind{Group: argocd.SchemeGroupVersion.Group, Kind: argoCDApplicationKind}
	_, err = mapper.RESTMapping(gk, argocd.SchemeGroupVersion.Version)
	if err == nil {
		return true, nil
	}
	if meta.IsNoMatchError(err) {
		return false, nil
	}
	return false, fmt.Errorf("failed to discover Argo CD Application CRD: %w", err)
}

// ProviderClusterCacheOptions returns cache options for kubeconfig provider clusters: only Argo CD
// Applications are cached, unfiltered, without deep copies and with managed fields stripped.
func ProviderClusterCacheOptions() ctrlcache.Options {
	unsafeDisableDeepCopy := true
	return ctrlcache.Options{
		ByObject: map[client.Object]ctrlcache.ByObject{
			UnpartitionedApplicationObject(): {
				UnsafeDisableDeepCopy: &unsafeDisableDeepCopy,
				Transform:             ctrlcache.TransformStripManagedFields(),
			},
		},
	}
}

// PartitionedObjects returns every ByObject key scoped by the instance-id label: every promoter root
// kind except ControllerConfiguration (in kinds.All order), followed by the Secret key.
func PartitionedObjects() []client.Object {
	scheme := utils.GetScheme()
	all := kinds.All(scheme)
	out := make([]client.Object, 0, len(all))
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
	return secretKey
}

// UnpartitionedObjects returns the keys that always opt out of instance-id filtering: the stable
// *corev1.Namespace key. Argo CD Application is not included.
func UnpartitionedObjects() []client.Object {
	return []client.Object{namespaceKey}
}

// UnpartitionedApplicationObject returns the stable *argocd.Application ByObject key.
func UnpartitionedApplicationObject() client.Object {
	return applicationKey
}

// PartitionedControllerConfigurationObject returns the stable ControllerConfiguration ByObject key from
// kinds.All. It panics when the scheme has no ControllerConfiguration kind.
func PartitionedControllerConfigurationObject() client.Object {
	scheme := utils.GetScheme()
	for _, obj := range kinds.All(scheme) {
		if kinds.Kind(scheme, obj) == kinds.ControllerConfigurationKind {
			return obj
		}
	}
	panic(fmt.Sprintf("kind %q not registered in scheme", kinds.ControllerConfigurationKind))
}

// instanceIDSelector selects objects of this install: without the instance-id label when instanceID is
// nil, otherwise with the label equal to *instanceID.
func instanceIDSelector(instanceID *string) labels.Selector {
	if instanceID == nil {
		req, err := labels.NewRequirement(promoterv1alpha1.InstanceIDLabel, selection.DoesNotExist, nil)
		if err != nil {
			panic(fmt.Sprintf("invalid instance-id label requirement: %v", err))
		}
		return labels.NewSelector().Add(*req)
	}
	return labels.SelectorFromValidatedSet(labels.Set{promoterv1alpha1.InstanceIDLabel: *instanceID})
}
