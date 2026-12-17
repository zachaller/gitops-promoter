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
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// lastAppliedAnnotation is the client-side-apply annotation stripped from cached objects.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

// cacheTransform returns the read cache's DefaultTransform. It drops managedFields and the
// last-applied-configuration annotation, neither of which the bundle needs, to keep memory down.
func cacheTransform() toolscache.TransformFunc {
	stripManagedFields := ctrlcache.TransformStripManagedFields()
	return func(in any) (any, error) {
		out, err := stripManagedFields(in)
		if err != nil {
			return nil, fmt.Errorf("failed to strip managed fields: %w", err)
		}

		accessor, err := meta.Accessor(out)
		if err != nil {
			return out, nil //nolint:nilerr // objects without metadata pass through unchanged
		}
		annotations := accessor.GetAnnotations()
		if _, ok := annotations[lastAppliedAnnotation]; ok {
			delete(annotations, lastAppliedAnnotation)
			accessor.SetAnnotations(annotations)
		}
		return out, nil
	}
}
