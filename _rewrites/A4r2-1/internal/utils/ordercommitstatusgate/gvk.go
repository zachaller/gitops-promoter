package ordercommitstatusgate

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fallbackVersions are the API versions tried, in order, when no REST mapper is available or the
// mapper does not know the gate's GroupKind.
var fallbackVersions = []string{"v1", "v1beta2", "v1beta1", "v1alpha2", "v1alpha1"}

// candidateGVKs returns the GroupVersionKinds to try when reading an out-of-tree ordering gate.
// When the mapper knows the GroupKind, its mappings are used in the mapper's (preferred-first) order;
// otherwise the fallback version list is used.
func candidateGVKs(mapper meta.RESTMapper, gk schema.GroupKind) []schema.GroupVersionKind {
	if mapper != nil {
		mappings, err := mapper.RESTMappings(gk)
		if err == nil && len(mappings) > 0 {
			gvks := make([]schema.GroupVersionKind, 0, len(mappings))
			for _, m := range mappings {
				if m == nil {
					continue
				}
				gvks = append(gvks, m.GroupVersionKind)
			}
			if len(gvks) > 0 {
				return gvks
			}
		}
	}
	gvks := make([]schema.GroupVersionKind, 0, len(fallbackVersions))
	for _, v := range fallbackVersions {
		gvks = append(gvks, gk.WithVersion(v))
	}
	return gvks
}
