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
