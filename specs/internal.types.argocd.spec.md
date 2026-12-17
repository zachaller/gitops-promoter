---
specmd: 1
id: internal.types.argocd
title: Minimal Argo CD Application types (argoproj.io/v1alpha1)
package: github.com/argoproj-labs/gitops-promoter/internal/types/argocd
dir: internal/types/argocd
implements:
  - internal/types/argocd/argocd_types.go
  - internal/types/argocd/groupversion_info.go
generated:
  - internal/types/argocd/zz_generated.deepcopy.go
tests: []
depends_on: []
---

## Purpose

A deliberately tiny local copy of the Argo CD `Application` type (group `argoproj.io`, version
`v1alpha1`) holding only the fields the ArgoCDCommitStatus controller
([[internal.controller--argocdcommitstatus]]) reads: source repo URL / target revision, source
hydrator dry repo / sync target branch, sync status and health. Avoids depending on the Argo CD module.
It is also the input from which `make manifests` generates `config/crd/bases/argoproj.io_applications.yaml`,
which the Makefile moves to `test/external_crds/` for e2e/envtest use.

## API

Copy the declarations verbatim (field order, JSON tags and markers matter: they shape the generated
test CRD and the JSON decoding of real Argo CD Applications).

```go
// file: groupversion_info.go
// Package argocd contains API Schema definitions for the argoproj.io v1alpha1 API group
// +kubebuilder:object:generate=true
// +groupName=argoproj.io
package argocd

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// SchemeGroupVersion is group version used to register these objects.
	SchemeGroupVersion = schema.GroupVersion{Group: "argoproj.io", Version: "v1alpha1"}

	// GroupVersion is an alias for SchemeGroupVersion, for backward compatibility.
	GroupVersion = SchemeGroupVersion

	// SchemeBuilder is used to add go types to the GroupVersionKind scheme (see B1).
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
		return nil
	})

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
```

```go
// file: argocd_types.go
package argocd

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// This lets us use argocd as the package name.
// +versionName=v1alpha1

// +kubebuilder:object:root=true

type Application struct {
	Status            ApplicationStatus `json:"status,omitempty"`
	Spec              ApplicationSpec   `json:"spec"`
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
}

type ApplicationSpec struct {
	Source         *Source         `json:"source,omitempty"`
	SourceHydrator *SourceHydrator `json:"sourceHydrator,omitempty"`
}

type Source struct {
	RepoURL        string `json:"repoURL"`
	TargetRevision string `json:"targetRevision,omitempty"`
}

type SyncStatus struct {
	Status   SyncStatusCode `json:"status"`
	Revision string         `json:"revision,omitempty"`
}

type SourceHydrator struct {
	DrySource  DrySource  `json:"drySource"`
	SyncSource SyncSource `json:"syncSource"`
}

type DrySource struct {
	RepoURL string `json:"repoURL"`
}

type SyncSource struct {
	TargetBranch string `json:"targetBranch"`
}

type ApplicationStatus struct {
	Health HealthStatus `json:"health,omitempty"`
	Sync   SyncStatus   `json:"sync,omitempty"`
}

// HealthStatus contains information about the currently observed health state of an application or resource
type HealthStatus struct {
	LastTransitionTime *metav1.Time     `json:"lastTransitionTime,omitempty"`
	Status             HealthStatusCode `json:"status,omitempty"`
}

type HealthStatusCode string

const (
	HealthStatusUnknown     HealthStatusCode = "Unknown"
	HealthStatusProgressing HealthStatusCode = "Progressing"
	HealthStatusHealthy     HealthStatusCode = "Healthy"
	HealthStatusSuspended   HealthStatusCode = "Suspended"
	HealthStatusDegraded    HealthStatusCode = "Degraded"
	HealthStatusMissing     HealthStatusCode = "Missing"
)

type SyncStatusCode string

const (
	SyncStatusCodeUnknown   SyncStatusCode = "Unknown"
	SyncStatusCodeSynced    SyncStatusCode = "Synced"
	SyncStatusCodeOutOfSync SyncStatusCode = "OutOfSync"
)

// +kubebuilder:object:root=true

// ApplicationList contains a list of ArgoCDApplications.
type ApplicationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Application `json:"items"`
}

// GetRepoURL returns the repository URL from either SourceHydrator or Source (B2).
func (a *Application) GetRepoURL() string

// GetEnvironment returns the environment identifier (branch name) (B3).
func (a *Application) GetEnvironment() string

func init() // registers Application and ApplicationList (B1)
```

## Behavior

- **B1** The `SchemeBuilder` MUST call `metav1.AddToGroupVersion(scheme, SchemeGroupVersion)`, and an
  `init` function MUST register `&Application{}` and `&ApplicationList{}` under `SchemeGroupVersion`
  via `SchemeBuilder.Register(func(s *runtime.Scheme) error { s.AddKnownTypes(SchemeGroupVersion,
  &Application{}, &ApplicationList{}); return nil })` (Register takes functions, not objects), so `AddToScheme` makes `argoproj.io/v1alpha1, Kind=Application` and
  `ApplicationList` known to a scheme.
- **B2** `GetRepoURL`: when `Spec.SourceHydrator` is non-nil return `Spec.SourceHydrator.DrySource.RepoURL`;
  else when `Spec.Source` is non-nil return `Spec.Source.RepoURL`; else `""`. SourceHydrator wins when
  both are set.
- **B3** `GetEnvironment`: when `Spec.SourceHydrator` is non-nil return
  `Spec.SourceHydrator.SyncSource.TargetBranch`; else when `Spec.Source` is non-nil return
  `Spec.Source.TargetRevision`; else `""`. SourceHydrator wins when both are set.
- **B4** `zz_generated.deepcopy.go` (DeepCopy/DeepCopyInto for every struct, DeepCopyObject for
  `Application` and `ApplicationList`) MUST be regenerated by `make generate` (controller-gen `object`
  generator, enabled by `+kubebuilder:object:generate=true`), not hand-written.
- **B5** The CRD generated from these types by `make manifests` is moved to
  `test/external_crds/argoproj.io_applications.yaml`; the type MUST therefore keep its kubebuilder
  root markers and `+groupName=argoproj.io`. Doc comments on these types and fields become CRD
  `description:` text, so they are normative: reproduce exactly the doc comments shown in the API
  section (only `HealthStatus` and `ApplicationList` have one) and add no others.

## Freedom

- File split between the two implementation files; wording of comments that are not doc comments on
  API types or fields (see B5).
- Implementation of `GetRepoURL`/`GetEnvironment` beyond the precedence rules.
