// Package kinds discovers the promoter.argoproj.io/v1alpha1 root kinds registered on a runtime.Scheme.
package kinds

import (
	"reflect"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// ControllerConfigurationKind is the Kind for ControllerConfiguration.
const ControllerConfigurationKind = "ControllerConfiguration"

// stableObjects caches one empty instance per Go pointer type, so that callers keying maps by object
// pointer (e.g. controller-runtime's cache.ByObject) see the same pointer on every call.
var stableObjects sync.Map // reflect.Type (pointer type) -> client.Object

// stableObject returns the process-wide instance for the given struct type, creating it on first use.
func stableObject(structType reflect.Type) (client.Object, bool) {
	ptrType := reflect.PointerTo(structType)
	if v, ok := stableObjects.Load(ptrType); ok {
		obj, isObj := v.(client.Object)
		return obj, isObj
	}
	obj, ok := reflect.New(structType).Interface().(client.Object)
	if !ok {
		return nil, false
	}
	actual, _ := stableObjects.LoadOrStore(ptrType, obj)
	stored, isObj := actual.(client.Object)
	return stored, isObj
}

// All returns a stable empty instance of every promoter.argoproj.io/v1alpha1 root kind registered on
// scheme (List types excluded), sorted by Kind name.
func All(scheme *runtime.Scheme) []client.Object {
	seen := make(map[reflect.Type]struct{})
	var objs []client.Object
	for gvk, t := range scheme.AllKnownTypes() {
		if gvk.Group != promoterv1alpha1.GroupVersion.Group || gvk.Version != promoterv1alpha1.GroupVersion.Version {
			continue
		}
		if strings.HasSuffix(gvk.Kind, "List") {
			continue
		}
		structType := t
		if structType.Kind() == reflect.Pointer {
			structType = structType.Elem()
		}
		obj, ok := stableObject(structType)
		if !ok {
			continue
		}
		ptrType := reflect.TypeOf(obj)
		if _, dup := seen[ptrType]; dup {
			continue
		}
		seen[ptrType] = struct{}{}
		objs = append(objs, obj)
	}

	names := make(map[client.Object]string, len(objs))
	for _, obj := range objs {
		names[obj] = Kind(scheme, obj)
	}
	sort.SliceStable(objs, func(i, j int) bool {
		return names[objs[i]] < names[objs[j]]
	})
	return objs
}

// Kind returns the Kubernetes Kind for obj using scheme, falling back to the Go type name.
func Kind(scheme *runtime.Scheme, obj client.Object) string {
	gvks, _, err := scheme.ObjectKinds(obj)
	if err == nil && len(gvks) > 0 {
		return gvks[0].Kind
	}
	t := reflect.TypeOf(obj)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	return t.Name()
}
