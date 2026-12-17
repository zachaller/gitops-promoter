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

// stableObjects caches one empty instance per Go pointer type so that callers get identical
// pointers on every call (controller-runtime's cache.ByObject matches keys by pointer identity).
var stableObjects sync.Map // map[reflect.Type]client.Object

// stableObject returns the process-wide instance for the given struct type, creating it on first use.
func stableObject(structType reflect.Type) (client.Object, bool) {
	ptrType := reflect.PointerTo(structType)
	if cached, ok := stableObjects.Load(ptrType); ok {
		obj, isObj := cached.(client.Object)
		return obj, isObj
	}
	obj, ok := reflect.New(structType).Interface().(client.Object)
	if !ok {
		return nil, false
	}
	actual, _ := stableObjects.LoadOrStore(ptrType, obj)
	stored, ok := actual.(client.Object)
	return stored, ok
}

// All returns a stable empty instance of every promoter.argoproj.io/v1alpha1 root kind
// registered on scheme (List types excluded), sorted by Kind name.
func All(scheme *runtime.Scheme) []client.Object {
	seen := map[reflect.Type]struct{}{}
	objs := []client.Object{}
	for gvk, goType := range scheme.AllKnownTypes() {
		if gvk.Group != promoterv1alpha1.GroupVersion.Group || gvk.Version != promoterv1alpha1.GroupVersion.Version {
			continue
		}
		if strings.HasSuffix(gvk.Kind, "List") {
			continue
		}
		structType := goType
		if structType.Kind() == reflect.Pointer {
			structType = structType.Elem()
		}
		ptrType := reflect.PointerTo(structType)
		if _, dup := seen[ptrType]; dup {
			continue
		}
		obj, ok := stableObject(structType)
		if !ok {
			continue
		}
		seen[ptrType] = struct{}{}
		objs = append(objs, obj)
	}

	kindNames := make(map[client.Object]string, len(objs))
	for _, obj := range objs {
		kindNames[obj] = Kind(scheme, obj)
	}
	sort.SliceStable(objs, func(i, j int) bool {
		return kindNames[objs[i]] < kindNames[objs[j]]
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
