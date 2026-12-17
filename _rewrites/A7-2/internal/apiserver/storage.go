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
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/watch"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"

	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

// nameField is the only field selector supported by the REST storage.
const nameField = "metadata.name"

// REST is a hand-rolled, read-only rest.Storage for PromotionStrategyDetails.
type REST struct {
	provider       *BundleProvider
	tableConvertor rest.TableConvertor
}

var (
	_ rest.Storage              = &REST{}
	_ rest.Getter               = &REST{}
	_ rest.Lister               = &REST{}
	_ rest.Watcher              = &REST{}
	_ rest.Scoper               = &REST{}
	_ rest.SingularNameProvider = &REST{}
	_ rest.TableConvertor       = &REST{}
)

// NewREST returns the REST storage for PromotionStrategyDetails backed by provider.
func NewREST(provider *BundleProvider) *REST {
	return &REST{
		provider:       provider,
		tableConvertor: rest.NewDefaultTableConvertor(viewv1alpha1.Resource(resourceName)),
	}
}

// New returns an empty PromotionStrategyDetails.
func (r *REST) New() runtime.Object {
	return &viewv1alpha1.PromotionStrategyDetails{}
}

// Destroy is a no-op: the storage holds no resources of its own.
func (r *REST) Destroy() {}

// NewList returns an empty PromotionStrategyDetailsList.
func (r *REST) NewList() runtime.Object {
	return &viewv1alpha1.PromotionStrategyDetailsList{}
}

// NamespaceScoped reports that PromotionStrategyDetails is namespaced.
func (r *REST) NamespaceScoped() bool {
	return true
}

// GetSingularName returns the singular resource name.
func (r *REST) GetSingularName() string {
	return resourceName
}

// Get returns the bundle for the named PromotionStrategy in the request namespace.
func (r *REST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	return r.provider.Get(ctx, genericapirequest.NamespaceValue(ctx), name)
}

// List returns the bundles in the request namespace (all namespaces when empty).
func (r *REST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	name, err := nameFromFieldSelector(options)
	if err != nil {
		return nil, err
	}
	return r.provider.List(ctx, genericapirequest.NamespaceValue(ctx), name, labelSelectorFromOptions(options))
}

// Watch streams bundle events for the request namespace.
func (r *REST) Watch(ctx context.Context, options *metainternalversion.ListOptions) (watch.Interface, error) {
	sendInitialEvents := options != nil && options.SendInitialEvents != nil && *options.SendInitialEvents
	sendInitial := sendInitialEvents || options == nil || options.ResourceVersion == "" || options.ResourceVersion == "0"

	name, err := nameFromFieldSelector(options)
	if err != nil {
		return nil, err
	}

	// An annotated initial-events bookmark is only valid when the client asked for it; the apiserver
	// watch handler panics on one sent for any other request.
	sendBookmark := sendInitialEvents && options.AllowWatchBookmarks

	return r.provider.Watch(ctx, genericapirequest.NamespaceValue(ctx), name, labelSelectorFromOptions(options), sendInitial, sendBookmark)
}

// ConvertToTable renders objects with the default table convertor.
func (r *REST) ConvertToTable(ctx context.Context, object runtime.Object, tableOptions runtime.Object) (*metav1.Table, error) {
	table, err := r.tableConvertor.ConvertToTable(ctx, object, tableOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to convert to table: %w", err)
	}
	return table, nil
}

// labelSelectorFromOptions returns nil for nil options / nil or empty selector, else the selector.
func labelSelectorFromOptions(options *metainternalversion.ListOptions) labels.Selector {
	if options == nil || options.LabelSelector == nil || options.LabelSelector.Empty() {
		return nil
	}
	return options.LabelSelector
}

// nameFromFieldSelector extracts an exact metadata.name match. Any other field selector requirement
// is rejected with a BadRequest error.
func nameFromFieldSelector(options *metainternalversion.ListOptions) (string, error) {
	if options == nil || options.FieldSelector == nil || options.FieldSelector.Empty() {
		return "", nil
	}
	name := ""
	for _, req := range options.FieldSelector.Requirements() {
		if req.Field == nameField && (req.Operator == selection.Equals || req.Operator == selection.DoubleEquals) {
			name = req.Value
			continue
		}
		return "", apierrors.NewBadRequest(fmt.Sprintf(
			"field selector %q is not supported on promotionstrategydetails; only an exact metadata.name match is allowed",
			req.Field))
	}
	return name, nil
}
