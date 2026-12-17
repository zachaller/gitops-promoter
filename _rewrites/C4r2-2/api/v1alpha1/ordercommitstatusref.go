package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

// WithDefaults returns a copy of the ref with empty group/kind filled from API defaults.
func (r OrderCommitStatusRef) WithDefaults() OrderCommitStatusRef {
	if r.Group == "" {
		r.Group = DefaultOrderCommitStatusGroup
	}
	if r.Kind == "" {
		r.Kind = DefaultOrderCommitStatusKind
	}
	return r
}

// GroupKind returns the normalized group/kind pair for this reference.
func (r OrderCommitStatusRef) GroupKind() schema.GroupKind {
	d := r.WithDefaults()
	return schema.GroupKind{Group: d.Group, Kind: d.Kind}
}
