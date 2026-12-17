---
specmd: 1
id: api.view.v1alpha1
title: View aggregation API types (PromotionStrategyDetails)
package: github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1
dir: api/view/v1alpha1
implements:
  - api/view/v1alpha1/doc.go
  - api/view/v1alpha1/register.go
  - api/view/v1alpha1/types.go
generated:
  - api/view/v1alpha1/zz_generated.deepcopy.go
  - api/view/v1alpha1/zz_generated.model_name.go
  - api/view/v1alpha1/zz_generated.openapi.go
tests: []
depends_on:
  - api.v1alpha1
---

## Purpose

Go types of the read-only `view.promoter.argoproj.io/v1alpha1` API served by the extension
(aggregated) apiserver ([[internal.apiserver]]). `PromotionStrategyDetails` joins one
PromotionStrategy with every related promoter resource so the dashboard and the Argo CD extension can
fetch/watch a whole promotion in one request. These are not CRDs: they have no etcd backing and are
owned by the k8s code generators (`deepcopy-gen`, `openapi-gen`) run by `make generate-apiserver`,
never by controller-gen.

## API

Reproduce the three files verbatim (package doc comment and markers included; field comments become
OpenAPI descriptions in the generated `zz_generated.openapi.go`).

```go
// file: doc.go
// +k8s:deepcopy-gen=package
// +k8s:openapi-gen=true
// +k8s:openapi-model-package=io.argoproj.promoter.view.v1alpha1
// +kubebuilder:object:generate=false
//
// The +k8s:openapi-model-package tag makes openapi-gen emit OpenAPIModelName()
// accessors (zz_generated.model_name.go) returning dot-separated, slash-free OpenAPI
// model names (e.g. io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetails).
// Without it the model names default to the Go import path (with slashes), which
// produces $refs that JSON-pointer-escape the slashes (~1) and fail to resolve in
// strict OpenAPI v2 consumers like Argo CD's gnostic parser.
//
// These are aggregated API types served by the extension apiserver, NOT CRDs, so
// they are owned exclusively by the k8s code-generators (deepcopy-gen, openapi-gen)
// via `make generate-apiserver`. The +kubebuilder:object:generate=false opt-outs
// (here at package level, and on each type in types.go) are required because
// controller-gen's object generator treats the legacy deepcopy-gen markers as its
// own enablement switches — +k8s:deepcopy-gen=package at package level and, even
// when the package is opted out, +k8s:deepcopy-gen:interfaces on each type.
// Without the explicit opt-outs (which take precedence at each level),
// `make generate` (and everything that chains it, e.g. `make build` /
// `make test-parallel`) would rewrite zz_generated.deepcopy.go with controller-gen
// output, fighting deepcopy-gen over the file. No other kubebuilder markers
// (+groupName, +kubebuilder:object:root) are used, so controller-gen never tries
// to emit a CRD for this group.

// Package v1alpha1 contains the API types for the view aggregation layer.
// PromotionStrategyDetails is a read-only, server-computed bundle that joins a
// PromotionStrategy with all of its related resources. It is the single served
// version and is also the type the extension apiserver builds and stores in
// memory; there is no separate internal/hub version because the resource has a
// single version and no etcd backing, so no version conversion is ever needed.
package v1alpha1
```

```go
// file: register.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupName is the API group for the read-only view aggregation layer.
const GroupName = "view.promoter.argoproj.io"

// SchemeGroupVersion is the group version used to register these objects.
var SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"}

// GroupVersion is an alias for SchemeGroupVersion.
var GroupVersion = SchemeGroupVersion

// Kind takes an unqualified kind and returns a Group qualified GroupKind (B2).
func Kind(kind string) schema.GroupKind

// Resource takes an unqualified resource and returns a Group qualified GroupResource (B2).
func Resource(resource string) schema.GroupResource

var (
	// SchemeBuilder collects functions that add types to a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addKnownTypes registers the view types (B1).
func addKnownTypes(scheme *runtime.Scheme) error
```

```go
// file: types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:generate=false

// PromotionStrategyDetails is a read-only, server-computed bundle that joins a
// PromotionStrategy with all of its related resources. It is served by the
// view aggregation layer (an extension apiserver) and is not persisted in
// etcd. The name of a PromotionStrategyDetails always matches the name of the
// PromotionStrategy it describes (1:1 mapping within a namespace).
//
// Secrets are never included in the bundle.
type PromotionStrategyDetails struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// PromotionStrategy is the source PromotionStrategy this bundle describes.
	PromotionStrategy promoterv1alpha1.PromotionStrategy `json:"promotionStrategy"`

	// ChangeTransferPolicies are the CTPs owned by the PromotionStrategy
	// (selected by the promoter.argoproj.io/promotion-strategy label).
	ChangeTransferPolicies []promoterv1alpha1.ChangeTransferPolicy `json:"changeTransferPolicies,omitempty"`

	// ChangeTransferPolicyHistories are the per-environment promotion histories owned by the
	// PromotionStrategy (selected by the promoter.argoproj.io/promotion-strategy label).
	ChangeTransferPolicyHistories []promoterv1alpha1.ChangeTransferPolicyHistory `json:"changeTransferPolicyHistories,omitempty"`

	// RestoreActiveCommits are the RestoreActiveCommits whose spec.promotionStrategyRef names this
	// PromotionStrategy. While one exists for an environment, its promotions are not auto-merged.
	RestoreActiveCommits []promoterv1alpha1.RestoreActiveCommit `json:"restoreActiveCommits,omitempty"`

	// PullRequests are the PullRequests associated with the PromotionStrategy
	// (selected by the promoter.argoproj.io/promotion-strategy label).
	PullRequests []promoterv1alpha1.PullRequest `json:"pullRequests,omitempty"`

	// CommitStatuses are the base CommitStatus resources associated with the
	// PromotionStrategy (selected by the promoter.argoproj.io/promotion-strategy label).
	CommitStatuses []promoterv1alpha1.CommitStatus `json:"commitStatuses,omitempty"`

	// ArgoCDCommitStatuses are the ArgoCDCommitStatus managers that reference the PromotionStrategy.
	ArgoCDCommitStatuses []promoterv1alpha1.ArgoCDCommitStatus `json:"argoCDCommitStatuses,omitempty"`

	// GitCommitStatuses are the GitCommitStatus managers that reference the PromotionStrategy.
	GitCommitStatuses []promoterv1alpha1.GitCommitStatus `json:"gitCommitStatuses,omitempty"`

	// TimedCommitStatuses are the TimedCommitStatus managers that reference the PromotionStrategy.
	TimedCommitStatuses []promoterv1alpha1.TimedCommitStatus `json:"timedCommitStatuses,omitempty"`

	// WebRequestCommitStatuses are the WebRequestCommitStatus managers that reference the PromotionStrategy.
	WebRequestCommitStatuses []promoterv1alpha1.WebRequestCommitStatus `json:"webRequestCommitStatuses,omitempty"`

	// DependentsSuccessfulCommitStatuses are the DependentsSuccessfulCommitStatus managers that reference the PromotionStrategy.
	DependentsSuccessfulCommitStatuses []promoterv1alpha1.DependentsSuccessfulCommitStatus `json:"dependentsSuccessfulCommitStatuses,omitempty"`

	// ScheduledCommitStatuses are the ScheduledCommitStatus managers that reference the PromotionStrategy.
	ScheduledCommitStatuses []promoterv1alpha1.ScheduledCommitStatus `json:"scheduledCommitStatuses,omitempty"`

	// GitRepository is the GitRepository referenced by the PromotionStrategy, if resolvable.
	GitRepository *promoterv1alpha1.GitRepository `json:"gitRepository,omitempty"`

	// ScmProvider is the namespaced ScmProvider referenced by the GitRepository, if applicable.
	// The credentials Secret referenced by the provider is never resolved or included.
	ScmProvider *promoterv1alpha1.ScmProvider `json:"scmProvider,omitempty"`

	// ClusterScmProvider is the cluster-scoped ScmProvider referenced by the GitRepository, if applicable.
	// The credentials Secret referenced by the provider is never resolved or included.
	ClusterScmProvider *promoterv1alpha1.ClusterScmProvider `json:"clusterScmProvider,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:generate=false

// PromotionStrategyDetailsList contains a list of PromotionStrategyDetails.
type PromotionStrategyDetailsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromotionStrategyDetails `json:"items"`
}
```

Generated (by `make generate-apiserver`, not hand-written), used by other packages:

```go
// zz_generated.deepcopy.go (deepcopy-gen): DeepCopy, DeepCopyInto, DeepCopyObject on both types.
// zz_generated.model_name.go (openapi-gen --output-model-name-file):
func (in PromotionStrategyDetails) OpenAPIModelName() string     // "io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetails"
func (in PromotionStrategyDetailsList) OpenAPIModelName() string // "io.argoproj.promoter.view.v1alpha1.PromotionStrategyDetailsList"
// zz_generated.openapi.go (openapi-gen over ./api/view/v1alpha1, ./api/v1alpha1 and the k8s deps):
func GetOpenAPIDefinitions(ref common.ReferenceCallback) map[string]common.OpenAPIDefinition
```

## Behavior

- **B1** `addKnownTypes` MUST register `&PromotionStrategyDetails{}` and `&PromotionStrategyDetailsList{}`
  under `SchemeGroupVersion` and call `metav1.AddToGroupVersion(scheme, SchemeGroupVersion)`; it returns
  nil. `AddToScheme` therefore makes `view.promoter.argoproj.io/v1alpha1` kinds
  `PromotionStrategyDetails` and `PromotionStrategyDetailsList` known (plus the standard meta types such
  as `WatchEvent`, `ListOptions`).
- **B2** `Kind(k)` returns `schema.GroupKind{Group: "view.promoter.argoproj.io", Kind: k}`;
  `Resource(r)` returns `schema.GroupResource{Group: "view.promoter.argoproj.io", Resource: r}`.
- **B3** The three `zz_generated.*` files MUST be produced by `make generate-apiserver`
  (`go tool deepcopy-gen` and `go tool openapi-gen` with the flags in the Makefile), never by
  controller-gen and never by hand. The `+kubebuilder:object:generate=false` markers at package and
  type level MUST be kept so `make generate` does not overwrite `zz_generated.deepcopy.go`.
- **B4** OpenAPI model names MUST be dot-separated (`io.argoproj.promoter.view.v1alpha1.<Type>`), via the
  `+k8s:openapi-model-package` marker; the promoter types embedded in the bundle use
  `io.argoproj.promoter.v1alpha1.<Type>` (from [[api.v1alpha1]]'s package markers).
- **B5** JSON field names of `PromotionStrategyDetails` are consumed by the dashboard UI and the Argo CD
  extension (TypeScript types are generated from the OpenAPI by `make generate-ui-types`), so they
  MUST match the tags shown exactly.

## Freedom

- None for the declarations (they drive code generation and a public wire format). Wording of
  non-marker comments on unexported helpers.
