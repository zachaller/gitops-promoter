/*
Copyright 2025.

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

// PromotionStrategyRefField is the field index key on gate commit-status kinds for
// spec.promotionStrategyRef.name.
const PromotionStrategyRefField = ".spec.promotionStrategyRef.name"

var (
	gateCommitStatusKindsOnce   sync.Once
	gateCommitStatusKindsCached []client.Object
)

// GateCommitStatusKinds returns a fresh zero-value object for every promoter commit-status gate kind
// (kinds ending in "CommitStatus" whose Spec has a PromotionStrategyRef field), sorted by kind name.
// The set is discovered once per process; every call returns new copies.
func GateCommitStatusKinds() []client.Object {
	gateCommitStatusKindsOnce.Do(func() {
		scheme := runtime.NewScheme()
		if err := promoterv1alpha1.AddToScheme(scheme); err != nil {
			panic(fmt.Sprintf("failed to add promoter types to scheme: %v", err))
		}
		gateCommitStatusKindsCached = discoverPromotionStrategyRefGateKinds(scheme)
	})

	out := make([]client.Object, 0, len(gateCommitStatusKindsCached))
	for _, obj := range gateCommitStatusKindsCached {
		cp, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			panic(fmt.Sprintf("deep copy of %T does not implement client.Object", obj))
		}
		out = append(out, cp)
	}
	return out
}

// discoverPromotionStrategyRefGateKinds returns zero objects for the gate kinds registered in scheme
// under the promoter group/version, sorted by kind name.
func discoverPromotionStrategyRefGateKinds(scheme *runtime.Scheme) []client.Object {
	knownTypes := scheme.KnownTypes(promoterv1alpha1.SchemeGroupVersion)

	kindNames := make([]string, 0, len(knownTypes))
	for kind, t := range knownTypes {
		if !strings.HasSuffix(kind, "CommitStatus") || strings.HasSuffix(kind, "List") {
			continue
		}
		if !typeHasPromotionStrategyRef(t) {
			continue
		}
		kindNames = append(kindNames, kind)
	}
	sort.Strings(kindNames)

	objs := make([]client.Object, 0, len(kindNames))
	for _, kind := range kindNames {
		t := knownTypes[kind]
		for t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		obj, ok := reflect.New(t).Interface().(client.Object)
		if !ok {
			panic(fmt.Sprintf("registered type %s for kind %s does not implement client.Object", t, kind))
		}
		objs = append(objs, obj)
	}
	return objs
}

// typeHasPromotionStrategyRef reports whether t (a struct or pointer to struct) has a Spec field
// (struct or pointer to struct) that itself has a PromotionStrategyRef field.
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
	specType := spec.Type
	for specType.Kind() == reflect.Pointer {
		specType = specType.Elem()
	}
	if specType.Kind() != reflect.Struct {
		return false
	}
	_, ok = specType.FieldByName("PromotionStrategyRef")
	return ok
}

// PromotionStrategyRefName returns obj.Spec.PromotionStrategyRef.Name for any object whose type has
// that field, and "" otherwise (including nil objects).
func PromotionStrategyRefName(obj client.Object) string {
	if obj == nil {
		return ""
	}
	v := reflect.ValueOf(obj)
	if !derefValue(&v) || v.Kind() != reflect.Struct {
		return ""
	}
	spec := v.FieldByName("Spec")
	if !spec.IsValid() || !derefValue(&spec) || spec.Kind() != reflect.Struct {
		return ""
	}
	ref := spec.FieldByName("PromotionStrategyRef")
	if !ref.IsValid() || !derefValue(&ref) || ref.Kind() != reflect.Struct {
		return ""
	}
	name := ref.FieldByName("Name")
	if !name.IsValid() || name.Kind() != reflect.String {
		return ""
	}
	return name.String()
}

// derefValue follows pointers in v; it returns false when a nil pointer is encountered.
func derefValue(v *reflect.Value) bool {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return false
		}
		*v = v.Elem()
	}
	return true
}

// PromotionStrategyRefIndexValues is the IndexerFunc for PromotionStrategyRefField.
func PromotionStrategyRefIndexValues(rawObj client.Object) []string {
	name := PromotionStrategyRefName(rawObj)
	if name == "" {
		return nil
	}
	return []string{name}
}

// RegisterGatePromotionStrategyRefFieldIndexes registers PromotionStrategyRefField on every gate kind.
func RegisterGatePromotionStrategyRefFieldIndexes(ctx context.Context, indexer client.FieldIndexer) error {
	for _, obj := range GateCommitStatusKinds() {
		if err := indexer.IndexField(ctx, obj, PromotionStrategyRefField, PromotionStrategyRefIndexValues); err != nil {
			return fmt.Errorf("failed to set field index %s for %T: %w", PromotionStrategyRefField, obj, err)
		}
	}
	return nil
}
