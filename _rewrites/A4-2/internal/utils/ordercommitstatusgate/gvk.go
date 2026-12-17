package ordercommitstatusgate

import (
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// fallbackVersions are tried, in order, when no REST mapping is available for an out-of-tree gate kind.
var fallbackVersions = []string{"v1", "v1beta2", "v1beta1", "v1alpha2", "v1alpha1"}

// candidateGVKs returns the GroupVersionKinds to try for gk: the REST mapper's mappings (preferred first)
// when available, otherwise gk at each fallback version.
func candidateGVKs(mapper meta.RESTMapper, gk schema.GroupKind) []schema.GroupVersionKind {
	if mapper != nil {
		mappings, err := mapper.RESTMappings(gk)
		if err == nil && len(mappings) > 0 {
			gvks := make([]schema.GroupVersionKind, 0, len(mappings))
			for _, m := range mappings {
				gvks = append(gvks, m.GroupVersionKind)
			}
			return gvks
		}
	}
	gvks := make([]schema.GroupVersionKind, 0, len(fallbackVersions))
	for _, v := range fallbackVersions {
		gvks = append(gvks, gk.WithVersion(v))
	}
	return gvks
}
