package ordercommitstatusgate

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fallbackVersions are tried, in order, for an out-of-tree gate when no REST mapping is available.
var fallbackVersions = []string{"v1", "v1beta2", "v1beta1", "v1alpha2", "v1alpha1"}

// candidateGVKs returns the GroupVersionKinds to try when reading an out-of-tree ordering gate. When the
// mapper knows the GroupKind, its mappings are used in the mapper's order (preferred first); otherwise a
// fixed list of common versions is used.
func candidateGVKs(mapper meta.RESTMapper, gk schema.GroupKind) []schema.GroupVersionKind {
	if mapper != nil {
		mappings, err := mapper.RESTMappings(gk)
		if err == nil && len(mappings) > 0 {
			out := make([]schema.GroupVersionKind, 0, len(mappings))
			for _, m := range mappings {
				if m == nil {
					continue
				}
				out = append(out, m.GroupVersionKind)
			}
			if len(out) > 0 {
				return out
			}
		}
	}

	out := make([]schema.GroupVersionKind, 0, len(fallbackVersions))
	for _, v := range fallbackVersions {
		out = append(out, gk.WithVersion(v))
	}
	return out
}
