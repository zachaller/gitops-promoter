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

package apiserver

import (
	"k8s.io/apimachinery/pkg/api/meta"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
)

// lastAppliedAnnotation is stripped from cached objects: it duplicates the whole object and is
// never needed by the bundle consumers.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// cacheTransform returns the read cache's DefaultTransform. It strips managedFields and the
// last-applied-configuration annotation to keep the cache (and the bundles) small. The object is
// mutated in place and returned.
func cacheTransform() toolscache.TransformFunc {
	stripManagedFields := cache.TransformStripManagedFields()
	return func(in any) (any, error) {
		out, err := stripManagedFields(in)
		if err != nil {
			return nil, err
		}
		accessor, err := meta.Accessor(out)
		if err != nil {
			// Not an object with metadata (e.g. a tombstone); pass it through untouched.
			return out, nil
		}
		annotations := accessor.GetAnnotations()
		if _, ok := annotations[lastAppliedAnnotation]; ok {
			delete(annotations, lastAppliedAnnotation)
			accessor.SetAnnotations(annotations)
		}
		return out, nil
	}
}
