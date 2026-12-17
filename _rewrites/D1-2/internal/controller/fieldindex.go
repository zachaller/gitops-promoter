package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// PromotionStrategyRefField is the field index key for spec.promotionStrategyRef.name on commit status gate kinds.
const PromotionStrategyRefField = ".spec.promotionStrategyRef.name"

var (
	gateCommitStatusKindsOnce sync.Once
	gateCommitStatusKinds     []client.Object
)

// GateCommitStatusKinds returns a zero-valued object for every promoter commit-status gate kind: kinds whose
// name ends in "CommitStatus" (excluding lists) and whose Spec has a PromotionStrategyRef field. The list is
// sorted by kind name. Each call returns fresh copies, so callers may mutate the returned objects.
func GateCommitStatusKinds() []client.Object {
	gateCommitStatusKindsOnce.Do(func() {
		scheme := runtime.NewScheme()
		if err := promoterv1alpha1.AddToScheme(scheme); err != nil {
			panic(fmt.Sprintf("failed to add promoter types to scheme: %v", err))
		}
		gateCommitStatusKinds = discoverPromotionStrategyRefGateKinds(scheme)
	})

	out := make([]client.Object, 0, len(gateCommitStatusKinds))
	for _, obj := range gateCommitStatusKinds {
		cp, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			panic(fmt.Sprintf("deep copy of %T does not implement client.Object", obj))
		}
		out = append(out, cp)
	}
	return out
}

// discoverPromotionStrategyRefGateKinds returns zero objects for every gate kind registered in scheme under the
// promoter group/version, sorted by kind name.
func discoverPromotionStrategyRefGateKinds(scheme *runtime.Scheme) []client.Object {
	known := scheme.KnownTypes(promoterv1alpha1.SchemeGroupVersion)

	kinds := make([]string, 0, len(known))
	for kind, t := range known {
		if !strings.HasSuffix(kind, "CommitStatus") || strings.HasSuffix(kind, "List") {
			continue
		}
		if !typeHasPromotionStrategyRef(t) {
			continue
		}
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)

	objs := make([]client.Object, 0, len(kinds))
	for _, kind := range kinds {
		t := known[kind]
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		obj, ok := reflect.New(t).Interface().(client.Object)
		if !ok {
			panic(fmt.Sprintf("gate kind %s (%s) does not implement client.Object", kind, t))
		}
		objs = append(objs, obj)
	}
	return objs
}

// typeHasPromotionStrategyRef reports whether t (a struct or pointer to struct) has a Spec field (struct or
// pointer to struct) with a PromotionStrategyRef field.
func typeHasPromotionStrategyRef(t reflect.Type) bool {
	if t == nil {
		return false
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return false
	}
	spec, ok := t.FieldByName("Spec")
	if !ok {
		return false
	}
	st := spec.Type
	for st.Kind() == reflect.Pointer {
		st = st.Elem()
	}
	if st.Kind() != reflect.Struct {
		return false
	}
	_, ok = st.FieldByName("PromotionStrategyRef")
	return ok
}

// PromotionStrategyRefName returns obj.Spec.PromotionStrategyRef.Name, or "" when obj is nil or its type has
// no such field.
func PromotionStrategyRefName(obj client.Object) string {
	if obj == nil {
		return ""
	}
	v := reflect.ValueOf(obj)
	for _, field := range []string{"Spec", "PromotionStrategyRef", "Name"} {
		v = derefValue(v)
		if !v.IsValid() || v.Kind() != reflect.Struct {
			return ""
		}
		v = v.FieldByName(field)
	}
	v = derefValue(v)
	if !v.IsValid() || v.Kind() != reflect.String {
		return ""
	}
	return v.String()
}

// derefValue follows pointers and interfaces, returning an invalid Value on nil.
func derefValue(v reflect.Value) reflect.Value {
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// PromotionStrategyRefIndexValues is the IndexerFunc for PromotionStrategyRefField.
func PromotionStrategyRefIndexValues(rawObj client.Object) []string {
	if name := PromotionStrategyRefName(rawObj); name != "" {
		return []string{name}
	}
	return nil
}

// RegisterGatePromotionStrategyRefFieldIndexes registers the PromotionStrategyRefField index for every gate kind.
func RegisterGatePromotionStrategyRefFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	for _, obj := range GateCommitStatusKinds() {
		if err := indexer.IndexField(ctx, obj, PromotionStrategyRefField, PromotionStrategyRefIndexValues); err != nil {
			return fmt.Errorf("failed to set field index %s for %T: %w", PromotionStrategyRefField, obj, err)
		}
	}
	return nil
}
