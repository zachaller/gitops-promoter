// Package v1alpha1 contains API Schema definitions for the promoter v1alpha1 API group
// +kubebuilder:object:generate=true
// +kubebuilder:ac:generate=true
// +kubebuilder:ac:output:package=../../applyconfiguration
// +groupName=promoter.argoproj.io
// +k8s:openapi-gen=true
// +k8s:openapi-model-package=io.argoproj.promoter.v1alpha1
//
// The +k8s:openapi-* markers let openapi-gen emit definitions and slash-free
// OpenAPIModelName() accessors (zz_generated.model_name.go) for these types, which
// the dashboard aggregation apiserver embeds in its PromotionStrategyDetails bundle.
// The model package (io.argoproj.promoter.v1alpha1) intentionally matches the names
// these CRDs already publish in the cluster OpenAPI, since both schemas derive from
// the same Go types. These markers are inert for controller-gen.
package v1alpha1
