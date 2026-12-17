---
specmd: 1
id: api.v1alpha1
title: Promoter CRD Go types (promoter.argoproj.io/v1alpha1)
package: github.com/argoproj-labs/gitops-promoter/api/v1alpha1
dir: api/v1alpha1
implements:
  - api/v1alpha1/doc.go
  - api/v1alpha1/groupversion_info.go
  - api/v1alpha1/constants.go
  - api/v1alpha1/common_types.go
  - api/v1alpha1/httpauth_types.go
  - api/v1alpha1/ordercommitstatusref.go
  - api/v1alpha1/scm_call_scope.go
  - api/v1alpha1/scmprovider_types.go
  - api/v1alpha1/clusterscmprovider_types.go
  - api/v1alpha1/gitrepository_types.go
  - api/v1alpha1/promotionstrategy_types.go
  - api/v1alpha1/changetransferpolicy_types.go
  - api/v1alpha1/changetransferpolicyhistory_types.go
  - api/v1alpha1/pullrequest_types.go
  - api/v1alpha1/commitstatus_types.go
  - api/v1alpha1/argocdcommitstatus_types.go
  - api/v1alpha1/timedcommitstatus_types.go
  - api/v1alpha1/gitcommitstatus_types.go
  - api/v1alpha1/webrequestcommitstatus_types.go
  - api/v1alpha1/dependentssuccessfulcommitstatus_types.go
  - api/v1alpha1/scheduledcommitstatus_types.go
  - api/v1alpha1/restoreactivecommit_types.go
  - api/v1alpha1/controllerconfiguration_types.go
generated:
  - api/v1alpha1/zz_generated.deepcopy.go
  - api/v1alpha1/zz_generated.model_name.go
tests:
  - api/v1alpha1/scmprovider_types_test.go
  - api/v1alpha1/suite_test.go
test_cmd: go test ./api/v1alpha1/
depends_on: []
---

## Purpose

The Go types of every promoter custom resource in group `promoter.argoproj.io`, version `v1alpha1`,
plus shared label/finalizer constants and a few small helper methods. These types are the source of
truth for three generated artifacts: the CRD manifests in `config/crd/bases/` (`make manifests`,
controller-gen `crd`), deep-copy functions and typed Server-Side Apply configurations
([[applyconfiguration.api.v1alpha1]]) (`make generate`, controller-gen `object` + `applyconfiguration`),
and the OpenAPI definitions / model names embedded in the view apiserver ([[api.view.v1alpha1]])
(`make generate-apiserver`, openapi-gen). Every other package of the module compiles against them.

## Concepts

- **Root kind**: a type with `+kubebuilder:object:root=true` that is served as a CRD; each has a
  matching `<Kind>List`.
- **Gate CR / commit status manager**: ArgoCDCommitStatus, TimedCommitStatus, GitCommitStatus,
  WebRequestCommitStatus, DependentsSuccessfulCommitStatus, ScheduledCommitStatus — CRs that compute
  a phase per environment and materialize it as child `CommitStatus` resources.
- **Markers**: `// +kubebuilder:...`, `// +k8s:...`, `// +listType=...`, `// +optional`,
  `// +required`, `// +patchStrategy`, `// +groupName`, `// +versionName` comments. They are API: they
  generate CRD schema, validation (OpenAPI + CEL `XValidation`), defaults, printer columns, subresources,
  scope and list semantics.

## API

The declarations below MUST be reproduced **verbatim**: every type, field, field order, Go type, JSON
tag (including `omitempty` vs `omitzero` vs none, and `,inline`), `patchStrategy`/`patchMergeKey`
struct tags, every marker comment, and every doc comment on types and fields (doc comments become the
`description` of CRD and OpenAPI schema properties). Only function bodies are omitted; their behavior
is in the Behavior section. File split is shown with `// file:` headers and is recommended but free.
The `/* Copyright ... Apache License 2.0 */` header present in some files is omitted here; it is not
normative (the original has it in every non-test file except `common_types.go`, `constants.go`,
`ordercommitstatusref.go` and `scm_call_scope.go`).

### A1. Package documentation and package-level markers (`doc.go`)

```go
// file: doc.go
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
```

### A2. Group/version registration (`groupversion_info.go`)

```go
// file: groupversion_info.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// SchemeGroupVersion is group version used to register these objects.
	// This name is used by applyconfiguration generators (e.g. controller-gen).
	SchemeGroupVersion = schema.GroupVersion{Group: "promoter.argoproj.io", Version: "v1alpha1"}

	// GroupVersion is an alias for SchemeGroupVersion, for backward compatibility.
	GroupVersion = SchemeGroupVersion

	// SchemeBuilder is used to add go types to the GroupVersionKind scheme
	SchemeBuilder = runtime.NewSchemeBuilder(func(scheme *runtime.Scheme) error {
		metav1.AddToGroupVersion(scheme, SchemeGroupVersion)
		return nil
	})

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)
```

### A3. Labels, finalizers, default keys and access values (`constants.go`)

```go
// file: constants.go
package v1alpha1

// CommitStatusLabel is the label used to identify commit statuses, this is used to look up commit statuses configured in the
// PromotionStrategy CR
const CommitStatusLabel = "promoter.argoproj.io/commit-status"

// PreviousEnvProposedCommitPrefixNameLabel is the prefix name for copied proposed commits
const PreviousEnvProposedCommitPrefixNameLabel = "promoter-previous-env-"

// PromotionStrategyLabel the promotion strategy which the proposed commit is associated with
const PromotionStrategyLabel = "promoter.argoproj.io/promotion-strategy"

// EnvironmentLabel the environment branch for the proposed commit
const EnvironmentLabel = "promoter.argoproj.io/environment"

// CommitStatusGateLabelPrefix is the prefix for parent-gate label keys on CommitStatus resources
// (for example promoter.argoproj.io/timed-commit-status for TimedCommitStatus).
const CommitStatusGateLabelPrefix = "promoter.argoproj.io/"

// ChangeTransferPolicyLabel the change transfer policy which the proposed commit is associated with.
const ChangeTransferPolicyLabel = "promoter.argoproj.io/change-transfer-policy"

// ArgoCDCommitStatusDefaultKey is the default commit status key for ArgoCDCommitStatus when spec.key is omitted.
const ArgoCDCommitStatusDefaultKey = "argocd-health"

// TimedCommitStatusDefaultKey is the default commit status key for TimedCommitStatus when spec.key is omitted.
const TimedCommitStatusDefaultKey = "timer"

// DependentsSuccessfulCommitStatusKey is the commit status key name used to indicate that an environment's
// dependent environments are promoted and successful.
const DependentsSuccessfulCommitStatusKey = "dependents-successful"

// DefaultOrderCommitStatusGroup is the default API group for PromotionStrategy.spec.orderCommitStatusRef.
const DefaultOrderCommitStatusGroup = "promoter.argoproj.io"

// DefaultOrderCommitStatusKind is the default kind for PromotionStrategy.spec.orderCommitStatusRef.
const DefaultOrderCommitStatusKind = "DependentsSuccessfulCommitStatus"

// LegacyPreviousEnvironmentCommitStatusKey is the commit status key used by PromotionStrategy ≤ 0.37 for
// linear ordering. DependentsSuccessfulCommitStatus deletes orphaned CommitStatuses with this label once
// the replacement gate is configured.
//
// TODO(v1.0): Remove with cleanupLegacyPreviousEnvironmentCommitStatuses.
const LegacyPreviousEnvironmentCommitStatusKey = "promoter-previous-environment"

// Finalizer constants for preventing premature resource deletion

// PullRequestFinalizer prevents deletion of PullRequest until the PR is closed in the SCM
const PullRequestFinalizer = "pullrequest.promoter.argoproj.io/finalizer"

// ChangeTransferPolicyPullRequestFinalizer prevents deletion of PullRequest until ChangeTransferPolicy copies its status
const ChangeTransferPolicyPullRequestFinalizer = "changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer"

// ChangeTransferPolicyPullRequestCleanupFinalizer is set on ChangeTransferPolicy while PullRequests may carry
// ChangeTransferPolicyPullRequestFinalizer. On ChangeTransferPolicy deletion, the controller removes the PR finalizers
// and clears this finalizer so the policy can finish deleting without waiting for per-PR status propagation.
const ChangeTransferPolicyPullRequestCleanupFinalizer = "changetransferpolicy.promoter.argoproj.io/finalizer"

// GitRepositoryFinalizer prevents deletion of GitRepository while PullRequests reference it
const GitRepositoryFinalizer = "gitrepository.promoter.argoproj.io/finalizer"

// ScmProviderFinalizer prevents deletion of ScmProvider while GitRepositories reference it
const ScmProviderFinalizer = "scmprovider.promoter.argoproj.io/finalizer"

// ClusterScmProviderFinalizer prevents deletion of ClusterScmProvider while GitRepositories reference it
const ClusterScmProviderFinalizer = "clusterscmprovider.promoter.argoproj.io/finalizer"

// ScmProviderSecretFinalizer prevents deletion of Secret while ScmProvider references it
const ScmProviderSecretFinalizer = "scmprovider.promoter.argoproj.io/secret-finalizer"

// ClusterScmProviderSecretFinalizer prevents deletion of Secret while ClusterScmProvider references it
const ClusterScmProviderSecretFinalizer = "clusterscmprovider.promoter.argoproj.io/secret-finalizer"

// RestoreActiveCommitFinalizer holds deletion until, when spec.blockEnvironment is false, the controller
// has stamped Promoter-restore-unblocked-at on the restore commit. A delete while the field is still
// true (for example garbage collection after the PromotionStrategy is deleted) removes the finalizer
// without writing the note.
const RestoreActiveCommitFinalizer = "restoreactivecommit.promoter.argoproj.io/finalizer"

// InstanceIDLabel partitions resources between multiple controller installs sharing an API server.
// Each install configures ControllerConfiguration.spec.instanceID (exact label match) or leaves it
// unset (only unlabeled resources). Labeled and unlabeled resources are never reconciled together.
const InstanceIDLabel = "promoter.argoproj.io/instance-id"

// WebRequestCommitStatusAccessLabel grants WebRequestCommitStatuses access to the labeled object. Today the
// controller requires it on Secrets referenced by httpRequest.authentication secretRefs (basic, bearer, oauth2,
// tls) and refuses to read a Secret without it set to AccessAllowed, because it sends the credentials to a URL
// the WebRequestCommitStatus author controls.
const WebRequestCommitStatusAccessLabel = "promoter.argoproj.io/webrequestcommitstatus-access"

// Access is the value of a <kind>-access label or annotation, such as WebRequestCommitStatusAccessLabel, that
// grants resources of that kind access to the object it is set on.
type Access string

const (
	// AccessAllowed lets every resource of the label's kind in the object's namespace use the object.
	AccessAllowed Access = "allowed"
)
```

### A4. Shared types: SCM provider configs, repo references, commit metadata (`common_types.go`)

```go
// file: common_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GitHub is a GitHub SCM provider configuration. It is used to configure the GitHub settings.
type GitHub struct {
	// Domain is the GitHub domain, such as "github.mycompany.com". If using the default GitHub domain, leave this field
	// empty.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule=`self != "github.com"`, message="Instead of setting the domain to github.com, leave the field blank"
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain,omitempty"`
	// AppID is the GitHub App ID.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=0
	AppID int64 `json:"appID"`
	// InstallationID is the GitHub App Installation ID. If you want to use this ScmProvider for multiple
	// GitHub orgs, do not specify this field. The installation ID will be inferred from the repo owner
	// when needed.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=0
	InstallationID int64 `json:"installationID,omitempty"`
}

// GitLab is a GitLab SCM provider configuration. It is used to configure the GitLab settings.
type GitLab struct {
	// Domain is the GitLab domain, such as "gitlab.mycompany.com". If using the default GitLab domain, leave this field
	// empty.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule=`self != "gitlab.com"`, message="Instead of setting the domain to gitlab.com, leave the field blank"
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain,omitempty"`
}

// BitbucketCloud is a Bitbucket Cloud SCM provider configuration. It is used to configure the Bitbucket Cloud settings.
type BitbucketCloud struct {
	// Domain overrides the Bitbucket Cloud host, for example to reach Bitbucket Cloud through a proxy or a
	// Bitbucket Cloud compatible test server. When set, API requests are sent to https://<domain>/2.0 and git
	// and web URLs use https://<domain>. If using Bitbucket Cloud directly, leave this field empty.
	// +kubebuilder:validation:XValidation:rule=`self != "bitbucket.org"`, message="Instead of setting the domain to bitbucket.org, leave the field blank"
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Domain string `json:"domain,omitempty"`
}

// BitbucketDataCenter is a Bitbucket DataCenter/Server SCM provider configuration.
type BitbucketDataCenter struct {
	// Domain is the Bitbucket DataCenter/Server domain, such as "bitbucket.mycompany.com".
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain"`
}

// Forgejo is a Forgejo SCM provider configuration. It is used to configure the Forgejo settings.
type Forgejo struct {
	// Domain is the Forgejo domain, such as "codeberg.org" or "forgejo.mycompany.com".
	// There is no default domain since Forgejo is not a service like Gitlab or Github.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain"`
}

// Gitea is a Gitea SCM provider configuration. It is used to configure the Gitea settings.
type Gitea struct {
	// Domain is the Gitea domain, such as "gitea.com" or "gitea.mycompany.com".
	// There is no default domain since Gitea is self-hosted.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain"`
}

// AzureDevOps is an Azure DevOps SCM provider configuration. It is used to configure the Azure DevOps settings.
type AzureDevOps struct {
	// Organization is the Azure DevOps organization name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=50
	// +kubebuilder:validation:Pattern=^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$
	Organization string `json:"organization"`
	// Domain is the Azure DevOps domain, such as "dev.azure.com". If using the default Azure DevOps domain, leave this field empty.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule=`self != "dev.azure.com"`, message="Instead of setting the domain to dev.azure.com, leave the field blank"
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain,omitempty"`
}

// ClusterAzureDevOps is the Azure DevOps configuration of a ClusterScmProvider. It extends AzureDevOps with
// authentication that is only safe on a cluster-scoped resource, which only cluster admins can create.
// +kubebuilder:validation:XValidation:rule="!has(self.workloadIdentity) || !has(self.domain)",message="workloadIdentity is only supported for Azure DevOps Services, leave domain empty"
type ClusterAzureDevOps struct {
	AzureDevOps `json:",inline"`

	// WorkloadIdentity enables Azure workload identity (Microsoft Entra ID) authentication instead of a Personal Access Token.
	// The controller pod must be configured for Azure workload identity, which projects a federated service account token
	// and sets the AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE environment variables.
	// When set, secretRef must be omitted.
	// +optional
	WorkloadIdentity *AzureWorkloadIdentity `json:"workloadIdentity,omitempty"`
}

// AzureWorkloadIdentity configures Azure workload identity authentication for Azure DevOps. Only supported on
// ClusterScmProvider.
type AzureWorkloadIdentity struct {
	// ClientID is the client ID of the Microsoft Entra application or user-assigned managed identity to authenticate as.
	// Defaults to the AZURE_CLIENT_ID environment variable of the controller.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	ClientID string `json:"clientID,omitempty"`
	// TenantID is the Microsoft Entra tenant ID of the identity.
	// Defaults to the AZURE_TENANT_ID environment variable of the controller.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`
	TenantID string `json:"tenantID,omitempty"`
}

// Fake is a placeholder for a fake SCM provider, used for testing purposes.
type Fake struct {
	// Domain is the domain of the fake SCM provider. This is used for testing purposes.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="isURL('https://' + self) && url('https://' + self).getHost() == self",message="domain must be a host or host:port, with no userinfo, path, query, or fragment"
	// +kubebuilder:validation:XValidation:rule="!isURL('https://' + self) || url('https://' + self).getHostname() != ''",message="domain must include a hostname"
	Domain string `json:"domain,omitempty"`
}

// ObjectReference is a reference to an object by name. It is used to refer to objects in the same namespace.
type ObjectReference struct {
	// Name is the name of the object to refer to.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
}

// OrderCommitStatusRef is a reference to a commit status gate CR that enforces promotion ordering.
type OrderCommitStatusRef struct {
	// Group is the API group of the referenced resource. Built-in gates use promoter.argoproj.io;
	// out-of-tree ordering gates may use any valid API group and are resolved via the generic gate contract.
	// +kubebuilder:validation:Required
	// +kubebuilder:default:=promoter.argoproj.io
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Group string `json:"group"`
	// Kind is the type of resource being referenced. Must name a CommitStatus gate CR registered as an
	// ordering gate. DependentsSuccessfulCommitStatus is supported today; additional kinds may be added later.
	// +kubebuilder:validation:Required
	// +kubebuilder:default:=DependentsSuccessfulCommitStatus
	// +kubebuilder:validation:XValidation:rule=`self.endsWith('CommitStatus')`,message="kind must name a CommitStatus gate CR"
	Kind string `json:"kind"`
	// Name is the name of the resource being referenced.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
}

// GitHubRepo is a repository in GitHub, identified by its owner and name.
type GitHubRepo struct {
	// These validation rules are based on unofficial documentation and may need to be relaxed in the future.
	// https://github.com/dead-claudia/github-limits

	// Owner is the owner of the repository, which can be a user or an organization.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=39
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9][a-zA-Z0-9\-]*$
	Owner string `json:"owner"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9_\-\.]+$
	Name string `json:"name"`
}

// GitLabRepo is a repository in GitLab, identified by its namespace, name, and project ID.
type GitLabRepo struct {
	// Namespace is the user, group or group with subgroup (e.g. group/subgroup).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9_\-\/.]+$
	Namespace string `json:"namespace"`
	// Name is the project slug of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9_\-\/.]+$
	Name string `json:"name"`
	// ProjectID is the ID of the project in GitLab.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Required
	ProjectID int `json:"projectId"`
}

// ForgejoRepo is a repository in Forgejo, identified by its owner and name.
type ForgejoRepo struct {
	// Owner is the owner of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// GiteaRepo is a repository in Gitea, identified by its owner and name.
type GiteaRepo struct {
	// Owner is the owner of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

// BitbucketCloudRepo is a repository in Bitbucket Cloud, identified by its owner and name.
type BitbucketCloudRepo struct {
	// Owner is the owner of the repository (can be a user or workspace).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_-]+$"
	Owner string `json:"owner"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=62
	// +kubebuilder:validation:Pattern="^[a-zA-Z0-9_.-]+$"
	Name string `json:"name"`
}

// BitbucketDataCenterRepo is a repository in Bitbucket DataCenter/Server, identified by its project key and repository slug.
type BitbucketDataCenterRepo struct {
	// Project is the Bitbucket project key (e.g. "MYPROJ").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Project string `json:"project"`
	// Name is the repository slug (e.g. "my-repo").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Name string `json:"name"`
}

// AzureDevOpsRepo is a repository in Azure DevOps, identified by its project and name.
type AzureDevOpsRepo struct {
	// Project is the project name in Azure DevOps.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Project string `json:"project"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name"`
}

// FakeRepo is a placeholder for a repository in the fake SCM provider, used for testing purposes.
type FakeRepo struct {
	// Owner is the owner of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`
	// Name is the name of the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// CommitMetadata contains metadata about a commit that is related in some way to another commit.
type CommitMetadata struct {
	// Author is the author of the commit.
	Author string `json:"author,omitempty"`
	// Date is the date of the commit, formatted as by `git show -s --format=%aI`.
	Date *metav1.Time `json:"date,omitempty"`
	// Subject is the subject line of the commit message, i.e. `git show --format=%s`.
	Subject string `json:"subject,omitempty"`
	// Body is the body of the commit message, excluding the subject line, i.e. `git show --format=%b`.
	Body string `json:"body,omitempty"`
	// Sha is the commit hash.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha,omitempty"`
	// RepoURL is the URL of the repository where the commit is located.
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	RepoURL string `json:"repoURL,omitempty"`
}

// RevisionReference contains a reference to a some information that is related in some way to another commit. For now,
// it supports only references to a commit. In the future, it may support other types of references.
type RevisionReference struct {
	// Commit contains metadata about the commit that is related in some way to another commit.
	Commit *CommitMetadata `json:"commit,omitempty"`
}
```

### A5. HTTP authentication (used by WebRequestCommitStatus) (`httpauth_types.go`)

```go
// file: httpauth_types.go
package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
)

// HTTPAuthentication defines authentication options for HTTP requests.
//
// Only one authentication method should be specified.
//
// Authentication methods:
//
//  1. Basic Auth - Traditional username/password authentication
//     Applied as: Authorization: Basic <base64(username:password)>
//
//  2. Bearer Token - Token-based authentication
//     Applied as: Authorization: Bearer <token>
//
//  3. OAuth2 - Automatically obtains and refreshes access tokens using client credentials flow
//     Applied as: Authorization: Bearer <access-token>
//
//  4. TLS - Mutual TLS authentication using client certificates
//     Applied at: Transport layer (not as HTTP header)
//
//  5. SCM - Uses credentials from the SCM provider referenced in the PromotionStrategy.
//     Automatically applies the appropriate authentication method based on the SCM provider type.
//
// +kubebuilder:validation:AtMostOneOf=basic;bearer;oauth2;tls;scm
type HTTPAuthentication struct {
	// Basic specifies HTTP Basic Authentication.
	// Credentials can be provided inline (with secret references) or via secretRef.
	// +optional
	Basic *BasicAuth `json:"basic,omitempty"`

	// Bearer specifies Bearer token authentication.
	// Token can be provided inline (with secret reference) or via secretRef.
	// +optional
	Bearer *BearerAuth `json:"bearer,omitempty"`

	// OAuth2 specifies OAuth2 client credentials authentication.
	// The controller will automatically obtain access tokens from the specified tokenURL.
	// +optional
	OAuth2 *OAuth2Auth `json:"oauth2,omitempty"`

	// TLS specifies TLS client certificate authentication (mutual TLS).
	// Requires a secret containing the client certificate and private key.
	// +optional
	TLS *TLSAuth `json:"tls,omitempty"`

	// Scm specifies authentication using credentials from the SCM provider.
	// This uses the credentials configured in the ScmProvider referenced by the PromotionStrategy,
	// applying the appropriate authentication method based on the SCM provider type
	// (GitHub App, GitLab token, Azure DevOps PAT, etc.).
	// To use this auth type, just set it to an empty object, i.e. scm: {}.
	// +optional
	Scm *Scm `json:"scm,omitempty"`
}

// BasicAuth defines HTTP Basic Authentication.
//
// HTTP Basic Auth encodes the username and password as base64 and sends them
// in the Authorization header: "Authorization: Basic <base64(username:password)>"
//
// Credentials must be stored in a Kubernetes secret and referenced via secretRef:
//
//	basic:
//	  secretRef:
//	    name: my-basic-auth-secret  # secret must contain keys "username" and "password"
type BasicAuth struct {
	// SecretRef references a secret containing username and password.
	// The secret must contain keys "username" and "password".
	// +required
	SecretRef *corev1.LocalObjectReference `json:"secretRef"`
}

// BearerAuth defines Bearer token authentication.
//
// Bearer tokens are commonly used for API authentication. The token is sent
// in the Authorization header: "Authorization: Bearer <token>"
//
// Common use cases:
// - API keys
// - JWT tokens
// - Personal access tokens
// - Static authentication tokens
//
// The token must be stored in a Kubernetes secret and referenced via secretRef:
//
//	bearer:
//	  secretRef:
//	    name: my-bearer-token-secret  # secret must contain key "token"
type BearerAuth struct {
	// SecretRef references a secret containing the bearer token.
	// The secret must contain key "token".
	// +required
	SecretRef *corev1.LocalObjectReference `json:"secretRef"`
}

// OAuth2Auth defines OAuth2 client credentials authentication.
//
// The OAuth2 client credentials flow is used for server-to-server authentication.
// The controller automatically:
// 1. Requests an access token from the tokenURL using client credentials
// 2. Caches the token until it expires
// 3. Automatically refreshes the token when needed
// 4. Adds the token to requests as: "Authorization: Bearer <access-token>"
//
// This is ideal for:
// - Service-to-service authentication
// - APIs that require OAuth2 but don't involve user interaction
// - Systems that provide machine credentials (client ID/secret)
//
// Example:
//
//	oauth2:
//	  tokenURL: "https://auth.example.com/oauth/token"
//	  scopes: ["read:api", "write:api"]
//	  secretRef:
//	    name: oauth-creds
//
// Note: This uses the OAuth2 client credentials grant type (RFC 6749 Section 4.4).
// It does NOT support authorization code flow or user-interactive flows.
type OAuth2Auth struct {
	// TokenURL is the OAuth2 token endpoint where access tokens are obtained.
	// Example: "https://auth.example.com/oauth/token"
	// +required
	TokenURL string `json:"tokenURL"`

	// Scopes to request from the OAuth2 provider.
	// Optional - some providers don't require scopes for client credentials.
	// Example: ["read:api", "write:api"]
	// +optional
	Scopes []string `json:"scopes,omitempty"`

	// SecretRef references a secret containing clientID and clientSecret.
	// The secret must contain keys "clientID" and "clientSecret".
	// +required
	SecretRef *corev1.LocalObjectReference `json:"secretRef"`
}

// TLSAuth defines TLS client certificate authentication (mutual TLS / mTLS).
//
// Mutual TLS authentication proves the client's identity using a certificate,
// rather than a password or token. This is configured at the TLS transport layer,
// not as an HTTP header.
//
// Use cases:
// - High-security environments requiring certificate-based authentication
// - APIs that require client certificates for access
// - Service mesh authentication
// - Zero-trust network architectures
//
// The secret must contain:
// - Client certificate (key: "tls.crt")
// - Private key (key: "tls.key")
// - Optional CA certificate for custom CAs (key: "ca.crt")
//
// Example:
//
//	tls:
//	  secretRef:
//	    name: my-client-cert
//
// Note: TLS auth is applied at the HTTP client transport layer, unlike other
// authentication methods which are applied as HTTP headers.
type TLSAuth struct {
	// SecretRef references a secret containing TLS certificate and key.
	// The secret should be of type kubernetes.io/tls or contain keys "tls.crt" and "tls.key", and optionally "ca.crt".
	// +required
	SecretRef *corev1.LocalObjectReference `json:"secretRef"`
}

// Scm specifies authentication using SCM provider credentials.
//
// This authentication method uses the credentials from the ScmProvider referenced
// by the PromotionStrategy. The controller retrieves the SCM provider and secret
// and applies the appropriate authentication based on the provider type.
type Scm struct{}
```

### A6. OrderCommitStatusRef helpers (`ordercommitstatusref.go`)

```go
// file: ordercommitstatusref.go
package v1alpha1

import "k8s.io/apimachinery/pkg/runtime/schema"

// WithDefaults returns a copy of the ref with empty group/kind filled from API defaults.
func (r OrderCommitStatusRef) WithDefaults() OrderCommitStatusRef

// GroupKind returns the normalized group/kind pair for this reference.
func (r OrderCommitStatusRef) GroupKind() schema.GroupKind
```

### A7. SCMCallScope (metrics/log labels for SCM calls) (`scm_call_scope.go`)

```go
// file: scm_call_scope.go
package v1alpha1

import "strings"

// +kubebuilder:object:root=false
// +kubebuilder:object:generate:false
// +k8s:deepcopy-gen:interfaces=nil
// +k8s:deepcopy-gen=nil

// SCMCallScope supplies scm_calls_* metric and log labels for an SCM API call.
type SCMCallScope interface {
	SCMCallGitRepository() string
	SCMCallGitRepositoryNamespace() string
	SCMCallSCMProvider() string
	SCMCallSCMProviderNamespace() string
	SCMCallSCMProviderKind() string
	// SCMCallAccount is the account a rate-limit bucket belongs to when the provider
	// credential is shared across accounts. Empty means the credential is the whole bucket.
	SCMCallAccount() string
}

func scmProviderRefKind(ref ScmProviderObjectReference) string

// SCMCallGitRepository implements SCMCallScope.
func (r *GitRepository) SCMCallGitRepository() string

// SCMCallGitRepositoryNamespace implements SCMCallScope.
func (r *GitRepository) SCMCallGitRepositoryNamespace() string

// SCMCallSCMProvider implements SCMCallScope.
func (r *GitRepository) SCMCallSCMProvider() string

// SCMCallSCMProviderNamespace implements SCMCallScope. A namespaced provider is in the same
// namespace as the GitRepository. ClusterScmProvider is cluster-scoped, so the namespace is empty.
func (r *GitRepository) SCMCallSCMProviderNamespace() string

// SCMCallSCMProviderKind implements SCMCallScope.
func (r *GitRepository) SCMCallSCMProviderKind() string

// SCMCallAccount implements SCMCallScope. GitHub App installation tokens are limited per
// account, so the repository owner (org or user) is that account. GitHub treats that
// login as case-insensitive, so the label is lowercased and mixed-case specs share one
// series. Other providers limit the credential on the SCM provider, which scm_provider
// already identifies.
func (r *GitRepository) SCMCallAccount() string

// SCMCallGitRepository implements SCMCallScope.
func (s *ScmProvider) SCMCallGitRepository() string

// SCMCallGitRepositoryNamespace implements SCMCallScope.
func (s *ScmProvider) SCMCallGitRepositoryNamespace() string

// SCMCallSCMProvider implements SCMCallScope.
func (s *ScmProvider) SCMCallSCMProvider() string

// SCMCallSCMProviderNamespace implements SCMCallScope.
func (s *ScmProvider) SCMCallSCMProviderNamespace() string

// SCMCallSCMProviderKind implements SCMCallScope.
func (s *ScmProvider) SCMCallSCMProviderKind() string

// SCMCallAccount implements SCMCallScope. Provider-scoped calls are not tied to an installation account.
func (s *ScmProvider) SCMCallAccount() string

// SCMCallGitRepository implements SCMCallScope.
func (s *ClusterScmProvider) SCMCallGitRepository() string

// SCMCallGitRepositoryNamespace implements SCMCallScope.
func (s *ClusterScmProvider) SCMCallGitRepositoryNamespace() string

// SCMCallSCMProvider implements SCMCallScope.
func (s *ClusterScmProvider) SCMCallSCMProvider() string

// SCMCallSCMProviderNamespace implements SCMCallScope. ClusterScmProvider is cluster-scoped.
func (s *ClusterScmProvider) SCMCallSCMProviderNamespace() string

// SCMCallSCMProviderKind implements SCMCallScope.
func (s *ClusterScmProvider) SCMCallSCMProviderKind() string

// SCMCallAccount implements SCMCallScope. Provider-scoped calls are not tied to an installation account.
func (s *ClusterScmProvider) SCMCallAccount() string

var (
	_ SCMCallScope = &GitRepository{}
	_ SCMCallScope = &ScmProvider{}
	_ SCMCallScope = &ClusterScmProvider{}
)
```

### A8. CRD ScmProvider (namespaced) and GenericScmProvider (`scmprovider_types.go`)

```go
// file: scmprovider_types.go
package v1alpha1

import (
	"reflect"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ScmProviderKind is the kind of the ScmProvider resource.
var ScmProviderKind = reflect.TypeFor[ScmProvider]().Name()

// ScmProviderSpecCommon holds the ScmProvider and ClusterScmProvider spec fields that have the same type on both kinds.
type ScmProviderSpecCommon struct {
	// SecretRef contains the credentials required to auth to a specific provider
	SecretRef *v1.LocalObjectReference `json:"secretRef,omitempty"`

	// GitHub required configuration for GitHub as the SCM provider
	GitHub *GitHub `json:"github,omitempty"`

	// GitLab required configuration for GitLab as the SCM provider
	GitLab *GitLab `json:"gitlab,omitempty"`

	// Forgejo required configuration for Forgejo as the SCM provider
	Forgejo *Forgejo `json:"forgejo,omitempty"`

	// Gitea required configuration for Gitea as the SCM provider
	Gitea *Gitea `json:"gitea,omitempty"`

	// BitbucketCloud required configuration for Bitbucket Cloud as the SCM provider
	BitbucketCloud *BitbucketCloud `json:"bitbucketCloud,omitempty"`

	// BitbucketDataCenter required configuration for Bitbucket DataCenter/Server as the SCM provider
	BitbucketDataCenter *BitbucketDataCenter `json:"bitbucketDataCenter,omitempty"`

	// Fake required configuration for Fake as the SCM provider
	Fake *Fake `json:"fake,omitempty"`
}

// ScmProviderSpec defines the desired state of ScmProvider
// +kubebuilder:validation:ExactlyOneOf=github;gitlab;forgejo;gitea;bitbucketCloud;bitbucketDataCenter;azureDevOps;fake
type ScmProviderSpec struct {
	// ExactlyOneOf names azureDevOps, which has a different type on each kind, so it is declared on both
	// ScmProviderSpec and ClusterScmProviderSpec. Add a new provider to both lists.

	ScmProviderSpecCommon `json:",inline"`

	// AzureDevOps required configuration for Azure DevOps as the SCM provider
	AzureDevOps *AzureDevOps `json:"azureDevOps,omitempty"`
}

// ScmProviderStatus defines the observed state of ScmProvider
type ScmProviderStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#scmprovider",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// ScmProvider is the Schema for the scmproviders API
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ScmProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ScmProviderSpec   `json:"spec,omitempty"`
	Status ScmProviderStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the ScmProvider.
func (s *ScmProvider) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (s *ScmProvider) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (s *ScmProvider) SetStatusInstanceID(v *string)

//+kubebuilder:object:root=true

// ScmProviderList contains a list of ScmProvider
type ScmProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScmProvider `json:"items"`
}

func init()

// +kubebuilder:object:root=false
// +kubebuilder:object:generate:false
// +k8s:deepcopy-gen:interfaces=nil
// +k8s:deepcopy-gen=nil

// GenericScmProvider is a common interface for interacting with either cluster-scoped ClusterScmProvider
// or namespaced ScmProviders.
type GenericScmProvider interface {
	runtime.Object
	metav1.Object
	// GetSpec returns the spec as a ClusterScmProviderSpec, the superset of both kinds' specs, so callers can handle
	// either kind the same way. Fields only a ClusterScmProvider can set are empty for an ScmProvider.
	GetSpec() *ClusterScmProviderSpec
	SCMCallScope
}

// +kubebuilder:object:root:false
// +kubebuilder:object:generate:false
var _ GenericScmProvider = &ScmProvider{}

// GetSpec returns the ScmProvider's spec converted to a ClusterScmProviderSpec. The conversion is shallow: pointer
// fields such as secretRef and github are shared with the ScmProvider, so treat the result as read-only.
func (s *ScmProvider) GetSpec() *ClusterScmProviderSpec
```

### A9. CRD ClusterScmProvider (cluster-scoped) (`clusterscmprovider_types.go`)

```go
// file: clusterscmprovider_types.go
package v1alpha1

import (
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ClusterScmProviderKind is the kind of the ClusterScmProvider resource.
var ClusterScmProviderKind = reflect.TypeFor[ClusterScmProvider]().Name()

// ClusterScmProviderSpec defines the desired state of ClusterScmProvider. It matches ScmProviderSpec except that
// azureDevOps also accepts settings that are only safe on a cluster-scoped resource, which only cluster admins can
// create.
// +kubebuilder:validation:ExactlyOneOf=github;gitlab;forgejo;gitea;bitbucketCloud;bitbucketDataCenter;azureDevOps;fake
// +kubebuilder:validation:XValidation:rule="!has(self.azureDevOps) || !has(self.azureDevOps.workloadIdentity) || !has(self.secretRef)",message="secretRef must not be set when azureDevOps.workloadIdentity is used"
type ClusterScmProviderSpec struct {
	// ExactlyOneOf must list the same providers as the one on ScmProviderSpec.

	ScmProviderSpecCommon `json:",inline"`

	// AzureDevOps required configuration for Azure DevOps as the SCM provider
	AzureDevOps *ClusterAzureDevOps `json:"azureDevOps,omitempty"`
}

// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#clusterscmprovider",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster

// ClusterScmProvider is the Schema for the clusterscmproviders API.
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ClusterScmProvider struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterScmProviderSpec `json:"spec,omitempty"`
	Status ScmProviderStatus      `json:"status,omitempty"`
}

// GetConditions returns the conditions of the ClusterScmProvider.
func (s *ClusterScmProvider) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (s *ClusterScmProvider) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (s *ClusterScmProvider) SetStatusInstanceID(v *string)

// +kubebuilder:object:root=true

// ClusterScmProviderList contains a list of ClusterScmProvider.
type ClusterScmProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterScmProvider `json:"items"`
}

func init()

// +kubebuilder:object:root:false
// +kubebuilder:object:generate:false
var _ GenericScmProvider = &ClusterScmProvider{}

// GetSpec returns the spec of the cluster-scoped SCM provider.
func (s *ClusterScmProvider) GetSpec() *ClusterScmProviderSpec
```

### A10. CRD GitRepository (`gitrepository_types.go`)

```go
// file: gitrepository_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// GitRepositorySpec defines the desired state of GitRepository
// +kubebuilder:validation:ExactlyOneOf=github;gitlab;forgejo;gitea;bitbucketCloud;bitbucketDataCenter;azureDevOps;fake
type GitRepositorySpec struct {
	GitHub              *GitHubRepo              `json:"github,omitempty"`
	GitLab              *GitLabRepo              `json:"gitlab,omitempty"`
	Forgejo             *ForgejoRepo             `json:"forgejo,omitempty"`
	Gitea               *GiteaRepo               `json:"gitea,omitempty"`
	BitbucketCloud      *BitbucketCloudRepo      `json:"bitbucketCloud,omitempty"`
	BitbucketDataCenter *BitbucketDataCenterRepo `json:"bitbucketDataCenter,omitempty"`
	AzureDevOps         *AzureDevOpsRepo         `json:"azureDevOps,omitempty"`
	Fake                *FakeRepo                `json:"fake,omitempty"`
	// +kubebuilder:validation:Required
	ScmProviderRef ScmProviderObjectReference `json:"scmProviderRef"`
}

// ScmProviderObjectReference is a reference to a SCM provider object.
type ScmProviderObjectReference struct {
	// Kind is the type of resource being referenced
	// +kubebuilder:validation:Required
	// +kubebuilder:default:=ScmProvider
	// +kubebuilder:validation:Enum:=ScmProvider;ClusterScmProvider
	Kind string `json:"kind"`
	// Name is the name of the resource being referenced
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
}

// GitRepositoryStatus defines the observed state of GitRepository
type GitRepositoryStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#gitrepository",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// GitRepository is the Schema for the gitrepositories API
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.scmProviderRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type GitRepository struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GitRepositorySpec   `json:"spec,omitempty"`
	Status GitRepositoryStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the GitRepository.
func (gr *GitRepository) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (gr *GitRepository) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (gr *GitRepository) SetStatusInstanceID(v *string)

//+kubebuilder:object:root=true

// GitRepositoryList contains a list of GitRepository
type GitRepositoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitRepository `json:"items"`
}

func init()
```

### A11. CRD PromotionStrategy (`promotionstrategy_types.go`)

```go
// file: promotionstrategy_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// PromotionStrategySpec defines the desired state of PromotionStrategy
type PromotionStrategySpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// RepositoryReference indicates what repository to promote commits in.
	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`

	// ActiveCommitStatuses are commit statuses describing an actively running dry commit. If an active commit status
	// is failing for an environment, subsequent environments will not deploy the failing commit.
	//
	// The commit statuses specified in this field apply to all environments in the promotion sequence. You can also
	// specify commit statuses for individual environments in the `environments` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ActiveCommitStatuses []CommitStatusSelector `json:"activeCommitStatuses,omitempty"`

	// ProposedCommitStatuses are commit statuses describing a proposed dry commit, i.e. one that is not yet running
	// in a live environment. If a proposed commit status is failing for a given environment, the dry commit will not
	// be promoted to that environment.
	//
	// The commit statuses specified in this field apply to all environments in the promotion sequence. You can also
	// specify commit statuses for individual environments in the `environments` field.
	//
	// The ordering gate key from orderCommitStatusRef is injected onto each ChangeTransferPolicy automatically and
	// does not need to be declared here.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses,omitempty"`

	// OrderCommitStatusRef is a reference to the commit status gate that enforces promotion ordering across
	// environments. The controller injects that gate's key onto every ChangeTransferPolicy's proposedCommitStatuses.
	// +kubebuilder:validation:Required
	OrderCommitStatusRef OrderCommitStatusRef `json:"orderCommitStatusRef"`

	// Environments is the sequence of environments that a dry commit will be promoted through.
	// +kubebuilder:validation:MinItems:=1
	// +kubebuilder:validation:MaxItems:=500
	// +listType:=map
	// +listMapKey=branch
	Environments []Environment `json:"environments"`

	// ActivePath is the default repository subpath for this strategy's active state.
	// When set, proposed branches are created as <environment-branch>-next/<activePath>.
	// Individual environments can override this value via their own activePath field.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`

	// PullRequest configures SCM pull request behavior for all environments in this strategy.
	// +kubebuilder:validation:Optional
	PullRequest *PullRequestPolicySpec `json:"pullRequest,omitempty"`
}

// Environment defines a single environment in the promotion sequence.
// +kubebuilder:validation:XValidation:rule="!has(self.dependsOn) || self.dependsOn.all(d, d != self.branch)",message="branch cannot depend on itself"
type Environment struct {
	// Branch is the name of the active branch for the environment.
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`
	// AutoMerge determines whether the dry commit should be automatically merged into the next branch in the sequence.
	// If false, the dry commit will be proposed but not merged.
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=true
	AutoMerge *bool `json:"autoMerge,omitempty"`
	// ActiveCommitStatuses are commit statuses describing an actively running dry commit. If an active commit status
	// is failing for an environment, subsequent environments will not deploy the failing commit.
	//
	// The commit statuses specified in this field apply to this environment only. You can also specify commit statuses
	// for all environments in the `spec.activeCommitStatuses` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ActiveCommitStatuses []CommitStatusSelector `json:"activeCommitStatuses,omitempty"`
	// ProposedCommitStatuses are commit statuses describing a proposed dry commit, i.e. one that is not yet running
	// in a live environment. If a proposed commit status is failing for a given environment, the dry commit will not
	// be promoted to that environment.
	//
	// The commit statuses specified in this field apply to this environment only. You can also specify commit statuses
	// for all environments in the `spec.proposedCommitStatuses` field.
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses,omitempty"`

	// ActivePath optionally overrides the strategy-level activePath for this environment.
	// When set, this environment's CTP uses this path instead of spec.activePath.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`

	// DependsOn is the list of upstream environment branches this environment waits on before it becomes eligible
	// for promotion (evaluated by DependentsSuccessfulCommitStatus). An empty or omitted list makes this environment
	// a root when any environment declares dependsOn; when no environment declares dependsOn, that controller infers
	// a linear chain from spec.environments order.
	// Each item must not start with '-', contain ':', or contain '..'.
	// +optional
	// +listType:=set
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=100
	// +kubebuilder:validation:items:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	DependsOn []string `json:"dependsOn,omitempty"`
}

// CommitStatusSelector is used to select commit statuses by their key.
type CommitStatusSelector struct {
	// +required
	// +kubebuilder:validation:MinLength:=1
	// +kubebuilder:validation:MaxLength:=63
	// +kubebuilder:validation:Pattern:=`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
	Key string `json:"key"`
}

// ScmLabelsSpec configures dynamic SCM pull request labels via an expression.
type ScmLabelsSpec struct {
	// Expression is evaluated using the expr library (github.com/expr-lang/expr) against
	// ChangeTransferPolicy status and spec. It must return a list of SCM label name strings.
	//
	// Available variables:
	//   - Status: ChangeTransferPolicy status (Proposed/Active commit statuses, branch SHAs, etc.)
	//   - Spec: ChangeTransferPolicy spec (ActiveBranch, ProposedBranch, etc.)
	//   - PromotionStrategy: owning PromotionStrategy spec and status when available
	//
	// Each returned label name must satisfy the same validation as PullRequest.spec.labels
	// (non-empty, max 50 characters, no newlines, max 10 labels, unique).
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=8192
	Expression string `json:"expression"`
}

// PullRequestPolicySpec configures SCM pull request behavior for a promotion policy.
type PullRequestPolicySpec struct {
	// Labels configures dynamic SCM labels applied to promotion pull requests.
	// +kubebuilder:validation:Optional
	Labels *ScmLabelsSpec `json:"labels,omitempty"`
}

// PromotionStrategyStatus defines the observed state of PromotionStrategy
type PromotionStrategyStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the status of each environment in the promotion sequence.
	// +optional
	// +kubebuilder:validation:MaxItems=500
	// +listType:=map
	// +listMapKey=branch
	Environments []EnvironmentStatus `json:"environments,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the PromotionStrategy.
func (ps *PromotionStrategy) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (ps *PromotionStrategy) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (ps *PromotionStrategy) SetStatusInstanceID(v *string)

// EnvironmentStatus defines the observed state of an environment in a PromotionStrategy.
type EnvironmentStatus struct {
	// Branch is the name of the active branch for the environment.
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
	// Proposed is the state of the proposed branch for the environment.
	Proposed CommitBranchState `json:"proposed"`
	// Active is the state of the active branch for the environment.
	Active CommitBranchState `json:"active"`

	// PullRequest is the state of the pull request that was created for this environment.
	PullRequest *PullRequestCommonStatus `json:"pullRequest,omitempty"`

	// LastHealthyDryShas is a list of dry commits that were observed to be healthy in the environment.
	// +kubebuilder:validation:Optional
	LastHealthyDryShas []HealthyDryShas `json:"lastHealthyDryShas"`
}

// HealthyDryShas is a list of dry commits that were observed to be healthy in the environment.
type HealthyDryShas struct {
	// Sha is the commit SHA of the dry commit that was observed to be healthy.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`
	// Time is the time when the proposed commit for the given dry SHA was merged into the active branch.
	Time metav1.Time `json:"time"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#promotionstrategy",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// PromotionStrategy is the Schema for the promotionstrategies API
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type PromotionStrategy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PromotionStrategySpec   `json:"spec"`
	Status PromotionStrategyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// PromotionStrategyList contains a list of PromotionStrategy
type PromotionStrategyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromotionStrategy `json:"items"`
}

func init()
```

### A12. CRD ChangeTransferPolicy (`changetransferpolicy_types.go`)

```go
// file: changetransferpolicy_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ChangeTransferPolicySpec defines the desired state of ChangeTransferPolicy
type ChangeTransferPolicySpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// RepositoryReference what repository to open the PR on.
	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`

	// ProposedBranch staging hydrated branch
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	ProposedBranch string `json:"proposedBranch"`

	// ActiveBranch staging hydrated branch
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	ActiveBranch string `json:"activeBranch"`

	// ActivePath is an optional repository subpath for this policy's active state.
	// When set, hydrator metadata is read from <activePath>/hydrator.metadata.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`

	// +kubebuilder:validation:Optional
	// +kubebuilder:default:=true
	AutoMerge *bool `json:"autoMerge,omitempty"`

	// ActiveCommitStatuses lists the statuses to be monitored on the active branch
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ActiveCommitStatuses []CommitStatusSelector `json:"activeCommitStatuses"`

	// ProposedCommitStatuses lists the statuses to be monitored on the proposed branch
	// +kubebuilder:validation:Optional
	// +listType:=map
	// +listMapKey=key
	ProposedCommitStatuses []CommitStatusSelector `json:"proposedCommitStatuses"`

	// PullRequest configures SCM pull request behavior for this change transfer policy.
	// Copied from the owning PromotionStrategy by the PromotionStrategy controller.
	// +kubebuilder:validation:Optional
	PullRequest *PullRequestPolicySpec `json:"pullRequest,omitempty"`
}

// ChangeRequestPolicyCommitStatusPhase defines the phase of a commit status in a ChangeTransferPolicy.
type ChangeRequestPolicyCommitStatusPhase struct {
	// Key staging hydrated branch
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength:=1
	// +kubebuilder:validation:MaxLength:=63
	// +kubebuilder:validation:Pattern:=`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
	Key string `json:"key"`

	// Phase what phase is the status in
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum:=pending;success;failure
	Phase string `json:"phase"`

	// Url is the URL of the commit status
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	Url string `json:"url,omitempty"`

	// Description is the description of the commit status
	Description string `json:"description,omitempty"`
}

// CommitBranchState defines the state of a branch in a ChangeTransferPolicy.
type CommitBranchState struct {
	// Dry is the dry state of the branch, which is the commit that is being proposed.
	// +nullable
	Dry CommitShaState `json:"dry,omitempty"`
	// Hydrated is the hydrated state of the branch, which is the commit that is currently being worked on.
	Hydrated CommitShaState `json:"hydrated,omitempty"`
	// Note is the hydrator metadata from the git note attached to the hydrated commit.
	Note *HydratorMetadata `json:"note,omitempty"`
	// CommitStatuses is a list of commit statuses that are being monitored for this branch.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=100
	// +listType:=map
	// +listMapKey=key
	CommitStatuses []ChangeRequestPolicyCommitStatusPhase `json:"commitStatuses,omitempty"`
}

// HydratorMetadata contains metadata about the hydrated commit.
// This is extracted from the git note or metadata file.
type HydratorMetadata struct {
	// RepoURL is the URL of the repository where the commit is located.
	RepoURL string `json:"repoURL,omitempty"`
	// DrySha is the SHA of the commit that was used as the dry source for hydration.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	DrySha string `json:"drySha,omitempty"`
	// Author is the author of the dry commit that was used to hydrate the branch.
	Author string `json:"author,omitempty"`
	// Date is the date of the dry commit that was used to hydrate the branch.
	Date metav1.Time `json:"date,omitempty"`
	// Subject is the subject line of the dry commit that was used to hydrate the branch.
	Subject string `json:"subject,omitempty"`
	// Body is the body of the dry commit that was used to hydrate the branch without the subject.
	Body string `json:"body,omitempty"`
	// References are the references to other commits, that went into the hydration of the branch.
	// +kubebuilder:validation:MaxItems=100
	References []RevisionReference `json:"references,omitempty"`
}

// CommitShaState defines the state of a commit in a branch.
type CommitShaState struct {
	// Sha is the SHA of the commit in the branch
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha,omitempty"`
	// CommitTime is the time the commit was made
	CommitTime metav1.Time `json:"commitTime,omitempty"`
	// RepoURL is the URL of the repository where the commit is located
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	RepoURL string `json:"repoURL,omitempty"`
	// Author is the author of the commit
	Author string `json:"author,omitempty"`
	// Subject is the subject line of the commit message
	Subject string `json:"subject,omitempty"`
	// Body is the body of the commit message without the subject line
	Body string `json:"body,omitempty"`
	// References are the references to other commits, that went into the hydration of the branch
	// +kubebuilder:validation:MaxItems=100
	References []RevisionReference `json:"references,omitempty"`
}

// ChangeTransferPolicyStatus defines the observed state of ChangeTransferPolicy
type ChangeTransferPolicyStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Proposed is the state of the proposed branch.
	Proposed CommitBranchState `json:"proposed,omitempty"`
	// Active is the state of the active branch.
	Active CommitBranchState `json:"active,omitempty"`
	// PullRequest is the state of the pull request that was created for this ChangeTransferPolicy.
	PullRequest *PullRequestCommonStatus `json:"pullRequest,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

const (
	// MaxEnvironments is the maximum number of environments on a PromotionStrategy spec and status.
	MaxEnvironments = 500
	// MaxCommitStatuses is the maximum number of commit statuses stored on a branch state.
	MaxCommitStatuses = 100
	// MaxRevisionReferences is the maximum number of related-commit references on a hydrated or dry commit.
	MaxRevisionReferences = 100
)

// PullRequestCommonStatus defines the common status fields for a pull request.
type PullRequestCommonStatus struct {
	// ID is the unique identifier of the pull request, set by the SCM.
	ID string `json:"id,omitempty"`
	// State is the state of the pull request.
	// +kubebuilder:validation:Enum=closed;merged;open;merged-or-closed;unknown
	State PullRequestState `json:"state,omitempty"`
	// PRCreationTime is the time when the pull request was created.
	PRCreationTime metav1.Time `json:"prCreationTime,omitempty"`
	// PRMergeTime is the time when the pull request was merged. This time can vary slightly from the actual merge time because
	// it is the time when the ChangeTransferPolicy controller sets the pull requests spec to merge. In the future we plan on making
	// this time more accurate by fetching the actual merge time from the SCM via the webhook this would then be updated in the git note
	// for that commit.
	PRMergeTime metav1.Time `json:"prMergeTime,omitempty"`
	// Url is the URL of the pull request.
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	Url string `json:"url,omitempty"`
	// MergedTargetSha is the SHA that the target branch points at after the merge. It is a merge commit
	// only when the SCM created one; squash and fast-forward merges report the resulting commit on the
	// target branch instead. In the live pull request status it is mirrored from the PullRequest resource
	// and is empty until the merge is observed; in a History entry it is the active-branch commit the
	// entry describes.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	MergedTargetSha string `json:"mergedTargetSha,omitempty"`
	// ExternallyMergedOrClosed indicated that the pull request was no longer open on the SCM while
	// promotion still desired it open. The PullRequest controller no longer sets this field.
	//
	// Deprecated: Use status.state merged-or-closed or unknown instead. Existing values may still
	// appear when mirrored from older PullRequest status. This field may be removed in a future API
	// revision.
	// +optional
	ExternallyMergedOrClosed *bool `json:"externallyMergedOrClosed,omitempty"`
}

// GetConditions returns the conditions of the ChangeTransferPolicy
func (ps *ChangeTransferPolicy) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (ps *ChangeTransferPolicy) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (ps *ChangeTransferPolicy) SetStatusInstanceID(v *string)

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#changetransferpolicy",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// ChangeTransferPolicy is the Schema for the changetransferpolicies API
// +kubebuilder:printcolumn:name="Active Dry Sha",type=string,JSONPath=`.status.active.dry.sha`
// +kubebuilder:printcolumn:name="Proposed Dry Sha",type=string,JSONPath=`.status.proposed.dry.sha`
// +kubebuilder:printcolumn:name="Proposed Note Dry Sha",type=string,JSONPath=`.status.proposed.note.drySha`
// +kubebuilder:printcolumn:name="PR State",type=string,JSONPath=`.status.pullRequest.state`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ChangeTransferPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ChangeTransferPolicySpec   `json:"spec,omitempty"`
	Status ChangeTransferPolicyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// ChangeTransferPolicyList contains a list of ChangeTransferPolicy
type ChangeTransferPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ChangeTransferPolicy `json:"items"`
}

func init()
```

### A13. CRD ChangeTransferPolicyHistory (`changetransferpolicyhistory_types.go`)

```go
// file: changetransferpolicyhistory_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ChangeTransferPolicyHistorySpec defines the desired state of ChangeTransferPolicyHistory.
type ChangeTransferPolicyHistorySpec struct {
	// RepositoryReference is the repository whose active branch is inspected to reconstruct
	// the promotion history.
	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`

	// ActiveBranch is the hydrated active branch whose merged changes are reconstructed into history.
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	ActiveBranch string `json:"activeBranch"`

	// ActivePath is an optional repository subpath for this environment's active state.
	// When set, hydrator metadata is read from <activePath>/hydrator.metadata.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MinLength=1
	ActivePath string `json:"activePath,omitempty"`
}

// ChangeTransferPolicyHistoryStatus defines the observed state of ChangeTransferPolicyHistory.
type ChangeTransferPolicyHistoryStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// History defines the history of promoted changes for this environment. You can think of
	// it as a list of PRs merged by GitOps Promoter. It will not include changes that were manually merged.
	// The history length is at most 20 entries.
	// History is constructed on a best-effort basis and should be used for informational purposes only.
	// History is in reverse chronological order (newest is first).
	// +kubebuilder:validation:MaxItems=20
	History []History `json:"history,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// MaxPromotionHistory is the maximum number of promotion history entries stored on
// ChangeTransferPolicyHistory.status.history.
const MaxPromotionHistory = 20

// History describes a particular change that was promoted into an environment's active branch.
type History struct {
	// Proposed is the state of the proposed branch at the time the PR was merged.
	Proposed CommitBranchStateHistoryProposed `json:"proposed,omitempty"`
	// Active is the state of the active branch after the PR merged. Its dry state is read back from
	// <activePath>/hydrator.metadata on the merge commit and its hydrated state from that commit itself, so both
	// describe what actually merged regardless of merge style. Its commitStatuses are the active commit statuses
	// last recorded for that commit, taken from the snapshot trailers of the commit that replaced it; they are
	// empty for the current active commit, whose live statuses are on the ChangeTransferPolicy.
	Active CommitBranchState `json:"active,omitempty"`
	// PullRequest is the state of the pull request that promoted this change.
	PullRequest *PullRequestCommonStatus `json:"pullRequest,omitempty"`
	// MergeCommitSnapshotMismatch indicates hydrator metadata on the SCM-reported merge commit disagreed with
	// the promoter's last snapshot (typically an external merge after the proposed branch advanced). When true,
	// the fields this entry rebuilds from its snapshot trailers — proposed.commitStatuses, plus proposed.hydrated
	// when the merge was a squash (a single-parent squash commit gives the controller nothing to reconstruct the
	// hydrated sha from) — may describe the earlier proposed revision rather than what actually merged.
	MergeCommitSnapshotMismatch bool `json:"mergeCommitSnapshotMismatch,omitempty"`
	// RestoredFrom is set when this entry describes a manual restore of the active branch rather than a merged
	// pull request. Its value is the hydrated SHA the branch was restored to. A restore reuses that version's
	// tree, so active.dry repeats an earlier entry's dry SHA; this field is what distinguishes the two. The
	// pull request and proposed commit status fields, including pullRequest.prMergeTime, are copied from the
	// restored version and describe the original promotion, not the restore. active.hydrated is the restore commit
	// itself, so active.hydrated.commitTime is when the restore was written.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	RestoredFrom string `json:"restoredFrom,omitempty"`
	// RestoreUnblockedAt is set on a restore entry once spec.blockEnvironment is false and the controller
	// has stamped Promoter-restore-unblocked-at on the restore commit's promotion-history note (RFC 3339).
	// While restoredFrom is set and this field is empty, auto-merge is blocked and the dry SHA the restore
	// moved off of is blocked from opening a pull request.
	// +optional
	RestoreUnblockedAt *metav1.Time `json:"restoreUnblockedAt,omitempty"`
}

// CommitBranchStateHistoryProposed is identical to CommitBranchState minus the Dry state. In the context of History, the Dry state is not relevant as
// the proposed dry side at merge becomes the Active.
type CommitBranchStateHistoryProposed struct {
	// Hydrated is the hydrated state of the branch, which is the commit that is currently being worked on.
	// Read from the snapshot trailers. On a regular merge it is corrected to the merge commit's second parent,
	// but a squash commit has only one parent, so when the entry's mergeCommitSnapshotMismatch is true and the
	// merge was a squash the stale snapshot value is kept.
	Hydrated CommitShaState `json:"hydrated,omitempty"`
	// CommitStatuses is a list of commit statuses that were being monitored for this branch.
	// This contains the state frozen at the moment the PR was merged. When the entry's
	// mergeCommitSnapshotMismatch is true, these phases come from snapshot trailers describing the proposed
	// revision the promoter last saw, which is not necessarily the revision that merged.
	// +kubebuilder:validation:MaxItems=100
	CommitStatuses []ChangeRequestPolicyCommitStatusPhase `json:"commitStatuses,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#changetransferpolicyhistory",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ChangeTransferPolicyHistory is the Schema for the changetransferpolicyhistories API.
// +kubebuilder:printcolumn:name="Active Branch",type=string,JSONPath=`.spec.activeBranch`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ChangeTransferPolicyHistory struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of ChangeTransferPolicyHistory
	// +required
	Spec ChangeTransferPolicyHistorySpec `json:"spec"`

	// status defines the observed state of ChangeTransferPolicyHistory
	// +optional
	Status ChangeTransferPolicyHistoryStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ChangeTransferPolicyHistoryList contains a list of ChangeTransferPolicyHistory.
type ChangeTransferPolicyHistoryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ChangeTransferPolicyHistory `json:"items"`
}

// GetConditions returns the conditions of the ChangeTransferPolicyHistory.
func (ctph *ChangeTransferPolicyHistory) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (ctph *ChangeTransferPolicyHistory) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (ctph *ChangeTransferPolicyHistory) SetStatusInstanceID(v *string)

func init()
```

### A14. CRD PullRequest (`pullrequest_types.go`)

```go
// file: pullrequest_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// PullRequestSpec defines the desired state of PullRequest
type PullRequestSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// RepositoryReference indicates what repository to open the PR on.
	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`
	// Title is the title of the pull request.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Title string `json:"title"`
	// Immutability is enforced via an explicit XValidation rule rather than the k8s immutable
	// marker: controller-gen iterates markers of different names in random map order, so mixing
	// the two makes the emitted x-kubernetes-validations rule order nondeterministic.

	// TargetBranch is the head the git reference we are merging from Head ---> Base
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="field is immutable"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	TargetBranch string `json:"targetBranch"`
	// Immutability via explicit XValidation rather than the k8s immutable marker — see TargetBranch.

	// SourceBranch is the base the git reference that we are merging into Head ---> Base
	// Must not start with '-', contain ':', or contain '..'.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="field is immutable"
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	SourceBranch string `json:"sourceBranch"`
	// Description is the description body of the pull/merge request
	Description string `json:"description,omitempty"`
	// Commit contains configuration for how we will merge/squash/etc the pull request.
	Commit CommitConfiguration `json:"commit,omitempty"`
	// MergeSha is the commit SHA that the head branch must match before the PR can be merged.
	// This prevents a race condition where a PR is merged with a different commit than intended.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	MergeSha string `json:"mergeSha"`
	// State of the pull request (closed, merged, or open). Must always be "open" when creating a new pull request.
	// This value may not be changed to "closed" or "merged" unless the pull request status.id is set.
	// +kubebuilder:default:=open
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=closed;merged;open
	State PullRequestState `json:"state"`

	// Labels is the desired set of SCM pull request labels (not Kubernetes metadata labels).
	// Written by the ChangeTransferPolicy controller from pullRequest.labels.expression evaluation.
	// +kubebuilder:validation:Optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=50
	// +kubebuilder:validation:items:Pattern=`^[^\n\r\x00]+$`
	Labels []string `json:"labels,omitempty"`
}

// CommitConfiguration defines the commit configuration for how we will merge/squash/etc the pull request.
type CommitConfiguration struct {
	// Message is the commit message that will be written for the commit that's made when merging the PR.
	Message string `json:"message"`
}

// PullRequestStatus defines the observed state of PullRequest
type PullRequestStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ID the id of the pull request
	ID string `json:"id,omitempty"`
	// State of the merge request closed/merged/open
	// +kubebuilder:validation:Enum="";closed;merged;open;merged-or-closed;unknown
	State PullRequestState `json:"state,omitempty"`
	// PRCreationTime the time the PR was created
	PRCreationTime metav1.Time `json:"prCreationTime,omitempty"`
	// Url is the URL of the pull request.
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	Url string `json:"url,omitempty"`
	// MergedTargetSha is the SHA that spec.targetBranch points at after the merge, as reported by
	// the SCM. It is a merge commit only when the SCM created one; squash and fast-forward merges
	// report the resulting commit on the target branch instead.
	// Set once by the PullRequest controller, either from the merge response for providers that
	// report the SHA there, or from a Get-by-ID lookup when FindOpen no longer finds the PR
	// (external merges, and providers whose merge response omits the SHA). The value is write-once:
	// a resource merges at most once, so the controller never replaces a non-empty value, even if a
	// provider later reports a different SHA.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	MergedTargetSha string `json:"mergedTargetSha,omitempty"`
	// ExternallyMergedOrClosed indicated that the pull request was no longer open on the SCM while the
	// resource still desired it open. The PullRequest controller no longer sets this field.
	//
	// Deprecated: Use status.state merged-or-closed or unknown instead. Existing values are preserved
	// when copied to ChangeTransferPolicy status. This field may be removed in a future API revision.
	// +optional
	ExternallyMergedOrClosed *bool `json:"externallyMergedOrClosed,omitempty"`

	// SCMSyncedSpecDigest fingerprints title and description last successfully synced
	// to the SCM via provider.Update on an open pull request.
	// +optional
	SCMSyncedSpecDigest string `json:"scmSyncedSpecDigest,omitempty"`

	// AppliedLabels lists SCM labels successfully applied by gitops-promoter (for sync and retraction).
	// +kubebuilder:validation:Optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=50
	// +kubebuilder:validation:items:Pattern=`^[^\n\r\x00]+$`
	AppliedLabels []string `json:"appliedLabels,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the PullRequest.
func (ps *PullRequest) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (ps *PullRequest) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (ps *PullRequest) SetStatusInstanceID(v *string)

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#pullrequest",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// PullRequest is the Schema for the pullrequests API
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=`.status.state`
// +kubebuilder:printcolumn:name="ID",type=string,JSONPath=`.status.id`
// +kubebuilder:printcolumn:name="Source",type=string,JSONPath=`.spec.sourceBranch`,priority=1
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetBranch`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=`.status.url`,priority=1
// +kubebuilder:validation:XValidation:rule=`self.spec.state == 'open' || has(self.status.id) && self.status.id != ""`,message="Cannot transition to 'closed' or 'merged' state when status.id is empty"
// +kubebuilder:validation:XValidation:rule=`!has(self.status) || !has(self.status.mergedTargetSha) || (has(self.status.state) && self.status.state == 'merged')`,message="mergedTargetSha may only be set when status.state is merged"
// +kubebuilder:validation:XValidation:rule=`!has(self.status) || !has(self.status.state) || self.status.state != 'merged-or-closed' && self.status.state != 'unknown' || !has(self.status.mergedTargetSha)`,message="mergedTargetSha may not be set when status.state is merged-or-closed or unknown"
// Once recorded, the SHA can be neither replaced nor cleared: a resource merges at most once, so any
// later disagreement is provider inconsistency or a status write built from a stale informer read, and
// honoring it would strand the promotion history note already written against the original SHA. Such a
// write is rejected rather than merged, which surfaces as a failed status apply and a retry.
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.mergedTargetSha) || (has(self.status) && has(self.status.mergedTargetSha) && self.status.mergedTargetSha == oldSelf.status.mergedTargetSha)`,message="mergedTargetSha is immutable once set"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.state) || !(oldSelf.status.state in ['merged', 'closed', 'merged-or-closed']) || self.spec == oldSelf.spec`,message="spec is immutable once status.state is merged, closed, or merged-or-closed"
// +kubebuilder:validation:XValidation:rule=`!has(oldSelf.status) || !has(oldSelf.status.state) || !(oldSelf.status.state in ['merged', 'closed', 'unknown']) || self.status.state == oldSelf.status.state`,message="status.state is immutable once merged, closed, or unknown"
type PullRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PullRequestSpec   `json:"spec,omitempty"`
	Status PullRequestStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// PullRequestList contains a list of PullRequest
type PullRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PullRequest `json:"items"`
}

func init()

// PullRequestState represents the state of a pull request.
type PullRequestState string

const (
	// PullRequestClosed indicates that the pull request is closed.
	PullRequestClosed PullRequestState = "closed"
	// PullRequestOpen indicates that the pull request is open.
	PullRequestOpen PullRequestState = "open"
	// PullRequestMerged indicates that the pull request has been merged.
	PullRequestMerged PullRequestState = "merged"
	// PullRequestMergedOrClosed indicates FindOpen missed the PR while status.id is set; Get resolves merge vs close.
	PullRequestMergedOrClosed PullRequestState = "merged-or-closed"
	// PullRequestUnknown indicates the SCM no longer has a record for status.id.
	PullRequestUnknown PullRequestState = "unknown"
)
```

### A15. CRD CommitStatus (`commitstatus_types.go`)

```go
// file: commitstatus_types.go
package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// CommitStatusSpec defines the desired state of CommitStatus
type CommitStatusSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// +kubebuilder:validation:Required
	RepositoryReference ObjectReference `json:"gitRepositoryRef"`

	// SHA is the commit SHA to set the status on.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`

	// Name is the name of the commit status.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Description is a human-readable description of the commit status.
	// This is shown in the SCM provider (GitHub, GitLab, etc.) as the commit status description.
	// Use an action-oriented message to convey that the system is actively working. For example,
	// "Waiting for approval" instead of "Approval pending."
	Description string `json:"description"`

	// Phase is the state of the commit status. This will be mapped to the appropriate equivalent in the SCM.
	// +kubebuilder:validation:Required
	// +kubebuilder:default:=pending
	// +kubebuilder:validation:Enum:=pending;success;failure
	Phase CommitStatusPhase `json:"phase"` // pending, success, failure
	// (Github: error, failure, pending, success)
	// (Gitlab: pending, running, success, failed, canceled)
	// (Bitbucket Cloud: INPROGRESS, STOPPED, SUCCESSFUL, FAILED)

	// Url is a URL that the user can follow to see more details about the status
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	Url string `json:"url,omitempty"`

	// PublishTo is the set of destinations for this commit status.
	// - "scm": post the status to the SCM provider
	// The default is ["scm"]. An empty list keeps the status in Kubernetes and does not post it to the SCM.
	// Omitting the field uses the default. The controller posts to the SCM when "scm" is present.
	// Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`
}

// CommitStatusStatus defines the observed state of CommitStatus
type CommitStatusStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Id is the unique identifier of the commit status, set by the SCM
	Id string `json:"id,omitempty"`
	// Sha is the commit SHA that the status is set on.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha,omitempty"`
	// Phase is the state of the commit status. This will be mapped to the appropriate equivalent in the SCM.
	// +kubebuilder:default:=pending
	// +kubebuilder:validation:Enum:=pending;success;failure;""
	// +kubebuilder:validation:Optional
	Phase CommitStatusPhase `json:"phase,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the CommitStatus
func (cs *CommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (cs *CommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (cs *CommitStatus) SetStatusInstanceID(v *string)

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#commitstatus",description="CRD reference (examples and behavior)"
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// CommitStatus is the Schema for the commitstatuses API
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=`.metadata.labels['promoter\.argoproj\.io/commit-status']`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Sha",type=string,JSONPath=`.status.sha`
// +kubebuilder:printcolumn:name="Name",type=string,JSONPath=`.spec.name`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`,priority=1
type CommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   CommitStatusSpec   `json:"spec,omitempty"`
	Status CommitStatusStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// CommitStatusList contains a list of CommitStatus
type CommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CommitStatus `json:"items"`
}

func init()

// GateEnvironmentCommitStatus mirrors per-environment child CommitStatus report fields
// (phase, description, url, reportedSha). Used on gate CR status.environments[] only — not embedded in CommitStatusSpec.
type GateEnvironmentCommitStatus struct {
	// Phase mirrors child CommitStatus.spec.phase.
	// +kubebuilder:validation:Enum:=pending;success;failure;""
	// +optional
	Phase CommitStatusPhase `json:"phase,omitempty"`

	// Description mirrors child CommitStatus.spec.description.
	// +optional
	Description string `json:"description,omitempty"`

	// Url mirrors child CommitStatus.spec.url.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:XValidation:rule="self == '' || isURL(self)",message="must be a valid URL"
	// +kubebuilder:validation:Pattern="^(https?://.*)?$"
	Url string `json:"url,omitempty"`

	// ReportedSha is the hydrated SHA the child CommitStatus is attached to (CommitStatus.spec.sha).
	// Semantics depend on the parent gate (proposed vs active hydrated SHA).
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})?$`
	ReportedSha string `json:"reportedSha,omitempty"`
}

// CommitStatusPhase represents the phase of a commit status.
type CommitStatusPhase string

const (
	// CommitPhaseFailure indicates that the commit status has failed.
	CommitPhaseFailure CommitStatusPhase = "failure"
	// CommitPhaseSuccess indicates that the commit status has been successfully completed.
	CommitPhaseSuccess CommitStatusPhase = "success"
	// CommitPhasePending indicates that the commit status is still being processed or has not yet been set.
	CommitPhasePending CommitStatusPhase = "pending"
)

// CommitStatusPublishTo is one destination a commit status can be published to.
type CommitStatusPublishTo string

const (
	// CommitStatusPublishToSCM posts the commit status to the SCM provider. This is the default destination.
	CommitStatusPublishToSCM CommitStatusPublishTo = "scm"
)

// PublishesToSCM reports whether targets includes the SCM destination.
// A nil pointer and an empty list are local-only. The API server defaults an omitted field to ["scm"] before reconcile.
func PublishesToSCM(targets *[]CommitStatusPublishTo) bool
```

### A16. CRD ArgoCDCommitStatus (`argocdcommitstatus_types.go`)

```go
// file: argocdcommitstatus_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ArgoCDCommitStatusSpec defines the desired state of ArgoCDCommitStatus.
type ArgoCDCommitStatusSpec struct {
	// PromotionStrategyRef is a reference to the promotion strategy that this commit status applies to.
	// +kubebuilder:validation:Required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef,omitempty"`

	// Key is the gate name referenced in the PromotionStrategy's activeCommitStatuses.
	// When omitted, the CRD default is argocd-health. Set Key explicitly, even if you use the CRD default.
	// Must be lowercase alphanumeric with hyphens, 1–63 characters (pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$).
	// +optional
	// +kubebuilder:default=argocd-health
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key,omitempty"`

	// ApplicationSelector is a label selector that selects the Argo CD applications to which this commit status applies.
	// +kubebuilder:validation:Required
	ApplicationSelector *metav1.LabelSelector `json:"applicationSelector,omitempty"`

	// URL generates the URL to use in the CommitStatus, for example a link to the Argo CD UI.
	// +kubebuilder:validation:Optional
	URL URLConfig `json:"url,omitempty"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`
}

// CommitStatusKey returns spec.key, or the default when Key is empty.
//
// Deprecated: CommitStatusKey exists only for clusters running a CRD without spec.key defaulting
// (for example resources created before the key field existed). The API server applies the CRD
// default when key is omitted on create/update, so controllers should use spec.Key directly.
// TODO(v1.0, #1465): remove when spec.key becomes required.
func (s *ArgoCDCommitStatusSpec) CommitStatusKey() string

// URLConfig is a template that can be rendered using the Go template engine.
type URLConfig struct {
	// Template is a Go text template used to generate the CommitStatus URL. A function called
	// urlQueryEscape is available to escape URL query parameters. The template can be configured
	// with options (url.options) to control behavior when a variable is not present.
	//
	// Available template variables depend on the parent resource that embeds URLConfig
	// (ArgoCDCommitStatus or DependentsSuccessfulCommitStatus). See the
	// corresponding gate documentation for the variable set and examples.
	//
	// +kubebuilder:validation:Optional
	Template string `json:"template,omitempty"`

	// Options sets options for the template. Options are described by
	// strings, either a simple string or "key=value". There can be at
	// most one equals sign in an option string. If the option string
	// is unrecognized or otherwise invalid, Option panics.
	//
	// Known options:
	//
	// missingkey: Control the behavior during execution if a map is
	// indexed with a key that is not present in the map.
	//
	//	"missingkey=default" or "missingkey=invalid"
	//		The default behavior: Do nothing and continue execution.
	//		If printed, the result of the index operation is the string
	//		"<no value>".
	//	"missingkey=zero"
	//		The operation returns the zero value for the map type's element.
	//	"missingkey=error"
	//		Execution stops immediately with an error.
	//
	// +kubebuilder:validation:Optional
	Options []string `json:"options,omitempty"`
}

// ArgoCDCommitStatusStatus defines the observed state of ArgoCDCommitStatus.
type ArgoCDCommitStatusStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ApplicationsSelected represents the Argo CD applications that are selected by the commit status.
	// This field is sorted by environment (same order as the referenced PromotionStrategy), then namespace, then name.
	ApplicationsSelected []ApplicationsSelected `json:"applicationsSelected,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the ArgoCDCommitStatus.
func (cs *ArgoCDCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (cs *ArgoCDCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (cs *ArgoCDCommitStatus) SetStatusInstanceID(v *string)

// ApplicationsSelected represents the Argo CD applications that are selected by the commit status. The fields in this
// struct are all required, since the controller should always fully construct this information.
type ApplicationsSelected struct {
	// Namespace is the namespace of the Argo CD application.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// Name is the name of the Argo CD application.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
	// Phase is the current phase of the commit status.
	// +required
	// +kubebuilder:validation:Enum:=pending;success;failure
	Phase CommitStatusPhase `json:"phase"`
	// Sha is the commit SHA that the application is synced to.
	// This field is only populated when the application's sync status is Synced.
	// When the sync status is OutOfSync or Unknown, this field will be empty because
	// Status.Sync.Revision may contain a branch name instead of a SHA.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +required
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^(|[a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`
	// LastTransitionTime is the last time the phase transitioned.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
	// Environment is the syncSource.targetBranch of the Argo CD application (in effect, its environment).
	// +required
	// +kubebuilder:validation:MinLength=1
	Environment string `json:"environment"`
	// ClusterName is the name of the cluster that the application manifest is deployed to. An empty string indicates
	// the local cluster. There is no minimum length, since the local cluster is represented by an empty string.
	ClusterName string `json:"clusterName"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#argocdcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ArgoCDCommitStatus is the Schema for the argocdcommitstatuses API.
// +kubebuilder:printcolumn:name="PromotionStrategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ArgoCDCommitStatus struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ArgoCDCommitStatusSpec   `json:"spec,omitempty"`
	Status ArgoCDCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ArgoCDCommitStatusList contains a list of ArgoCDCommitStatus.
type ArgoCDCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ArgoCDCommitStatus `json:"items"`
}

func init()
```

### A17. CRD TimedCommitStatus (`timedcommitstatus_types.go`)

```go
// file: timedcommitstatus_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// TimedCommitStatusSpec defines the desired state of TimedCommitStatus
type TimedCommitStatusSpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file
	// The following markers will use OpenAPI v3 schema to validate the value
	// More info: https://book.kubebuilder.io/reference/markers/crd-validation.html

	// PromotionStrategyRef is a reference to the promotion strategy that this timed commit status applies to.
	// +required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Key is the gate name referenced in the PromotionStrategy's activeCommitStatuses or
	// proposedCommitStatuses. When omitted, the CRD default is timer. Set Key explicitly, even if you use the CRD default.
	// Must be lowercase alphanumeric with hyphens, 1–63 characters (pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$).
	// +optional
	// +kubebuilder:default=timer
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key,omitempty"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`

	// +required
	Environments []TimedCommitStatusEnvironments `json:"environments"`
}

// CommitStatusKey returns spec.key, or the default when Key is empty.
//
// Deprecated: CommitStatusKey exists only for clusters running a CRD without spec.key defaulting
// (for example resources created before the key field existed). The API server applies the CRD
// default when key is omitted on create/update, so controllers should use spec.Key directly.
// TODO(v1.0, #1465): remove when spec.key becomes required.
func (s *TimedCommitStatusSpec) CommitStatusKey() string

// TimedCommitStatusEnvironments defines the branch/environment and duration to wait before reporting the gate as success.
type TimedCommitStatusEnvironments struct {
	// Branch is the name of the branch/environment you want to gate for the configured duration.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
	// Duration is the time duration to wait before considering the commit status as success.
	// The duration should be in a format accepted by Go's time.ParseDuration function, e.g., "5m", "1h30m".
	// +required
	Duration metav1.Duration `json:"duration"`
}

// TimedCommitStatusStatus defines the observed state of TimedCommitStatus.
type TimedCommitStatusStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the status of each environment being tracked.
	// +listType=map
	// +listMapKey=branch
	// +optional
	Environments []TimedCommitStatusEnvironmentsStatus `json:"environments,omitempty"`

	// Conditions represent the latest available observations of an object's state
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// TimedCommitStatusEnvironmentsStatus defines the observed timing status for a specific environment.
type TimedCommitStatusEnvironmentsStatus struct {
	// Branch is the name of the branch/environment.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// Sha is the commit SHA being tracked for this environment.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +required
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`

	// CommitTime is when the commit was deployed to the active environment.
	// +required
	CommitTime metav1.Time `json:"commitTime"`

	// RequiredDuration is the duration that must elapse before promotion is allowed.
	// If this is updated in the spec with a pending time. The new duration will be calculated from the original CommitTime.
	// Allowing you to extend the duration of an already deployed commit, if the time has not yet elapsed.
	// +required
	RequiredDuration metav1.Duration `json:"requiredDuration"`

	// Phase represents the current phase of the timed gate.
	// +kubebuilder:validation:Enum=pending;success
	// +required
	Phase string `json:"phase"`

	// AtMostDurationRemaining is the maximum amount of time remaining until the gate is satisfied.
	// This is calculated at reconciliation time. When the gate is satisfied (phase=success), this will be 0.
	// +required
	AtMostDurationRemaining metav1.Duration `json:"atMostDurationRemaining"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#timedcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// TimedCommitStatus is the Schema for the timedcommitstatuses API
// +kubebuilder:printcolumn:name="PromotionStrategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type TimedCommitStatus struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of TimedCommitStatus
	// +required
	Spec TimedCommitStatusSpec `json:"spec"`

	// status defines the observed state of TimedCommitStatus
	// +optional
	Status TimedCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TimedCommitStatusList contains a list of TimedCommitStatus
type TimedCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TimedCommitStatus `json:"items"`
}

// GetConditions returns the conditions of the TimedCommitStatus.
func (tcs *TimedCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (tcs *TimedCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (tcs *TimedCommitStatus) SetStatusInstanceID(v *string)

func init()
```

### A18. CRD GitCommitStatus (`gitcommitstatus_types.go`)

```go
// file: gitcommitstatus_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// GitCommitStatusSpec defines the desired state of GitCommitStatus
type GitCommitStatusSpec struct {
	// PromotionStrategyRef is a reference to the promotion strategy that this commit status applies to.
	// The controller will validate commits from ALL environments in the referenced PromotionStrategy
	// where this GitCommitStatus.Spec.Key matches an entry in either:
	//   - PromotionStrategy.Spec.ProposedCommitStatuses (applies to all environments), OR
	//   - Environment.ProposedCommitStatuses (applies to specific environment)
	// +required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Key is the unique identifier for this validation rule.
	// It is used as the commit status key and in status messages.
	// This key is matched against PromotionStrategy's proposedCommitStatuses or activeCommitStatuses
	// to determine which environments this validation applies to.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key"`

	// Description is a human-readable description of this validation that will be shown in the SCM provider
	// (GitHub, GitLab, etc.) as the commit status description.
	// If not specified, defaults to empty string.
	// +optional
	Description string `json:"description,omitempty"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`

	// Target specifies which commit SHA to validate with the expression.
	// - "active": Validates the currently active/deployed commit (default behavior)
	// - "proposed": Validates the proposed commit that will be promoted
	//
	// The validation result is always reported on the PROPOSED commit (for gating), but this field
	// controls which commit's data is used in the expression evaluation.
	//
	// Examples:
	//   target: "active" - "Don't promote if a revert commit is detected"
	//   target: "proposed" - "Don't promote unless new commit follows naming convention"
	//
	// +optional
	// +kubebuilder:default="active"
	// +kubebuilder:validation:Enum=active;proposed
	Target string `json:"target,omitempty"`

	// Expression is evaluated using the expr library (github.com/expr-lang/expr) against commit data
	// for environments in the referenced PromotionStrategy.
	// The expression must return a boolean value where true indicates the validation passed.
	//
	// The commit validated is determined by the Target field:
	// - "active" (default): Validates the ACTIVE (currently deployed) commit
	// - "proposed": Validates the PROPOSED commit (what will be promoted)
	//
	// The validation result is always reported on the PROPOSED commit to enable promotion gating.
	//
	// Use Cases by Mode:
	//   Active mode: State-based gating - validate current environment before allowing promotion
	//     - "Don't promote until active commit has required sign-offs"
	//     - "Verify current deployment meets compliance before next promotion"
	//     - "Ensure active commit is not a revert before promoting"
	//
	//   Proposed mode: Change-based gating - validate the incoming change itself
	//     - "Don't promote unless new commit follows naming convention"
	//     - "Ensure proposed commit has proper JIRA ticket reference"
	//     - "Require specific author for proposed changes"
	//
	//
	// Available variables in the expression context:
	//   - Commit.SHA (string): the commit SHA being validated (active or proposed based on Target)
	//   - Commit.Subject (string): the first line of the commit message
	//   - Commit.Body (string): the commit message body (everything after the subject line)
	//   - Commit.Author (string): commit author email address
	//   - Commit.Trailers (map[string][]string): git trailers parsed from commit message
	//
	// +required
	Expression string `json:"expression"`
}

// GitCommitStatusStatus defines the observed state of GitCommitStatus.
type GitCommitStatusStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the validation results for each environment where this validation applies.
	// Each entry corresponds to an environment from the PromotionStrategy where the Key matches
	// either global or environment-specific proposedCommitStatuses.
	//
	// The controller validates the commit specified by Target ("active" or "proposed")
	// but the CommitStatus is always reported on the PROPOSED commit for promotion gating.
	// Each environment entry tracks both the ProposedHydratedSha (where status is reported) and the
	// ActiveHydratedSha, with TargetedSha indicating which one was actually evaluated.
	// +listType=map
	// +listMapKey=branch
	// +optional
	Environments []GitCommitStatusEnvironmentStatus `json:"environments,omitempty"`

	// Conditions represent the latest available observations of the GitCommitStatus's state.
	// Standard condition types include "Ready" which aggregates the status of all environments.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GitCommitStatusEnvironmentStatus defines the observed validation status for a specific environment.
type GitCommitStatusEnvironmentStatus struct {
	// Branch is the environment branch name being validated.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// ProposedHydratedSha is the proposed hydrated commit SHA where the validation result is reported.
	// This comes from the PromotionStrategy's environment status.
	// The CommitStatus resource is created with this SHA, allowing the PromotionStrategy to gate
	// promotions based on the validation of the ACTIVE commit.
	// May be empty if the PromotionStrategy hasn't reconciled yet.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	ProposedHydratedSha string `json:"proposedHydratedSha"`

	// ActiveHydratedSha is the currently active (deployed) hydrated commit SHA that was validated.
	// This comes from the PromotionStrategy's environment status.
	// The expression is evaluated against THIS commit's data, not the proposed commit.
	// May be empty if the PromotionStrategy hasn't reconciled yet.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	ActiveHydratedSha string `json:"activeHydratedSha,omitempty"`

	// TargetedSha is the commit SHA that was actually validated by the expression.
	// This will match either ProposedHydratedSha or ActiveHydratedSha depending on
	// the Target setting ("proposed" or "active").
	// This field clarifies which commit's data was used in the expression evaluation.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	TargetedSha string `json:"targetedSha,omitempty"`

	// Phase represents the current validation state of the commit.
	// - "pending": validation has not completed, commit data is not yet available, or SHAs are empty
	// - "success": expression evaluated to true, validation passed
	// - "failure": expression evaluated to false, validation failed, or expression compilation failed
	// +kubebuilder:validation:Enum=pending;success;failure
	// +required
	Phase string `json:"phase"`

	// ExpressionResult contains the boolean result of the expression evaluation.
	// Only set when the expression successfully evaluates to a boolean.
	// nil indicates the expression has not yet been evaluated, failed to compile, or failed to evaluate.
	// +optional
	ExpressionResult *bool `json:"expressionResult,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#gitcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=`.spec.key`
// +kubebuilder:printcolumn:name="PromotionStrategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Validates",type=string,JSONPath=`.spec.target`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`

// GitCommitStatus is the Schema for the gitcommitstatuses API.
//
// It validates commits from PromotionStrategy environments using configurable expressions
// and creates CommitStatus resources with the validation results.
//
// Use the Target field to control which commit is validated:
// - "active" (default): Validates the currently deployed commit
// - "proposed": Validates the incoming commit
//
// The validation result is always reported on the PROPOSED commit to enable promotion gating,
// regardless of which commit was validated.
//
// Workflow:
//  1. Controller reads PromotionStrategy to get ProposedHydratedSha and ActiveHydratedSha
//  2. Controller selects SHA to validate based on Target field
//  3. Controller fetches commit data (subject, body, author, trailers) for selected SHA
//  4. Controller evaluates expression against selected commit data
//  5. Controller creates/updates CommitStatus with result attached to PROPOSED SHA
//  6. PromotionStrategy checks CommitStatus on PROPOSED SHA before allowing promotion
//
// Common use cases:
//   - "Ensure active commit is not a revert before promoting"
type GitCommitStatus struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of GitCommitStatus
	// +required
	Spec GitCommitStatusSpec `json:"spec"`

	// status defines the observed state of GitCommitStatus
	// +optional
	Status GitCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GitCommitStatusList contains a list of GitCommitStatus
type GitCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GitCommitStatus `json:"items"`
}

// GetConditions returns the conditions of the GitCommitStatus.
func (g *GitCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (g *GitCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (g *GitCommitStatus) SetStatusInstanceID(v *string)

func init()
```

### A19. CRD WebRequestCommitStatus (`webrequestcommitstatus_types.go`)

```go
// file: webrequestcommitstatus_types.go
package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ContextMode represents the request-scope mode for WebRequestCommitStatus.
// +k8s:enum
type ContextMode string

const (
	// ContextEnvironments is the default: one HTTP request per environment; each environment has its own phase.
	ContextEnvironments ContextMode = "environments"
	// ContextPromotionStrategy means at most one HTTP request per WebRequestCommitStatus; phase(s) are applied to all environments' CommitStatuses.
	ContextPromotionStrategy ContextMode = "promotionstrategy"
)

// WebRequestCommitStatusSpec defines the desired state of WebRequestCommitStatus.
//
// Documentation map: template variables and Sprig rules — HTTPRequestSpec; context (environments vs promotionstrategy) — ModeSpec;
// success expression after HTTP response — WhenWithOutputSpec; trigger when/output expressions — WhenWithOutputSpec; persisted trigger/response/success maps — WebRequestCommitStatusEnvironmentStatus.
type WebRequestCommitStatusSpec struct {
	// PromotionStrategyRef references the PromotionStrategy this applies to.
	// The controller will check commits from ALL environments in the referenced PromotionStrategy
	// where this WebRequestCommitStatus.Spec.Key matches an entry in either:
	//   - PromotionStrategy.Spec.ProposedCommitStatuses (applies to all environments), OR
	//   - PromotionStrategy.Spec.ActiveCommitStatuses (applies to all environments), OR
	//   - Environment.ProposedCommitStatuses (applies to specific environment), OR
	//   - Environment.ActiveCommitStatuses (applies to specific environment)
	// +required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Key is the unique identifier for this validation rule.
	// It is used as the commit status key and in status messages.
	// This key is matched against PromotionStrategy's proposedCommitStatuses or activeCommitStatuses
	// to determine which environments this validation applies to.
	// Must be lowercase alphanumeric with hyphens, 1–63 characters (pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key"`

	// DescriptionTemplate is the human-readable commit status description in the SCM provider (GitHub, GitLab, etc.).
	// Uses Go templates; variable list and Sprig rules match HTTPRequestSpec (spec.httpRequest). Rendered with the latest
	// data after the most recent HTTP request and trigger evaluation (unlike spec.httpRequest URL/body/headers, which use pre-request data — see HTTPRequestSpec).
	// How spec.mode.context restricts template data: see ModeSpec.
	//
	// Additional template variables (not in HTTPRequestSpec):
	//   - {{ index .TriggerVariables "key" }}: result of trigger.when.variables.expression this reconcile (nil if not configured)
	//   - {{ index .SuccessVariables "key" }}: result of success.when.variables.expression this reconcile (nil if not configured)
	//
	// In polling mode with reportOn: proposed, a reconcile for a SHA that already succeeded skips the HTTP request and
	// evaluates success.when.variables.expression with Response nil. Guard reads of Response with Response != nil and
	// fall back to SuccessOutput, so .SuccessVariables keeps the values from the request. A fixed fallback value replaces
	// them, and an expression that fails without a Response leaves .SuccessVariables unset.
	//
	// Examples: "External approval for {{ .Branch }}", "{{ .Phase }} - waiting for external approval".
	//
	// If not specified, defaults to empty string.
	// +optional
	DescriptionTemplate string `json:"descriptionTemplate,omitempty"`

	// UrlTemplate is the commit status target URL in the SCM provider. Same Go templates, variables (including .TriggerVariables and .SuccessVariables), timing, and context rules as DescriptionTemplate.
	// Typical uses: approval UI, dashboard, API, or runbook links.
	// To include the reported SHA, walk PromotionStrategy.Status.Environments by Branch:
	//   "https://approvals.example.com/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
	// For branch-only links: "https://dashboard.example.com/{{ .Branch }}/status".
	//
	// If not specified, defaults to empty string (no URL shown).
	// +optional
	UrlTemplate string `json:"urlTemplate,omitempty"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`

	// ReportOn specifies which commit SHA to report the CommitStatus on.
	// - "proposed": Reports on the proposed hydrated commit SHA (default)
	// - "active": Reports on the active hydrated commit SHA
	//
	// When "proposed": Polls until success, then stops polling for that SHA.
	// Use "proposed" for checks that need to run just once before a change is promoted, like an approval step.
	//
	// When "active": Polls forever, even after success (active state can change).
	// Use "active" for checks that monitor the change after it's released, for example a metrics monitoring service.
	//
	// +optional
	// +kubebuilder:default="proposed"
	// +kubebuilder:validation:Enum=proposed;active
	ReportOn string `json:"reportOn,omitempty"`

	// HTTPRequest configures the outbound HTTP call. See HTTPRequestSpec.
	// +required
	HTTPRequest HTTPRequestSpec `json:"httpRequest"`

	// Success defines when the commit status phase is success. Evaluated every reconcile. See SuccessSpec.
	// +required
	Success SuccessSpec `json:"success"`

	// Mode selects polling vs trigger and request scope (context). See ModeSpec.
	// +required
	Mode ModeSpec `json:"mode"`
}

// ModeSpec defines how the WebRequestCommitStatus controller issues HTTP requests.
//
// Exactly one of Polling or Trigger must be set.
//
// Context (the context field below) controls request fan-out and what data is available in templates and trigger expressions:
//
//   - "environments" (default): one HTTP request per environment; each environment has its own phase and status; success.when.expression is evaluated per response and returns the phase for that one environment — see SuccessSpec for the boolean and object return shapes.
//
//   - "promotionstrategy": at most one HTTP request per WebRequestCommitStatus resource; CommitStatuses remain one per environment on each environment's reportOn SHA. success.when.expression runs once on that shared response — see SuccessSpec for boolean vs per-branch object return shapes.
//
// When context is "promotionstrategy", Branch is empty for the shared HTTP request and trigger expressions. Use PromotionStrategy (e.g. status environments) for branch-specific values. For description and url templates, {{ .Branch }} and {{ .Phase }} are set per environment when rendering that environment's CommitStatus.
//
// +kubebuilder:validation:ExactlyOneOf=polling;trigger
type ModeSpec struct {
	// Polling enables interval-based polling mode.
	// The controller will poll the HTTP endpoint at the specified interval.
	// +optional
	Polling *PollingModeSpec `json:"polling,omitempty"`

	// Trigger enables expression-based triggering mode.
	// The controller will evaluate the expression to determine when to make HTTP requests.
	// +optional
	Trigger *TriggerModeSpec `json:"trigger,omitempty"`

	// Context is "environments" (default) or "promotionstrategy". See the ModeSpec type documentation for behavior, template limits, and success expression rules.
	// +optional
	// +kubebuilder:default=environments
	Context ContextMode `json:"context,omitempty"`
}

// PollingModeSpec defines interval-based polling configuration.
type PollingModeSpec struct {
	// Interval controls how often to retry the HTTP request while in pending state.
	// When reportOn is "proposed": stops polling after success for a given SHA.
	// When reportOn is "active": always polls at this interval.
	// +optional
	// +kubebuilder:default="1m"
	Interval metav1.Duration `json:"interval,omitempty"`
}

// SuccessSpec defines the phase reported on the CommitStatus.
//
// When.Expression is evaluated every reconcile (whether or not an HTTP request was made). Its variables are
// documented on WhenWithOutputSpec.Expression, plus Response (nil when no request was made this reconcile).
// The accepted return values depend on spec.mode.context:
//
//   - "environments" (default): a boolean (true → success, false → pending), or an object { phase } where phase
//     is "success", "pending", or "failure". An omitted or empty phase means "pending". Each evaluation is
//     already scoped to one environment, so the per-branch keys below are rejected in this context.
//
//   - "promotionstrategy": a boolean (all applicable environments get success or pending), or an object
//     { defaultPhase?, environments? } where environments is a list of { branch, phase }. Branches not listed
//     (or all of them, when environments is omitted or empty) get defaultPhase, which is "pending" when omitted.
//
// Any other return type, or an unrecognized phase string, fails the reconcile.
//
// Examples:
//
//	# environments context: fail fast on a 5xx instead of waiting for a timeout
//	- "Response == nil ? Phase == 'success' : (Response.StatusCode >= 500 ? {phase: 'failure'} : Response.StatusCode == 200)"
//
//	# promotionstrategy context: map a batch payload to per-branch phases
//	- "{ defaultPhase: 'pending', environments: map(Response.Body.results, {{branch: .env, phase: .state}}) }"
type SuccessSpec struct {
	// When is evaluated every reconcile. See SuccessSpec for return values and WhenWithOutputSpec.Expression for variables.
	// +required
	When WhenWithOutputSpec `json:"when"`
}

// OutputSpec holds an expression that returns a map/object to persist (e.g. TriggerOutput or ResponseOutput).
type OutputSpec struct {
	// Expression is an expr expression that must return a map/object.
	// +required
	Expression string `json:"expression"`
}

// TriggerModeSpec defines expression-based trigger configuration.
//
// Delivery semantics: the controller dedupes HTTP requests by comparing fresh state
// against state it persisted in WebRequestCommitStatus.status on the PREVIOUS reconcile
// (TriggerOutput, ResponseOutput, SuccessOutput, LastRequest.Time, LastSuccessfulShas).
// That state is written via Server-Side Apply at the END of a reconcile and read from
// the controller's informer cache at the START of the next reconcile. Under cache-
// propagation lag, controller restarts, or status-write retries, a reconcile may not
// see the most recently persisted state and may re-fire the HTTP request even though
// the trigger would otherwise have been false.
//
// Treat WebRequestCommitStatus as AT-LEAST-ONCE HTTP delivery, not exactly-once. Make
// external endpoints idempotent for the same (branch, sha) input. Don't use trigger
// output to count attempts authoritatively (counters built on TriggerOutput are
// eventually-consistent and may briefly observe a stale older value under cache lag).
type TriggerModeSpec struct {
	// RequeueDuration specifies how long to wait before requeuing to re-evaluate the trigger expression.
	// +optional
	// +kubebuilder:default="1m"
	RequeueDuration metav1.Duration `json:"requeueDuration,omitempty"`

	// When configures the boolean guard and optional output expression that control whether the HTTP request is made.
	// +required
	When WhenWithOutputSpec `json:"when"`

	// Response optionally configures an expression that extracts data from the HTTP response into ResponseOutput.
	// +optional
	Response *ResponseOutputSpec `json:"response,omitempty"`
}

// WhenWithOutputSpec holds a when condition (boolean expression) and optional output (map expression).
type WhenWithOutputSpec struct {
	// Variables optionally holds an expression that runs before Expression and Output.Expression.
	// It receives the same variables as Expression (see Expression documentation below) and must return a map/object.
	// The result is injected as top-level binding Variables (map) for Expression and Output.Expression only — use Variables.<key> in those expressions.
	// The Variables binding is not set when spec.variables is omitted. It is not available to response.output.expression.
	// The result is also available in Go templates for DescriptionTemplate and UrlTemplate:
	//   - trigger.when.variables result → {{ index .TriggerVariables "key" }}
	//   - success.when.variables result → {{ index .SuccessVariables "key" }}
	//
	// +optional
	Variables *OutputSpec `json:"variables,omitempty"`

	// Expression is a boolean expr expression that decides whether the HTTP request should be made.
	// It is evaluated BEFORE each potential HTTP request. When it returns true the request is made;
	// when false the controller keeps the previous phase and skips the request.
	//
	// Available variables:
	//   - Branch (string): the environment branch currently being processed (empty for the shared HTTP request in promotionstrategy context)
	//   - Phase (string): previous reconcile's phase — per-environment in environments context; aggregate of all branches in promotionstrategy context (success only if all succeeded, failure if any failed, pending otherwise)
	//   - PromotionStrategy (PromotionStrategy): the full PromotionStrategy spec and status
	//   - WebRequestCommitStatus (WebRequestCommitStatus): the full WebRequestCommitStatus spec and status (snapshot from the previous reconcile)
	//   - TriggerOutput (map[string]any): custom data from the previous when.output.expression evaluation
	//   - ResponseOutput (map[string]any): response data from the previous HTTP request (if any)
	//   - SuccessOutput (map[string]any): custom data from the previous success.when.output.expression evaluation
	//   - NamespaceMetadata (object): labels and annotations of the WebRequestCommitStatus's namespace (NamespaceMetadata.Labels, NamespaceMetadata.Annotations)
	//   - Variables (map[string]any): when spec.variables is set, the map returned by variables.expression this reconcile; omitted otherwise
	//
	// Note: PromotionStrategy.Status.Environments is an ordered array representing the promotion sequence.
	// Use Branch + filter/find to look up environment-specific data:
	//   find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha
	//
	// Examples:
	//   # Always trigger (equivalent to polling mode)
	//   - "true"
	//
	//   # Only trigger when SHA changes from what we last tracked
	//   - "find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput['lastCheckedSha'] ?? '')"
	//
	//   # Only trigger when a particular commit status is success (e.g. argocd-health)
	//   - "let env = find(PromotionStrategy.Status.Environments, {.Branch == Branch}); any(env.Proposed.CommitStatuses, {.Key == 'argocd-health' && .Phase == 'success'})"
	//
	//   # Only retry if the previous response indicated we should
	//   - "ResponseOutput == nil || ResponseOutput.status == 'retry'"
	//
	// +required
	Expression string `json:"expression"`

	// Output optionally holds an expression that produces a map of data to persist across reconcile cycles.
	// The expression runs on every reconcile (whether or not the HTTP request is made). Its result is stored in
	// status (per-environment under environments[].triggerOutput, or under promotionStrategyContext.triggerOutput when context is promotionstrategy)
	// and is available in the next reconcile as TriggerOutput in when.expression, when.output.expression, and in templates.
	// Use it to track state such as attempt counts, last-seen SHAs, or timestamps.
	//
	// Delivery semantics caveat: persisted output is read from the controller's informer cache at the start of the next
	// reconcile. Under cache-propagation lag, controller restarts, or status-write retries, the next reconcile may not
	// see the most recently persisted output and may re-fire the HTTP request. Treat this as AT-LEAST-ONCE delivery —
	// counters built on TriggerOutput are eventually-consistent (a stale read can cause a duplicate increment), so use
	// them for backoff hints, not for hard "fail after N attempts" gates.
	//
	// Variables are the same as for Expression (see above). The expression must return a map/object; every key is stored in TriggerOutput.
	//
	// Examples:
	//   # Track SHA to detect changes (idempotent: replays produce the same trackedSha for the same input)
	//   - "{ trackedSha: find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha }"
	//
	//   # Increment attempt counter (eventually-consistent; may briefly under-count under cache lag)
	//   - "{ attemptCount: (TriggerOutput[\"attemptCount\"] ?? 0) + 1 }"
	//
	// +optional
	Output *OutputSpec `json:"output,omitempty"`
}

// ResponseOutputSpec holds the expression that extracts data from the HTTP response into ResponseOutput.
type ResponseOutputSpec struct {
	// Output is evaluated after the HTTP request completes (any status). Response variables are the same as for spec.success.when.expression — see WhenWithOutputSpec.Expression.
	// The result is stored in status (environments[].responseOutput or promotionStrategyContext.responseOutput) and exposed on the next reconcile as ResponseOutput in trigger expressions and templates.
	// Must return a map/object.
	// +required
	Output OutputSpec `json:"output"`
}

// HTTPRequestSpec defines the HTTP request configuration.
//
// URLTemplate, HeaderTemplates, and BodyTemplate support Go templates. Sprig functions are available except env, expandenv, and getHostByName; urlQueryEscape is also available.
// These fields are rendered with previous-attempt data: they are evaluated before the current HTTP request is made,
// so they never contain the response from the request being built. Use TriggerOutput/ResponseOutput for state from
// the previous run (trigger mode only).
//
// Template variables:
//   - {{ .Branch }}: the environment branch currently being processed (empty for shared HTTP request in promotionstrategy context)
//   - {{ .Phase }}: phase from previous reconcile (success/pending/failure, defaults to pending); in promotionstrategy context, aggregate of all branches
//   - {{ .PromotionStrategy }}: full PromotionStrategy object (use with Branch to look up per-environment data)
//   - {{ .WebRequestCommitStatus }}: full WebRequestCommitStatus spec and status (snapshot from previous reconcile)
//   - {{ .NamespaceMetadata.Labels }}: map of labels from the namespace
//   - {{ .NamespaceMetadata.Annotations }}: map of annotations from the namespace
//   - {{ index .TriggerOutput "key" }}, {{ index .ResponseOutput "key" }}: (trigger mode only) from previous reconcile
//   - {{ index .SuccessOutput "key" }}: custom data from the previous success.when.output.expression evaluation
//   - {{ index .TriggerVariables "key" }}: (trigger mode only) result of trigger.when.variables.expression for this reconcile
//   - {{ index .HTTPRequestVariables "key" }}: result of httpRequest.httpRequestVariables.expression for this reconcile (nil when not configured)
//
// Example: "https://api.example.com/validate/{{ range .PromotionStrategy.Status.Environments }}{{ if eq .Branch $.Branch }}{{ .Proposed.Hydrated.Sha }}{{ end }}{{ end }}"
//
// Exactly one of Method or MethodTemplate must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.method) && self.method.size() > 0) != (has(self.methodTemplate) && self.methodTemplate.size() > 0)",message="exactly one of method or methodTemplate must be set"
type HTTPRequestSpec struct {
	// URLTemplate is the HTTP endpoint to request.
	// Supports Go templates (see HTTPRequestSpec for available variables).
	// +required
	URLTemplate string `json:"urlTemplate"`

	// Method is the static HTTP method to use. Mutually exclusive with MethodTemplate.
	//
	// Deprecated: Use MethodTemplate instead. A literal value such as `methodTemplate: GET` behaves
	// identically to `method: GET` and avoids needing two separate fields. Existing resources that
	// set Method continue to work, but new resources should set MethodTemplate. Method may be
	// removed in a future release.
	// +optional
	// +kubebuilder:validation:Enum=GET;POST;PUT;PATCH;DELETE
	Method string `json:"method,omitempty"`

	// MethodTemplate is the HTTP method, rendered as a Go template with the same variables and
	// Sprig functions as URLTemplate/BodyTemplate/HeaderTemplates. The rendered string is trimmed
	// of surrounding whitespace and uppercased; the final value must be one of GET/POST/PUT/PATCH/DELETE
	// or the reconcile returns an error. A literal value such as `methodTemplate: GET` works
	// identically to a static method; use templating when the method must vary by reconcile
	// state (e.g. issuing a search GET on one reconcile and a close POST on the next).
	// Mutually exclusive with Method (deprecated).
	// +optional
	MethodTemplate string `json:"methodTemplate,omitempty"`

	// HeaderTemplates are additional HTTP headers to include in the request.
	// The map key is the header name and the value is the header value (supports Go templates).
	// See HTTPRequestSpec for available template variables.
	// +optional
	HeaderTemplates map[string]string `json:"headerTemplates,omitempty"`

	// BodyTemplate is the request body to send.
	// Supports Go templates (see HTTPRequestSpec for available variables).
	// +optional
	BodyTemplate string `json:"bodyTemplate,omitempty"`

	// HTTPRequestVariables optionally holds an expr expression that produces a free-form map of
	// variables made available to URLTemplate, MethodTemplate, HeaderTemplates, and BodyTemplate
	// as {{ index .HTTPRequestVariables "key" }}.
	// Evaluated before the HTTP request (same timing as the templates above). Available in both
	// polling and trigger modes. See HTTPRequestVariablesSpec for details.
	// +optional
	HTTPRequestVariables *HTTPRequestVariablesSpec `json:"httpRequestVariables,omitempty"`

	// Timeout is the maximum time to wait for the HTTP request to complete.
	// +optional
	// +kubebuilder:default="30s"
	Timeout metav1.Duration `json:"timeout,omitempty"`

	// Authentication specifies authentication configuration for the HTTP request.
	//
	// Supports multiple authentication methods:
	// - Basic Auth: HTTP Basic Authentication with username/password
	// - Bearer Token: Bearer token authentication (e.g., API keys, JWTs)
	// - OAuth2: OAuth2 client credentials flow for obtaining access tokens
	// - TLS: Mutual TLS (mTLS) with client certificates
	// - SCM: Reuses credentials from the ScmProvider referenced by the PromotionStrategy (no extra secret needed)
	//
	// For Basic, Bearer, OAuth2, and TLS, credentials must be stored in Kubernetes secrets and referenced via secretRef fields.
	// For SCM, credentials are obtained automatically from the SCM provider; just set scm: {}.
	//
	// Examples:
	//   # Basic Auth
	//   authentication:
	//     basic:
	//       secretRef:
	//         name: my-creds
	//
	//   # Bearer Token
	//   authentication:
	//     bearer:
	//       secretRef:
	//         name: api-token
	//
	//   # OAuth2 Client Credentials
	//   authentication:
	//     oauth2:
	//       tokenURL: "https://auth.example.com/oauth/token"
	//       secretRef:
	//         name: oauth-creds
	//
	//   # TLS Client Certificate
	//   authentication:
	//     tls:
	//       secretRef:
	//         name: my-tls-cert
	//
	//   # SCM Provider Credentials
	//   authentication:
	//     scm: {}
	//
	// +optional
	Authentication *HTTPAuthentication `json:"authentication,omitempty"`
}

// HTTPRequestVariablesSpec holds an expr expression that computes a free-form map of variables
// made available to all httpRequest templates as .HTTPRequestVariables.
//
// The expression is evaluated before the HTTP request is made — the same timing as the templates
// above — so it shares their variable set (see HTTPRequestSpec for the full list). It is available
// in both polling and trigger modes, unlike TriggerVariables which require trigger mode.
//
// The expression must return a map/object. Every key is then accessible in templates via
// {{ index .HTTPRequestVariables "key" }}.
//
// The built-in expr function urlValuesEncode(map) URL-encodes a map of query-parameter key/value
// pairs and returns a percent-encoded key=value&… string suitable for appending to a URL.
type HTTPRequestVariablesSpec struct {
	// Expression is an expr expression that must return a map/object.
	// The result is exposed to all httpRequest Go templates as .HTTPRequestVariables.
	// Available variables match those documented on HTTPRequestSpec.
	// +required
	Expression string `json:"expression"`
}

// WebRequestCommitStatusStatus defines the observed state of WebRequestCommitStatus.
type WebRequestCommitStatusStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the status of each environment when context is "environments".
	// When context is "promotionstrategy", this slice is empty and PromotionStrategyContext is used instead.
	// +listType=map
	// +listMapKey=branch
	// +optional
	Environments []WebRequestCommitStatusEnvironmentStatus `json:"environments,omitempty"`

	// PromotionStrategyContext holds the result of the one HTTP run when context is "promotionstrategy".
	// At most one request is made per WebRequestCommitStatus; phase(s) are reported on each environment's CommitStatus.
	// +optional
	PromotionStrategyContext *WebRequestCommitStatusPromotionStrategyContextStatus `json:"promotionStrategyContext,omitempty"`

	// Conditions represent the latest available observations of an object's state
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// WebRequestCommitStatusPhasePerBranchItem is one branch's resolved phase in promotionstrategy context status.
type WebRequestCommitStatusPhasePerBranchItem struct {
	// Branch is the environment branch name (merge key for phasePerBranch list).
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
	// Phase is "pending", "success", or "failure".
	// +required
	// +kubebuilder:validation:Enum=pending;success;failure
	Phase CommitStatusPhase `json:"phase"`
}

// WebRequestCommitStatusLastSuccessfulShaItem records the last successful SHA for one branch in promotionstrategy context status.
type WebRequestCommitStatusLastSuccessfulShaItem struct {
	// Branch is the environment branch name (merge key for lastSuccessfulShas list).
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`
	// LastSuccessfulSha is the SHA that last achieved success for this branch.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})?$`
	LastSuccessfulSha string `json:"lastSuccessfulSha,omitempty"`
}

// WebRequestCommitStatusPromotionStrategyContextStatus holds the observed state for context=promotionstrategy (at most one request per WebRequestCommitStatus).
type WebRequestCommitStatusPromotionStrategyContextStatus struct {
	// PhasePerBranch holds the resolved phase for each applicable branch.
	// Every applicable branch is always present after reconciliation.
	// +listType=map
	// +listMapKey=branch
	// +optional
	PhasePerBranch []WebRequestCommitStatusPhasePerBranchItem `json:"phasePerBranch,omitempty"`

	// LastRequest captures metadata about the most recent HTTP request for this PromotionStrategy context.
	// Populated on the first request; values carry forward on reconciles that skip the request.
	// +optional
	LastRequest WebRequestCommitStatusLastRequest `json:"lastRequest,omitempty"`

	// TriggerOutput: same semantics as WebRequestCommitStatusEnvironmentStatus.TriggerOutput, one shared map for context=promotionstrategy.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	TriggerOutput *apiextensionsv1.JSON `json:"triggerOutput,omitempty"`

	// ResponseOutput: same semantics as WebRequestCommitStatusEnvironmentStatus.ResponseOutput, one shared map for context=promotionstrategy.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	ResponseOutput *apiextensionsv1.JSON `json:"responseOutput,omitempty"`

	// SuccessOutput: same semantics as WebRequestCommitStatusEnvironmentStatus.SuccessOutput, one shared map for context=promotionstrategy.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	SuccessOutput *apiextensionsv1.JSON `json:"successOutput,omitempty"`

	// LastSuccessfulShas tracks the last SHA that achieved success for each branch.
	// Used with reportOn "proposed" + polling to skip HTTP requests when all environments
	// have already succeeded for their current SHAs.
	// +listType=map
	// +listMapKey=branch
	// +optional
	LastSuccessfulShas []WebRequestCommitStatusLastSuccessfulShaItem `json:"lastSuccessfulShas,omitempty"`
}

// WebRequestCommitStatusLastRequest captures metadata about the most recent HTTP request made
// by the controller for this environment or PromotionStrategy context.
// It is populated the first time an HTTP request is sent and its values carry forward on every
// reconcile that skips the request (polling interval not elapsed, trigger expression false, or
// already-successful SHA fast path). All fields are empty until the first request is made.
type WebRequestCommitStatusLastRequest struct {
	// Method is the resolved HTTP method (rendered from spec.httpRequest.methodTemplate or copied from spec.httpRequest.method).
	// +optional
	Method string `json:"method,omitempty"`

	// URL is the fully rendered HTTP request URL from spec.httpRequest.urlTemplate
	// for the last HTTP request attempt (empty when no request has been made yet).
	// It carries forward the previous value when a reconcile skips the HTTP request
	// (polling interval, trigger false, or already-successful SHA fast path).
	// +optional
	URL string `json:"url,omitempty"`

	// Time is when the last HTTP request was made.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`

	// ResponseStatusCode is the HTTP status code from the last request.
	// +optional
	ResponseStatusCode *int `json:"responseStatusCode,omitempty"`
}

// WebRequestCommitStatusEnvironmentStatus defines the observed status for a specific environment.
//
// TriggerOutput, ResponseOutput, and SuccessOutput hold JSON maps written by their respective output expressions.
// They are surfaced on the next reconcile as TriggerOutput, ResponseOutput, and SuccessOutput in expr and templates (see WhenWithOutputSpec and HTTPRequestSpec).
type WebRequestCommitStatusEnvironmentStatus struct {
	// Branch is the name of the branch/environment.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// ReportedSha is the commit SHA being reported on for this environment.
	// This is determined by the reportOn field (proposed or active).
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})?$`
	ReportedSha string `json:"reportedSha,omitempty"`

	// LastSuccessfulSha is the last commit SHA that achieved success status for this environment.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})?$`
	LastSuccessfulSha string `json:"lastSuccessfulSha,omitempty"`

	// Phase represents the current phase of the validation.
	// A boolean success expression yields only "pending" or "success"; "failure" requires the { phase } object
	// return form documented on SuccessSpec.
	// +kubebuilder:validation:Enum=pending;success;failure
	// +required
	Phase CommitStatusPhase `json:"phase"`

	// LastRequest captures metadata about the most recent HTTP request for this environment.
	// Populated on the first request; values carry forward on reconciles that skip the request.
	// +optional
	LastRequest WebRequestCommitStatusLastRequest `json:"lastRequest,omitempty"`

	// TriggerOutput is the map from spec.mode.trigger.when.output.expression (arbitrary JSON keys).
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	TriggerOutput *apiextensionsv1.JSON `json:"triggerOutput,omitempty"`

	// ResponseOutput is the map from spec.mode.trigger.response.output.expression when spec.mode.trigger.response is set; otherwise nil.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	ResponseOutput *apiextensionsv1.JSON `json:"responseOutput,omitempty"`

	// SuccessOutput is the map from spec.success.when.output.expression (arbitrary JSON keys).
	// Evaluated every reconcile (whether or not an HTTP request was made). The result is stored here and
	// exposed on the next reconcile as SuccessOutput in trigger/success expressions and templates.
	// +optional
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	SuccessOutput *apiextensionsv1.JSON `json:"successOutput,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#webrequestcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// WebRequestCommitStatus is the Schema for the webrequestcommitstatuses API
// +kubebuilder:printcolumn:name="Key",type=string,JSONPath=`.spec.key`
// +kubebuilder:printcolumn:name="PromotionStrategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="ReportOn",type=string,JSONPath=`.spec.reportOn`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type WebRequestCommitStatus struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of WebRequestCommitStatus
	// +required
	Spec WebRequestCommitStatusSpec `json:"spec"`

	// status defines the observed state of WebRequestCommitStatus
	// +optional
	Status WebRequestCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// WebRequestCommitStatusList contains a list of WebRequestCommitStatus
type WebRequestCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []WebRequestCommitStatus `json:"items"`
}

// GetConditions returns the conditions of the WebRequestCommitStatus.
func (wrcs *WebRequestCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (wrcs *WebRequestCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (wrcs *WebRequestCommitStatus) SetStatusInstanceID(v *string)

func init()
```

### A20. CRD DependentsSuccessfulCommitStatus (`dependentssuccessfulcommitstatus_types.go`)

```go
// file: dependentssuccessfulcommitstatus_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// DependentsSuccessfulCommitStatusSpec defines the desired state of DependentsSuccessfulCommitStatus.
type DependentsSuccessfulCommitStatusSpec struct {
	// PromotionStrategyRef is a reference to the promotion strategy that this dependents successful commit status
	// applies to. The controller watches this PromotionStrategy and, for each environment, reports whether the
	// environment's dependent environments (as declared on the PromotionStrategy) are promoted and successful.
	// +required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Key is the commit status key this controller writes on each environment's proposed hydrated SHA.
	// The PromotionStrategy controller injects this key onto every ChangeTransferPolicy's proposedCommitStatuses.
	// Must be lowercase alphanumeric with hyphens, 1–63 characters (pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key"`

	// URL generates the URL to use on the per-environment CommitStatus (SCM details link), for
	// example a link into the Promoter UI that highlights this environment's dependsOn upstreams.
	// Optional; when empty, no URL is set on the child CommitStatus. The template receives
	// .Environment, .DependentsSuccessfulCommitStatus, .PromotionStrategy, .DependsOn, and .DependsOnQuery
	// (see controller docs).
	// +kubebuilder:validation:Optional
	URL URLConfig `json:"url,omitempty"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`
}

// DependentEnvironment declares one environment branch and the other branches it depends on.
// +kubebuilder:validation:XValidation:rule="!has(self.dependsOn) || self.dependsOn.all(d, d != self.branch)",message="branch cannot depend on itself"
type DependentEnvironment struct {
	// Branch is the name of the active branch for the environment. It must match a branch declared
	// in the referenced PromotionStrategy's environments.
	// Must not start with '-', contain ':', or contain '..'.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`

	// DependsOn is the list of dependent environment branches this environment waits on. The environment is
	// only eligible for promotion once every branch listed here is promoted and successful. An empty or
	// omitted list makes this environment a root.
	// Each item must not start with '-', contain ':', or contain '..'.
	// +optional
	// +listType:=set
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=100
	// +kubebuilder:validation:items:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:items:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	DependsOn []string `json:"dependsOn,omitempty"`
}

// DependentsSuccessfulCommitStatusUpstreamStatus reports whether a transitive upstream branch
// is satisfied for this environment's promotion target.
type DependentsSuccessfulCommitStatusUpstreamStatus struct {
	// Branch is the upstream environment branch name.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// Satisfied is true when the upstream has promoted and is healthy for this environment's target dry SHA.
	// +required
	Satisfied bool `json:"satisfied"`

	// Reason explains why the upstream is not satisfied. Omitted when satisfied is true.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// DependentsSuccessfulCommitStatusEnvironmentStatus defines observed state for one environment branch.
type DependentsSuccessfulCommitStatusEnvironmentStatus struct {
	// Branch is the environment branch name.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// Gate report fields (phase, description, url, reportedSha) mirror the child CommitStatus spec.
	// When there is no in-flight proposed change, the controller copies the last child CommitStatus
	// report instead of re-evaluating the gate.
	GateEnvironmentCommitStatus `json:",inline"`

	// ActiveCommitStatuses is a verbatim copy of the PromotionStrategy environment's active commit statuses.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	// +listType=map
	// +listMapKey=key
	ActiveCommitStatuses []ChangeRequestPolicyCommitStatusPhase `json:"activeCommitStatuses,omitempty"`

	// Upstreams lists all transitive ancestor branches and whether each is satisfied for this environment's promotion target.
	// +optional
	// +listType=atomic
	Upstreams []DependentsSuccessfulCommitStatusUpstreamStatus `json:"upstreams,omitempty"`
}

// DependentsSuccessfulCommitStatusStatus defines the observed state of DependentsSuccessfulCommitStatus.
type DependentsSuccessfulCommitStatusStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions represent the latest available observations of an object's state
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`

	// Environments reports observed gate and upstream state per dependency-graph branch.
	// +optional
	// +kubebuilder:validation:MaxItems=500
	// +listType=map
	// +listMapKey=branch
	Environments []DependentsSuccessfulCommitStatusEnvironmentStatus `json:"environments,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#dependentssuccessfulcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// DependentsSuccessfulCommitStatus is the Schema for the dependentssuccessfulcommitstatuses API
type DependentsSuccessfulCommitStatus struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of DependentsSuccessfulCommitStatus
	// +required
	Spec DependentsSuccessfulCommitStatusSpec `json:"spec"`

	// status defines the observed state of DependentsSuccessfulCommitStatus
	// +optional
	Status DependentsSuccessfulCommitStatusStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DependentsSuccessfulCommitStatusList contains a list of DependentsSuccessfulCommitStatus
type DependentsSuccessfulCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DependentsSuccessfulCommitStatus `json:"items"`
}

// GetConditions returns the conditions of the DependentsSuccessfulCommitStatus.
func (d *DependentsSuccessfulCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (d *DependentsSuccessfulCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (d *DependentsSuccessfulCommitStatus) SetStatusInstanceID(v *string)

func init()
```

### A21. CRD ScheduledCommitStatus (`scheduledcommitstatus_types.go`)

```go
// file: scheduledcommitstatus_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ScheduledCommitStatusSpec defines the desired state of ScheduledCommitStatus.
// +kubebuilder:validation:XValidation:rule="self.environments.all(e, size(e.allow) > 0 || size(e.exclude) > 0 || size(self.allow) > 0 || size(self.exclude) > 0)",message="each environment must have at least one allow or exclude window, either per-environment or global"
type ScheduledCommitStatusSpec struct {
	// PromotionStrategyRef is a reference to the promotion strategy that this scheduled commit status applies to.
	// +required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Key is the gate name referenced in the PromotionStrategy's proposedCommitStatuses.
	// Must be lowercase alphanumeric with hyphens, 1–63 characters (pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$).
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
	Key string `json:"key"`

	// PublishTo is copied to spec.publishTo on each CommitStatus this controller creates.
	// - "scm": the CommitStatus controller posts them to the SCM provider
	// The default is ["scm"]. An empty list keeps them in Kubernetes and does not post them to the SCM.
	// Omitting the field uses the default. Promotion gates use the phase in every case.
	// +optional
	// +kubebuilder:default={scm}
	// +listType=set
	// +kubebuilder:validation:items:Enum=scm
	PublishTo *[]CommitStatusPublishTo `json:"publishTo,omitempty"`

	// Timezone is the default IANA timezone name used for evaluating cron expressions across all windows.
	// Individual windows may override this with their own timezone field.
	// Defaults to UTC.
	// +optional
	// +kubebuilder:default="UTC"
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9_/+-]*$
	Timezone string `json:"timezone,omitempty"`

	// Allow defines global allow windows applied to all listed environments in addition to
	// per-environment allow windows (OR semantics across all).
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Allow []CronWindow `json:"allow,omitempty"`

	// Exclude defines global exclusion windows applied to all listed environments in addition to
	// per-environment exclusions. Exclusions take precedence over allow windows.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Exclude []CronWindow `json:"exclude,omitempty"`

	// Environments defines the list of environments to gate. Only listed environments are gated;
	// unlisted environments default to success (24/7 open). Each environment inherits global
	// allow/exclude windows and may add its own. An environment with no per-environment windows
	// is valid when global windows are defined.
	// +required
	// +listType=map
	// +listMapKey=branch
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	Environments []ScheduledEnvironment `json:"environments"`
}

// ScheduledEnvironment defines the window configuration for a single environment.
type ScheduledEnvironment struct {
	// Branch is the name of the branch/environment you want to gate with time windows.
	// Must not start with '-', contain ':', or contain '..'.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`

	// Allow defines the allowed promotion windows. Promotions are allowed when the current time
	// falls inside any of these windows (OR semantics). These are combined with any global
	// spec.allow windows. If no allow windows are defined (neither here nor globally), the
	// environment operates in exclusion-only mode.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Allow []CronWindow `json:"allow,omitempty"`

	// Exclude defines blackout periods during which promotions are blocked. Exclusions take
	// precedence over allow windows — if the current time falls inside any exclusion, promotions
	// are blocked regardless of allow windows. These are combined with any global spec.exclude
	// windows. If empty, no blackout periods are applied.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	Exclude []CronWindow `json:"exclude,omitempty"`
}

// CronWindow defines a recurring time window using a cron expression and a duration.
type CronWindow struct {
	// Description is an optional human-readable explanation of this window
	// (e.g. "US East business hours", "Holiday deployment freeze").
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`

	// Cron is a standard 5-field cron expression defining the start of the window
	// (minute hour day-of-month month day-of-week). For example "0 9 * * 1-5" means
	// Monday–Friday at 09:00 in the configured timezone.
	// +required
	// +kubebuilder:validation:MinLength=9
	// +kubebuilder:validation:MaxLength=256
	Cron string `json:"cron"`

	// Duration is how long the window remains open after the cron trigger.
	// The duration should be in a format accepted by Go's time.ParseDuration function, e.g., "8h", "30m", "2h30m".
	// +required
	Duration metav1.Duration `json:"duration"`

	// Timezone overrides the spec-level default timezone for this specific window.
	// If not set, the spec-level timezone (or UTC if that is also not set) is used.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=^[a-zA-Z0-9_/+-]*$
	Timezone string `json:"timezone,omitempty"`
}

// ScheduledCommitStatusStatus defines the observed state of ScheduledCommitStatus.
type ScheduledCommitStatusStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Environments holds the status of each environment being tracked.
	// +listType=map
	// +listMapKey=branch
	// +optional
	Environments []ScheduledEnvironmentStatus `json:"environments,omitempty"`

	// Conditions represent the latest available observations of an object's state
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// ScheduledEnvironmentStatus defines the observed window state for a specific environment.
type ScheduledEnvironmentStatus struct {
	// Branch is the name of the branch/environment.
	// +required
	// +kubebuilder:validation:MinLength=1
	Branch string `json:"branch"`

	// Sha is the proposed commit SHA being tracked for this environment.
	// Supports both SHA-1 (40 chars) and SHA-256 (64 chars) Git hash formats.
	// +required
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`

	// Phase represents the current phase of the scheduled gate.
	// +kubebuilder:validation:Enum=pending;success
	// +required
	Phase string `json:"phase"`

	// Active holds details of the currently active window driving the phase.
	// Nil when no specific window is active (e.g. exclusion-only mode with no active exclusion).
	// +optional
	Active *WindowStatus `json:"active,omitempty"`

	// Next holds details of the next expected window transition.
	// Used by UIs for countdown timers and by the controller for precise requeuing.
	// +optional
	Next *WindowStatus `json:"next,omitempty"`
}

// WindowStatus holds details about a specific window state (active or upcoming).
type WindowStatus struct {
	// Allow is the cron expression of the allow window, if applicable.
	// +optional
	Allow string `json:"allow,omitempty"`

	// Exclude is the cron expression of the exclusion window, if applicable.
	// +optional
	Exclude string `json:"exclude,omitempty"`

	// Transition is when this window state is expected to change
	// (e.g. window closing for active, window opening for next).
	// +optional
	Transition *metav1.Time `json:"transition,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#scheduledcommitstatus",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ScheduledCommitStatus is the Schema for the scheduledcommitstatuses API.
// +kubebuilder:printcolumn:name="PromotionStrategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type ScheduledCommitStatus struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec defines the desired state of ScheduledCommitStatus
	// +required
	Spec ScheduledCommitStatusSpec `json:"spec"`

	// status defines the observed state of ScheduledCommitStatus
	// +optional
	Status ScheduledCommitStatusStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ScheduledCommitStatusList contains a list of ScheduledCommitStatus.
type ScheduledCommitStatusList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ScheduledCommitStatus `json:"items"`
}

// GetConditions returns the conditions of the ScheduledCommitStatus.
func (scs *ScheduledCommitStatus) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (scs *ScheduledCommitStatus) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (scs *ScheduledCommitStatus) SetStatusInstanceID(v *string)

func init()
```

### A22. CRD RestoreActiveCommit (`restoreactivecommit_types.go`)

```go
// file: restoreactivecommit_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// RestoreActiveCommitSpec defines the desired state of RestoreActiveCommit. promotionStrategyRef,
// branch, and sha are immutable: the restore runs once, and status.blockedDrySha is read from the
// active tip it moved off of, so pointing an existing RestoreActiveCommit at a different sha,
// strategy, or branch would lose track of what dry SHA it moved off. To restore something else, create a new
// RestoreActiveCommit. blockEnvironment may change.
// +kubebuilder:validation:XValidation:rule="self.promotionStrategyRef == oldSelf.promotionStrategyRef && self.branch == oldSelf.branch && self.sha == oldSelf.sha",message="promotionStrategyRef, branch, and sha are immutable; create a new RestoreActiveCommit to restore a different commit, strategy, or branch"
type RestoreActiveCommitSpec struct {
	// PromotionStrategyRef selects the PromotionStrategy that owns the environment to restore.
	// +kubebuilder:validation:Required
	PromotionStrategyRef ObjectReference `json:"promotionStrategyRef"`

	// Branch is the environment branch on that PromotionStrategy to restore. The controller resolves
	// it to the ChangeTransferPolicy the strategy created for this branch, which supplies the
	// repository, the active and proposed branches, and activePath.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('-')",message="branch must not start with '-'"
	// +kubebuilder:validation:XValidation:rule="!self.contains(':')",message="branch must not contain ':'"
	// +kubebuilder:validation:XValidation:rule="!self.contains('..')",message="branch must not contain '..'"
	Branch string `json:"branch"`

	// Sha is the hydrated commit to restore onto the active branch. It must already be in the active
	// branch's history (the tip or one of its ancestors); any other commit is refused. A commit that
	// carries Promoter-restored-from is itself a restore and is refused. Once the active tip already
	// restores this sha and its note carries Promoter-restore-unblocked-at, another RestoreActiveCommit
	// for the same sha deletes itself without writing a commit or changing that note, so it does not
	// stay and block promotion. Otherwise the controller writes a new commit (the commit's tree, or only
	// activePath when the policy sets
	// one) parented on the current active tip and records a promotion-history note with
	// Promoter-restored-from. When the active branch already has that content, nothing is written.
	// The proposed branch is left as the hydrator wrote it. The ChangeTransferPolicy does not open
	// a promotion pull request that would put the active branch's dry SHA back. A pull request
	// for a different proposed dry SHA may open, but nothing is auto-merged while this
	// RestoreActiveCommit exists. Deleting it lifts that block but does not by itself propose the
	// blocked dry SHA again; see status.blockedDrySha.
	// The restore runs once. Later promotions are left alone.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	Sha string `json:"sha"`

	// BlockEnvironment blocks promotion for this environment while true. It defaults to true.
	// Set it to false to stamp Promoter-restore-unblocked-at on the restore commit's promotion-history
	// note and delete this object. Deleting it while the field is still true does not stamp that
	// trailer, so deleting the PromotionStrategy cannot release the block. While the active tip is
	// still a blocked restore, the ChangeTransferPolicy recreates this object (with the default true)
	// so the field can be set false again.
	// +kubebuilder:default=true
	// +optional
	BlockEnvironment *bool `json:"blockEnvironment,omitempty"`
}

// BlocksEnvironment reports whether this restore should keep blocking promotion. A nil
// BlockEnvironment is true, matching the CRD default, so an object that omits the field stays blocked.
func (s *RestoreActiveCommitSpec) BlocksEnvironment() bool

// RestoreActiveCommitStatus defines the observed state of RestoreActiveCommit.
type RestoreActiveCommitStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// ActiveSha is the commit on the active branch after a successful restore.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	ActiveSha string `json:"activeSha,omitempty"`

	// BlockedDrySha is the dry SHA read from hydrator.metadata on the active tip that this restore
	// moved off of. The ChangeTransferPolicy does not open a promotion pull request while its
	// proposed dry SHA still equals this value, so the blocked dry SHA is not put back. A different
	// proposed dry SHA may open a pull request, but nothing is auto-merged until spec.blockEnvironment
	// is set to false. That stamps Promoter-restore-unblocked-at and deletes this object. Deleting it
	// while the field is still true does not stamp the trailer, so the block stays. Empty when that
	// active tip had no hydrator.metadata, or when the active branch already had spec.sha's content
	// so nothing was moved off it. A
	// promotion pull request only opens when the proposed branch has a commit the
	// active branch does not already contain. The restore commit is parented on the tip it moved
	// off of, so when that tip already contains the proposed commit (a merge-commit promotion),
	// this dry SHA is not proposed again until the hydrator writes a new commit to the proposed branch.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	BlockedDrySha string `json:"blockedDrySha,omitempty"`

	// RestoredFrom is the spec.sha this status applied. It is written in the same status update as
	// activeSha and blockedDrySha, so it alone marks the restore as done. While it matches spec.sha
	// the controller does not restore again, so a later promotion is not overwritten on resync.
	// +optional
	// +kubebuilder:validation:MinLength=40
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^([a-f0-9]{40}|[a-f0-9]{64})$`
	RestoredFrom string `json:"restoredFrom,omitempty"`

	// Conditions represent the latest available observations of an object's state.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// GetConditions returns the conditions of the RestoreActiveCommit.
func (r *RestoreActiveCommit) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (r *RestoreActiveCommit) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (r *RestoreActiveCommit) SetStatusInstanceID(v *string)

// +kubebuilder:ac:generate=true
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status

// RestoreActiveCommit restores one environment's active branch to a previously hydrated commit and records
// the dry SHA that was on the active branch then, so that dry SHA is not promoted again.
// Creating the resource is the authorization boundary: whoever can create a RestoreActiveCommit in the
// strategy's namespace can restore that environment, and the controller's git credentials perform the push.
// The controller sets the environment's ChangeTransferPolicy as owner, so deleting the policy removes its restores.
// +kubebuilder:printcolumn:name="Strategy",type=string,JSONPath=`.spec.promotionStrategyRef.name`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="Sha",type=string,JSONPath=`.spec.sha`,priority=1
// +kubebuilder:printcolumn:name="Active Sha",type=string,JSONPath=`.status.activeSha`,priority=1
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
type RestoreActiveCommit struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RestoreActiveCommitSpec   `json:"spec,omitempty"`
	Status RestoreActiveCommitStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// RestoreActiveCommitList contains a list of RestoreActiveCommit
type RestoreActiveCommitList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RestoreActiveCommit `json:"items"`
}

func init()
```

### A23. CRD ControllerConfiguration (`controllerconfiguration_types.go`)

```go
// file: controllerconfiguration_types.go
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ControllerConfigurationSpec defines the desired state of ControllerConfiguration.
//
// This spec contains the global configuration for all controllers in the promoter system.
// Each controller has its own configuration section that specifies WorkQueue settings,
// rate limiters, and other controller-specific parameters. All fields should be required,
// with defaults set in manifests rather than in code.
type ControllerConfigurationSpec struct {
	// InstanceID scopes which Promoter CRs this install reconciles. When set, only resources
	// labeled promoter.argoproj.io/instance-id with this exact value enter the informer cache.
	// When unset (nil), only resources without that label are reconciled. There is no mode that
	// reconciles labeled and unlabeled resources together. Changing this value rebuilds the
	// informer cache partition: a single-replica install shuts down and restarts automatically;
	// HA installs (multiple replicas with leader election) require a rolling restart of all pods.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`

	// PromotionStrategy contains the configuration for the PromotionStrategy controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	PromotionStrategy PromotionStrategyConfiguration `json:"promotionStrategy"`

	// ChangeTransferPolicyHistory contains the configuration for the ChangeTransferPolicyHistory controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ChangeTransferPolicyHistory ChangeTransferPolicyHistoryConfiguration `json:"changeTransferPolicyHistory"`

	// ChangeTransferPolicy contains the configuration for the ChangeTransferPolicy controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ChangeTransferPolicy ChangeTransferPolicyConfiguration `json:"changeTransferPolicy"`

	// PullRequest contains the configuration for the PullRequest controller,
	// including WorkQueue settings and pull request template configuration.
	// +required
	PullRequest PullRequestConfiguration `json:"pullRequest"`

	// CommitStatus contains the configuration for the CommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	CommitStatus CommitStatusConfiguration `json:"commitStatus"`

	// ArgoCDCommitStatus contains the configuration for the ArgoCDCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ArgoCDCommitStatus ArgoCDCommitStatusConfiguration `json:"argocdCommitStatus"`

	// TimedCommitStatus contains the configuration for the TimedCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	TimedCommitStatus TimedCommitStatusConfiguration `json:"timedCommitStatus"`

	// GitCommitStatus contains the configuration for the GitCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	GitCommitStatus GitCommitStatusConfiguration `json:"gitCommitStatus"`

	// WebRequestCommitStatus contains the configuration for the WebRequestCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	WebRequestCommitStatus WebRequestCommitStatusConfiguration `json:"webRequestCommitStatus"`

	// DependentsSuccessfulCommitStatus contains the configuration for the DependentsSuccessfulCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	DependentsSuccessfulCommitStatus DependentsSuccessfulCommitStatusConfiguration `json:"dependentsSuccessfulCommitStatus"`

	// ScheduledCommitStatus contains the configuration for the ScheduledCommitStatus controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	ScheduledCommitStatus ScheduledCommitStatusConfiguration `json:"scheduledCommitStatus"`

	// RestoreActiveCommit contains the configuration for the RestoreActiveCommit controller,
	// including WorkQueue settings that control reconciliation behavior.
	// +required
	RestoreActiveCommit RestoreActiveCommitConfiguration `json:"restoreActiveCommit"`

	// ClusterScmProvider contains the configuration for ClusterScmProvider support.
	// +optional
	// +kubebuilder:default={}
	ClusterScmProvider ClusterScmProviderConfiguration `json:"clusterScmProvider,omitzero"`

	// Scope limits watches of namespaced resources: Cluster (all namespaces) or Namespace (controller namespace only).
	// Requires a controller restart.
	// +optional
	// +kubebuilder:default=Cluster
	Scope ControllerScope `json:"scope,omitempty"`

	// Metrics contains the configuration for the controller's Prometheus metrics.
	// +optional
	// +kubebuilder:default={}
	Metrics MetricsConfiguration `json:"metrics,omitzero"`
}

// MetricsConfiguration defines the configuration for the controller's Prometheus metrics.
type MetricsConfiguration struct {
	// Labels controls which metrics carry selected Prometheus labels (not Kubernetes labels).
	// +optional
	// +kubebuilder:default={}
	Labels MetricsLabelsConfiguration `json:"labels,omitzero"`
}

// MetricsLabelsConfiguration selects which metrics carry each configurable Prometheus label.
type MetricsLabelsConfiguration struct {
	// GitRepository controls which of git_operations_total, git_operations_duration_seconds,
	// scm_calls_total, and scm_calls_duration_seconds set the git_repository and
	// git_repository_namespace labels. These labels multiply series by the number of GitRepositories,
	// and histograms multiply them again by their bucket count. The scm_calls_rate_limit_* gauges
	// never carry these labels.
	// Where a metric doesn't set the labels, the label names remain with empty values, aggregating
	// series across repositories.
	// All: all four metrics set the labels.
	// Counters: only the two _total counters set them, so percentiles from the _duration_seconds
	// histograms stay available at much lower cardinality.
	// None: none of the four metrics set them.
	// Changing this value resets the affected metrics.
	// +optional
	// +kubebuilder:default=All
	GitRepository MetricLabelMode `json:"gitRepository,omitempty"`
}

// MetricLabelMode selects which of the affected metrics set a Prometheus label's value. Metrics that
// don't set it keep the label name with an empty value.
// +kubebuilder:validation:Enum=All;Counters;None
type MetricLabelMode string

const (
	// MetricLabelModeAll sets the label's value on every affected metric.
	MetricLabelModeAll MetricLabelMode = "All"
	// MetricLabelModeCounters sets the label's value only on the affected counters and leaves it empty on the others.
	MetricLabelModeCounters MetricLabelMode = "Counters"
	// MetricLabelModeNone leaves the label's value empty on every affected metric.
	MetricLabelModeNone MetricLabelMode = "None"
)

// ControllerScope is the scope of namespaced resources the controller watches.
// +kubebuilder:validation:Enum=Cluster;Namespace
type ControllerScope string

const (
	// ControllerScopeCluster watches namespaced resources in all namespaces.
	ControllerScopeCluster ControllerScope = "Cluster"
	// ControllerScopeNamespace watches namespaced resources only in the controller install namespace.
	ControllerScopeNamespace ControllerScope = "Namespace"
)

// FeatureMode enables or disables a controller feature.
// +kubebuilder:validation:Enum=Enabled;Disabled
type FeatureMode string

const (
	// FeatureModeEnabled enables the feature.
	FeatureModeEnabled FeatureMode = "Enabled"
	// FeatureModeDisabled disables the feature.
	FeatureModeDisabled FeatureMode = "Disabled"
)

// ClusterScmProviderConfiguration defines the configuration for ClusterScmProvider support.
type ClusterScmProviderConfiguration struct {
	// Mode enables or disables ClusterScmProvider support. When Disabled, ClusterScmProviders are not watched
	// and references to them fail. Requires a controller restart.
	// +optional
	// +kubebuilder:default=Enabled
	Mode FeatureMode `json:"mode,omitempty"`
}

// PromotionStrategyConfiguration defines the configuration for the PromotionStrategy controller.
//
// This configuration controls how the PromotionStrategy controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type PromotionStrategyConfiguration struct {
	// WorkQueue contains the work queue configuration for the PromotionStrategy controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ChangeTransferPolicyHistoryConfiguration defines the configuration for the ChangeTransferPolicyHistory controller.
//
// This configuration controls how the ChangeTransferPolicyHistory controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ChangeTransferPolicyHistoryConfiguration struct {
	// WorkQueue contains the work queue configuration for the ChangeTransferPolicyHistory controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ChangeTransferPolicyConfiguration defines the configuration for the ChangeTransferPolicy controller.
//
// This configuration controls how the ChangeTransferPolicy controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ChangeTransferPolicyConfiguration struct {
	// WorkQueue contains the work queue configuration for the ChangeTransferPolicy controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// PullRequestConfiguration defines the configuration for the PullRequest controller.
//
// This configuration controls how the PullRequest controller processes reconciliation requests
// and generates pull requests, including WorkQueue settings and template configuration.
type PullRequestConfiguration struct {
	// Template is the template configuration used to generate pull request titles, descriptions,
	// and merge commit messages. Uses Go template syntax with Sprig functions available.
	// +required
	Template PullRequestTemplate `json:"template"`

	// WorkQueue contains the work queue configuration for the PullRequest controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// CommitStatusConfiguration defines the configuration for the CommitStatus controller.
//
// This configuration controls how the CommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type CommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the CommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// ArgoCDCommitStatusConfiguration defines the configuration for the ArgoCDCommitStatus controller.
//
// This configuration controls how the ArgoCDCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ArgoCDCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the ArgoCDCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`

	// WatchLocalApplications controls whether the controller monitors Argo CD Applications
	// in the local cluster. When false, the controller will only watch Applications in remote clusters
	// configured via kubeconfig secrets. This is useful when the Argo CD Application CRD is not installed
	// in the local cluster or when all Applications are deployed to remote clusters.
	// +required
	// +kubebuilder:default=true
	WatchLocalApplications bool `json:"watchLocalApplications"`
}

// TimedCommitStatusConfiguration defines the configuration for the TimedCommitStatus controller.
//
// This configuration controls how the TimedCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type TimedCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the TimedCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// DependentsSuccessfulCommitStatusConfiguration defines the configuration for the DependentsSuccessfulCommitStatus controller.
//
// This configuration controls how the DependentsSuccessfulCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type DependentsSuccessfulCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the DependentsSuccessfulCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// GitCommitStatusConfiguration defines the configuration for the GitCommitStatus controller.
//
// This configuration controls how the GitCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type GitCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the GitCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// WebRequestCommitStatusConfiguration defines the configuration for the WebRequestCommitStatus controller.
//
// This configuration controls how the WebRequestCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type WebRequestCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the WebRequestCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`

	// NamespaceMetadata enables or disables reading the Namespace for NamespaceMetadata in templates and expressions.
	// When Disabled, Namespaces are not watched and NamespaceMetadata is empty.
	// Requires a controller restart.
	// +optional
	// +kubebuilder:default=Enabled
	NamespaceMetadata FeatureMode `json:"namespaceMetadata,omitempty"`
}

// ScheduledCommitStatusConfiguration defines the configuration for the ScheduledCommitStatus controller.
//
// This configuration controls how the ScheduledCommitStatus controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type ScheduledCommitStatusConfiguration struct {
	// WorkQueue contains the work queue configuration for the ScheduledCommitStatus controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// RestoreActiveCommitConfiguration defines the configuration for the RestoreActiveCommit controller.
//
// This configuration controls how the RestoreActiveCommit controller processes reconciliation
// requests, including requeue intervals, concurrency limits, and rate limiting behavior.
type RestoreActiveCommitConfiguration struct {
	// WorkQueue contains the work queue configuration for the RestoreActiveCommit controller.
	// This includes requeue duration, maximum concurrent reconciles, and rate limiter settings.
	// +required
	WorkQueue WorkQueue `json:"workQueue"`
}

// WorkQueue defines the work queue configuration for a controller.
//
// This configuration directly correlates to parameters used with Kubernetes client-go work queues.
// It controls how frequently resources are reconciled, how many reconciliations can run concurrently,
// and how rate limiting is applied to prevent overwhelming external systems.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for implementation details.
type WorkQueue struct {
	// RequeueDuration specifies how frequently resources should be requeued for automatic reconciliation.
	// This creates a periodic reconciliation loop that ensures the desired state is maintained even
	// without external triggers. Format follows Go's time.Duration syntax (e.g., "5m" for 5 minutes).
	// +required
	RequeueDuration metav1.Duration `json:"requeueDuration"`

	// MaxConcurrentReconciles defines the maximum number of concurrent reconcile operations
	// that can run for this controller. Higher values increase throughput but consume more
	// resources.
	// +required
	// +kubebuilder:validation:Minimum=1
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles"`

	// RateLimiter defines the rate limiting strategy for the controller's work queue.
	// Rate limiting controls how quickly failed reconciliations are retried and helps
	// prevent overwhelming external APIs or systems.
	// +required
	RateLimiter RateLimiter `json:"rateLimiter"`
}

// ExponentialFailure defines an exponential backoff rate limiter configuration.
//
// This rate limiter increases the delay exponentially with each consecutive failure, starting at
// BaseDelay and capping at MaxDelay. This is useful for backing off when operations fail repeatedly,
// reducing load on external systems while they recover. The delay doubles with each failure until
// reaching the maximum.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#NewTypedItemExponentialFailureRateLimiter
type ExponentialFailure struct {
	// BaseDelay is the initial delay after the first failure. Subsequent failures will exponentially
	// increase this delay (2x, 4x, 8x, etc.) until MaxDelay is reached.
	// Format follows Go's time.Duration syntax (e.g., "1s" for 1 second).
	// +required
	BaseDelay metav1.Duration `json:"baseDelay"`

	// MaxDelay is the maximum delay between retry attempts. Once the exponential backoff reaches
	// this value, all subsequent retries will use this delay.
	// Format follows Go's time.Duration syntax (e.g., "1m" for 1 minute).
	// +required
	MaxDelay metav1.Duration `json:"maxDelay"`
}

// RateLimiter defines the rate limiting configuration for controllers.
//
// This type supports both simple rate limiting strategies (FastSlow, ExponentialFailure, Bucket)
// and composite strategies using MaxOf, which returns the maximum delay from multiple rate limiters.
// This allows for sophisticated rate limiting behavior that combines multiple strategies.
//
// Exactly one of the rate limiter types or MaxOf must be specified.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for rate limiter implementation details.
// +kubebuilder:validation:ExactlyOneOf=fastSlow;exponentialFailure;bucket;maxOf
type RateLimiter struct {
	// RateLimiterTypes can be one of: FastSlow, ExponentialFailure, or Bucket.
	// +optional
	RateLimiterTypes `json:",inline"`

	// MaxOf allows combining multiple rate limiters, where the maximum delay from all
	// limiters is used. This enables sophisticated rate limiting that respects multiple
	// constraints simultaneously (e.g., both per-item exponential backoff and global rate limits).
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:XValidation:rule="(has(self.fastSlow)?1:0)+(has(self.exponentialFailure)?1:0)+(has(self.bucket)?1:0) == 1",message="exactly one of fastSlow, exponentialFailure or bucket must be specified"
	MaxOf []RateLimiterTypes `json:"maxOf,omitempty"`
}

// RateLimiterTypes defines the different algorithms available for rate limiting.
//
// Exactly one of the three rate limiter types must be specified:
//   - FastSlow: Quick retry for transient errors, then slower retry for persistent failures
//   - ExponentialFailure: Standard exponential backoff for repeated failures
//   - Bucket: Token bucket algorithm for controlling overall request rate
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue for implementation details.
// +kubebuilder:validation:AtMostOneOf=fastSlow;exponentialFailure;bucket
type RateLimiterTypes struct {
	// FastSlow rate limiter provides fast retries initially, then switches to slow retries.
	// Useful for quickly retrying transient errors while backing off for persistent failures.
	// +optional
	FastSlow *FastSlow `json:"fastSlow,omitempty"`

	// ExponentialFailure rate limiter increases delay exponentially with each failure.
	// Standard approach for backing off when operations fail repeatedly.
	// +optional
	ExponentialFailure *ExponentialFailure `json:"exponentialFailure,omitempty"`

	// Bucket rate limiter uses a token bucket algorithm to control request rate.
	// Allows bursts while maintaining an average rate limit.
	// +optional
	Bucket *Bucket `json:"bucket,omitempty"`
}

// FastSlow defines a rate limiter that uses different delays based on failure count.
//
// This rate limiter returns FastDelay for the first MaxFastAttempts failures, then switches
// to SlowDelay for all subsequent failures. This is useful for quickly retrying transient
// errors while backing off for persistent failures, without the exponential growth of
// ExponentialFailure.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#NewTypedItemFastSlowRateLimiter
type FastSlow struct {
	// FastDelay is the delay used for the first MaxFastAttempts retry attempts.
	// Format follows Go's time.Duration syntax (e.g., "100ms" for 100 milliseconds).
	// +required
	FastDelay metav1.Duration `json:"fastDelay"`

	// SlowDelay is the delay used for retry attempts after MaxFastAttempts have been exhausted.
	// Format follows Go's time.Duration syntax (e.g., "10s" for 10 seconds).
	// +required
	SlowDelay metav1.Duration `json:"slowDelay"`

	// MaxFastAttempts is the number of retry attempts that use FastDelay before switching to SlowDelay.
	// Must be at least 1.
	// +required
	// +kubebuilder:validation:Minimum=1
	MaxFastAttempts int `json:"maxFastAttempts"`
}

// Bucket defines a token bucket rate limiter configuration.
//
// This rate limiter uses the token bucket algorithm to control the rate of operations.
// Tokens are added to the bucket at a rate of Qps per second, up to a maximum of Bucket tokens.
// Each operation consumes one token. This allows for bursts of activity up to the bucket size
// while maintaining an average rate of Qps operations per second.
//
// See https://pkg.go.dev/k8s.io/client-go/util/workqueue#TypedBucketRateLimiter
type Bucket struct {
	// Qps (queries per second) is the rate at which tokens are added to the bucket.
	// This defines the sustained rate limit for operations. Must be non-negative.
	// +required
	// +kubebuilder:validation:Minimum=0
	Qps int `json:"qps"`

	// Bucket is the maximum number of tokens that can be accumulated in the bucket.
	// This defines the maximum burst size - how many operations can occur in rapid
	// succession before rate limiting takes effect. Must be non-negative.
	// +required
	// +kubebuilder:validation:Minimum=0
	Bucket int `json:"bucket"`
}

// PullRequestTemplate defines the template configuration for generating pull requests.
//
// Templates use Go template syntax and have access to Sprig functions for flexible string
// manipulation and formatting.
//
// The CommitMessage template is the whole human-readable merge commit message; the title and
// description are never used in its place. Commit trailers required by the promoter are appended
// automatically after the rendered message. When the template renders empty and trailers are
// appended, a minimal "Promote to `<branch>`" subject is added so git can still parse the trailers.
//
// Template data available when rendering (used by the ChangeTransferPolicy controller when creating/updating PRs):
//   - .ChangeTransferPolicy – the ChangeTransferPolicy for the managing this PullRequest
//   - .PromotionStrategy – the PromotionStrategy for the CTP
type PullRequestTemplate struct {
	// Title is the template used to generate the title of the pull request.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	Title string `json:"title"`

	// Description is the template used to generate the body/description of the pull request.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	Description string `json:"description"`

	// CommitMessage is the template used to generate the merge commit message for the pull request.
	// The rendered template is the whole human-readable message; the title and description are never
	// used in its place. Machine-read commit trailers used by the promoter to reconstruct promotion
	// history are always appended after the rendered message; do not attempt to include them in the template.
	// When the template renders empty and trailers are appended, a minimal "Promote to `<branch>`"
	// subject is added, because git does not parse trailers from the first paragraph of a message.
	// Uses Go template syntax with Sprig functions available for string manipulation.
	// +required
	CommitMessage string `json:"commitMessage"`
}

// ControllerConfigurationStatus defines the observed state of ControllerConfiguration.
type ControllerConfigurationStatus struct {
	// ObservedGeneration is the .metadata.generation that this status was reconciled from.
	// Because status is written via Server-Side Apply with ForceOwnership (which has no
	// optimistic-concurrency check), this field is the canonical way to detect stale
	// status writes: compare status.observedGeneration with metadata.generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions Represents the observations of the current state.
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// InstanceID mirrors metadata.labels[promoter.argoproj.io/instance-id] stamped on each
	// reconcile attempt by this install's controller, including when Ready=False; omitted
	// when the resource has no instance-id label (default install).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	InstanceID *string `json:"instanceID,omitempty"`
}

// +kubebuilder:ac:generate=true
// +kubebuilder:externalDocs:url="https://gitops-promoter.readthedocs.io/en/stable/crd-specs/#controllerconfiguration",description="CRD reference (examples and behavior)"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ControllerConfiguration is the Schema for the controllerconfigurations API.
type ControllerConfiguration struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ControllerConfigurationSpec   `json:"spec,omitempty"`
	Status ControllerConfigurationStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the ControllerConfiguration.
func (cc *ControllerConfiguration) GetConditions() *[]metav1.Condition

// SetObservedGeneration records the object generation that produced the current status.
func (cc *ControllerConfiguration) SetObservedGeneration(generation int64)

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (cc *ControllerConfiguration) SetStatusInstanceID(v *string)

// +kubebuilder:object:root=true

// ControllerConfigurationList contains a list of ControllerConfiguration.
type ControllerConfigurationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ControllerConfiguration `json:"items"`
}

func init()
```

## Behavior

### Source-of-truth and generation

- **B1** The API section is normative verbatim. After a rewrite, running `make manifests` MUST
  produce `config/crd/bases/promoter.argoproj.io_*.yaml` byte-identical to the committed files, and
  `make generate` / `make generate-apiserver` MUST produce no diff in
  `api/v1alpha1/zz_generated.*`, `applyconfiguration/...` and `api/view/v1alpha1/zz_generated.*`.
  This is the acceptance criterion for every marker, JSON tag, field order and doc comment.
- **B2** `zz_generated.deepcopy.go` (controller-gen `object` generator, enabled by the package marker
  `+kubebuilder:object:generate=true`) and `zz_generated.model_name.go` (openapi-gen
  `--output-model-name-file`, enabled by `+k8s:openapi-gen=true` and
  `+k8s:openapi-model-package=io.argoproj.promoter.v1alpha1`; each type gets
  `func (in T) OpenAPIModelName() string` returning `io.argoproj.promoter.v1alpha1.<T>`) MUST be
  regenerated, never hand-written. `SCMCallScope` and `GenericScmProvider` are interfaces and carry
  `+k8s:deepcopy-gen=nil` / `+kubebuilder:object:generate:false` opt-outs so no deep-copy is generated
  for them.
- **B3** The package-level markers in `doc.go` MUST be kept: `+groupName=promoter.argoproj.io`,
  `+kubebuilder:ac:generate=true` and `+kubebuilder:ac:output:package=../../applyconfiguration`
  (apply configurations land in `applyconfiguration/api/v1alpha1`), and the openapi markers. Each root
  kind additionally carries `+kubebuilder:ac:generate=true` and an `+kubebuilder:externalDocs` URL.

### Scheme registration

- **B4** `SchemeBuilder` MUST call `metav1.AddToGroupVersion(scheme, SchemeGroupVersion)`, and for each
  root kind an `init()` in its file MUST call `SchemeBuilder.Register` with a function that calls
  `s.AddKnownTypes(SchemeGroupVersion, &<Kind>{}, &<Kind>List{})` and returns nil. After
  `AddToScheme(scheme)` all 16 kinds in L1 and their lists are known to the scheme.

### Methods common to every root kind

- **B5** Every root kind `K` in L1 MUST have pointer-receiver methods:
  - `GetConditions() *[]metav1.Condition` returning the address of `K.Status.Conditions` (so callers
    can mutate the slice in place, e.g. with `meta.SetStatusCondition`);
  - `SetObservedGeneration(generation int64)` setting `K.Status.ObservedGeneration`;
  - `SetStatusInstanceID(v *string)` setting `K.Status.InstanceID = v` (nil clears it; the pointer is
    stored, not copied).
  These make every root kind satisfy the condition/status interfaces used by `internal/utils` and the
  controllers (ClusterScmProvider uses `ScmProviderStatus` as its status type).

### Helper functions and methods

- **B6** `(*ArgoCDCommitStatusSpec).CommitStatusKey()` returns `Key` when non-empty, otherwise
  `ArgoCDCommitStatusDefaultKey` (`argocd-health`). `(*TimedCommitStatusSpec).CommitStatusKey()` returns
  `Key` when non-empty, otherwise `TimedCommitStatusDefaultKey` (`timer`). Both are deprecated shims;
  the CRD default on `spec.key` normally fills the value.
- **B7** `(*RestoreActiveCommitSpec).BlocksEnvironment()` returns true when `BlockEnvironment` is nil
  (matching the CRD default `true`) or points to true; false only when it points to false.
- **B8** `PublishesToSCM(targets *[]CommitStatusPublishTo) bool` returns true iff `targets` is non-nil
  and the slice contains `CommitStatusPublishToSCM` (`"scm"`). nil and an empty slice both mean
  local-only (false). (The CRD defaults an omitted `publishTo` to `["scm"]`.)
- **B9** `(OrderCommitStatusRef).WithDefaults()` (value receiver) returns a copy in which an empty
  `Group` is replaced by `DefaultOrderCommitStatusGroup` (`promoter.argoproj.io`) and an empty `Kind` by
  `DefaultOrderCommitStatusKind` (`DependentsSuccessfulCommitStatus`); non-empty values and `Name` are
  kept; the receiver is not modified. `(OrderCommitStatusRef).GroupKind()` returns
  `schema.GroupKind{Group, Kind}` of `WithDefaults()`.
- **B10** `ScmProviderKind` MUST equal `"ScmProvider"` and `ClusterScmProviderKind` MUST equal
  `"ClusterScmProvider"` (derived from the Go type names with `reflect.TypeFor[T]().Name()`; they are
  package-level `var`s, not consts).
- **B11** `GenericScmProvider` is implemented by `*ScmProvider` and `*ClusterScmProvider` (compile-time
  assertions `var _ GenericScmProvider = &ScmProvider{}` etc. are present with the shown markers).
  - `(*ClusterScmProvider).GetSpec()` returns `&s.Spec` (the provider's own spec; mutations are visible).
  - `(*ScmProvider).GetSpec()` returns a new `*ClusterScmProviderSpec` whose embedded
    `ScmProviderSpecCommon` is a (shallow) copy of the ScmProvider's, and whose `AzureDevOps` is nil when
    the ScmProvider's `AzureDevOps` is nil, otherwise `&ClusterAzureDevOps{AzureDevOps: *s.Spec.AzureDevOps}`
    (with `WorkloadIdentity` nil). Pointer fields (`secretRef`, `github`, ...) are shared with the
    ScmProvider. Consequently `json.Marshal(provider.GetSpec())` MUST equal (as JSON)
    `json.Marshal(provider.Spec)` for any ScmProvider spec — every field survives the conversion.
- **B12** `SCMCallScope` implementations (labels for `scm_calls_*` metrics and logs):

  | Method | `*GitRepository` | `*ScmProvider` | `*ClusterScmProvider` |
  |---|---|---|---|
  | `SCMCallGitRepository` | `Name` | `""` | `""` |
  | `SCMCallGitRepositoryNamespace` | `Namespace` | `""` | `""` |
  | `SCMCallSCMProvider` | `Spec.ScmProviderRef.Name` | `Name` | `Name` |
  | `SCMCallSCMProviderNamespace` | `""` if the ref kind is `ClusterScmProvider`, else `Namespace` | `Namespace` | `""` |
  | `SCMCallSCMProviderKind` | ref kind (`Spec.ScmProviderRef.Kind`, or `ScmProviderKind` when empty) | `ScmProviderKind` | `ClusterScmProviderKind` |
  | `SCMCallAccount` | `strings.ToLower(Spec.GitHub.Owner)` when `Spec.GitHub != nil`, else `""` | `""` | `""` |

  The unexported helper `scmProviderRefKind(ref ScmProviderObjectReference) string` returns `ref.Kind`, or
  `ScmProviderKind` when it is empty.

### Semantics encoded by the markers (informative summary; the markers are normative)

- **B13** Status subresource: every root kind has `+kubebuilder:subresource:status`; controllers write
  status separately (via Server-Side Apply). `ClusterScmProvider` is cluster-scoped
  (`+kubebuilder:resource:scope=Cluster`); all others are namespaced.
- **B14** Common status fields on every kind: `observedGeneration` (int64), `conditions`
  (`[]metav1.Condition`, `+listType=map`, `+listMapKey=type`) and `instanceID` (`*string`, 1–63 chars,
  pattern `^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`, mirrors the `promoter.argoproj.io/instance-id`
  label). Most kinds print a `Ready` column from `.status.conditions[?(@.type=="Ready")].status`.
- **B15** Branch-name fields (CTP active/proposed branches, ChangeTransferPolicyHistory activeBranch,
  PromotionStrategy environment branch and dependsOn items, PullRequest source/target, RestoreActiveCommit
  branch, DependentsSuccessful and Scheduled environment branches) reject values that start with `-`,
  contain `:` or contain `..`, with messages `branch must not start with '-'`, `branch must not contain ':'`,
  `branch must not contain '..'`. An environment cannot depend on itself (`branch cannot depend on itself`).
- **B16** URL fields validate with `self == '' || isURL(self)` → `must be a valid URL`. SCM `domain`
  fields must be a bare `host` or `host:port` (`domain must be a host or host:port, ...`,
  `domain must include a hostname`), and the public SaaS hosts (`github.com`, `gitlab.com`,
  `bitbucket.org`, `dev.azure.com`) are rejected with "leave the field blank" messages.
- **B17** Exactly one SCM provider block is set on `ScmProviderSpec`, `ClusterScmProviderSpec` and
  `GitRepositorySpec` (`ExactlyOneOf=github;gitlab;forgejo;gitea;bitbucketCloud;bitbucketDataCenter;azureDevOps;fake`).
  Azure DevOps workload identity exists only on ClusterScmProvider, excludes `secretRef` and requires
  an empty `domain`.
- **B18** Defaults: `ArgoCDCommitStatus.spec.key` = `argocd-health`; `TimedCommitStatus.spec.key` =
  `timer`; every gate's and CommitStatus's `publishTo` = `[scm]` (items enum `scm`, `+listType=set`);
  `GitCommitStatus.spec.target` = `active` (enum `active;proposed`); `WebRequestCommitStatus.spec.reportOn`
  = `proposed` (enum `proposed;active`), `mode.context` = `environments` (or `promotionstrategy`),
  polling `interval` = `1m`, trigger `requeueDuration` = `1m`, HTTP `timeout` = `30s`, `method` XOR
  `methodTemplate`; `ScheduledCommitStatus.spec.timezone` = `UTC` and every environment needs at least
  one allow/exclude window (per-environment or global); `RestoreActiveCommit.spec.blockEnvironment` =
  `true`; ControllerConfiguration `scope` = `Cluster`, `metrics.labels.gitRepository` = `All`,
  feature modes default `Enabled`, `watchLocalApplications` = `true`. A `RateLimiter` sets exactly one of
  `fastSlow`, `exponentialFailure`, `bucket` or `maxOf` (1–3 entries, each with exactly one of
  `fastSlow`, `exponentialFailure`, `bucket`).
- **B19** PullRequest invariants (CEL on the root type): the spec state may leave `open` only once
  `status.id` is non-empty; `status.mergedTargetSha` may only be set when `status.state` is `merged`,
  never with `merged-or-closed`/`unknown`, and is immutable once set; `spec` is immutable once
  `status.state` is `merged`, `closed` or `merged-or-closed`; `status.state` is immutable once
  `merged`, `closed` or `unknown`; `sourceBranch`/`targetBranch` are immutable (`field is immutable`).
  Status state enum: `""`, `closed`, `merged`, `open`, `merged-or-closed`, `unknown`; spec state enum:
  `closed`, `merged`, `open`.
- **B20** RestoreActiveCommit `promotionStrategyRef`, `branch` and `sha` are immutable after creation.
- **B21** Size limits: `MaxEnvironments` (500) bounds PromotionStrategy environments (spec and status);
  `MaxCommitStatuses` (100) bounds commit statuses stored on a branch state; `MaxRevisionReferences`
  (100) bounds related-commit references; `MaxPromotionHistory` (20) bounds ChangeTransferPolicyHistory
  entries. These constants are also used by controllers to truncate what they write.
- **B22** Commit status selector keys (`CommitStatusSelector.key`, used by PromotionStrategy spec and
  per-environment `activeCommitStatuses`/`proposedCommitStatuses` and by ChangeTransferPolicy spec, and
  `ChangeRequestPolicyCommitStatusPhase.key`, used by ChangeTransferPolicy status, ChangeTransferPolicyHistory
  and DependentsSuccessfulCommitStatus status) are
  1–63 characters and MUST match the anchored Kubernetes label-value pattern
  `^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$` (the marker value is a backtick-quoted string, so the
  CRD `pattern` is exactly that regex). Accepted: `argocd-health`, `soak.time`, `my_check`, `a--b`,
  `Deploy.Freeze`, `x`. Rejected (API server `Invalid` error naming e.g. `spec.activeCommitStatuses[0].key`):
  keys that start or end with `-`, `_` or `.` (`env_`, `env-`, `-env`, `.env`), or that contain characters
  outside `[-A-Za-z0-9_.]` (`my key`, `team/check`). Every valid key is therefore a valid label
  value and is used as the `promoter.argoproj.io/commit-status` label value unchanged.
- **B23** `WebRequestCommitStatus` per-environment status (`environments[]`) and
  `promotionStrategyContext` status carry request metadata in a nested, non-pointer
  `lastRequest` object (`WebRequestCommitStatusLastRequest`: `method`, `url`, `time`,
  `responseStatusCode`, all optional); there are no top-level `lastRequestTime` /
  `lastResponseStatusCode` fields.

## Literals

- **L1** Root kinds (all in `promoter.argoproj.io/v1alpha1`; CRD file `config/crd/bases/promoter.argoproj.io_<plural>.yaml`):

  | Kind | plural | scope | List type |
  |---|---|---|---|
  | ArgoCDCommitStatus | argocdcommitstatuses | Namespaced | ArgoCDCommitStatusList |
  | ChangeTransferPolicy | changetransferpolicies | Namespaced | ChangeTransferPolicyList |
  | ChangeTransferPolicyHistory | changetransferpolicyhistories | Namespaced | ChangeTransferPolicyHistoryList |
  | ClusterScmProvider | clusterscmproviders | Cluster | ClusterScmProviderList |
  | CommitStatus | commitstatuses | Namespaced | CommitStatusList |
  | ControllerConfiguration | controllerconfigurations | Namespaced | ControllerConfigurationList |
  | DependentsSuccessfulCommitStatus | dependentssuccessfulcommitstatuses | Namespaced | DependentsSuccessfulCommitStatusList |
  | GitCommitStatus | gitcommitstatuses | Namespaced | GitCommitStatusList |
  | GitRepository | gitrepositories | Namespaced | GitRepositoryList |
  | PromotionStrategy | promotionstrategies | Namespaced | PromotionStrategyList |
  | PullRequest | pullrequests | Namespaced | PullRequestList |
  | RestoreActiveCommit | restoreactivecommits | Namespaced | RestoreActiveCommitList |
  | ScheduledCommitStatus | scheduledcommitstatuses | Namespaced | ScheduledCommitStatusList |
  | ScmProvider | scmproviders | Namespaced | ScmProviderList |
  | TimedCommitStatus | timedcommitstatuses | Namespaced | TimedCommitStatusList |
  | WebRequestCommitStatus | webrequestcommitstatuses | Namespaced | WebRequestCommitStatusList |

- **L2** Group/version: `promoter.argoproj.io` / `v1alpha1`. OpenAPI model package:
  `io.argoproj.promoter.v1alpha1`.
- **L3** All string constants in `constants.go` and the typed enum constants (`CommitStatusPhase`:
  `failure`/`success`/`pending`; `CommitStatusPublishTo`: `scm`; `PullRequestState`: `closed`/`open`/
  `merged`/`merged-or-closed`/`unknown`; `MetricLabelMode`: `All`/`Counters`/`None`; `ControllerScope`:
  `Cluster`/`Namespace`; `FeatureMode`: `Enabled`/`Disabled`; `ContextMode`: `environments`/
  `promotionstrategy`; `Access`: `allowed`) are normative exactly as shown in the API section.

## Examples

- **EX1** `ScmProvider{Spec: {SecretRef: {Name: "secret"}, GitHub: {Domain: "github.example.com", AppID: 1, InstallationID: 2}, GitLab: ..., AzureDevOps: {Organization: "org", Domain: "azdo.example.com"}, Fake: {}}}.GetSpec()`
  marshals to the same JSON as the original spec (azureDevOps → `{"organization":"org","domain":"azdo.example.com"}`, no `workloadIdentity`).
- **EX2** `ScmProvider{Spec: {Fake: &Fake{}}}.GetSpec().AzureDevOps == nil`.
- **EX3** `OrderCommitStatusRef{Name: "x"}.GroupKind()` → `{Group: "promoter.argoproj.io", Kind: "DependentsSuccessfulCommitStatus"}`.
- **EX4** `GitRepository{Spec: {GitHub: &GitHubRepo{Owner: "ArgoProj"}, ScmProviderRef: {Kind: "ClusterScmProvider", Name: "p"}}}` in namespace `ns`:
  `SCMCallAccount()` = `argoproj`, `SCMCallSCMProviderNamespace()` = `""`, `SCMCallSCMProviderKind()` = `ClusterScmProvider`.
- **EX5** `PublishesToSCM(nil)` = false; `PublishesToSCM(&[]CommitStatusPublishTo{})` = false;
  `PublishesToSCM(&[]CommitStatusPublishTo{"scm"})` = true.

## Freedom

- File split across `api/v1alpha1/*.go` (the shown split is recommended because each CRD's markers sit
  next to its type) and the order of method declarations.
- Receiver variable names; bodies of the helper methods as long as B5–B12 hold.
- The order of `init` functions / registration calls.
- Nothing else: type and field declarations, tags, markers and doc comments are not free (see B1).

## Notes

- Some comments say "EDIT THIS FILE! THIS IS SCAFFOLDING FOR YOU TO OWN!"; they are kubebuilder
  scaffolding leftovers. They are copied like every other comment so generated output does not drift.
- The deprecated `CommitStatusKey()` helpers are tracked for removal in v1.0 (#1465).
- Original behaviour: two markers read `+kubebuilder:object:root:false` (colon instead of `=`, in
  `clusterscmprovider_types.go` and `scmprovider_types.go`). controller-gen ignores them; copy them as is.
- Original behaviour: `DependentsSuccessfulCommitStatus` and its List use `omitzero` (not `omitempty`) on
  `metadata` and `status`, unlike every other kind. Keep the tags; they only affect JSON encoding of zero values.
