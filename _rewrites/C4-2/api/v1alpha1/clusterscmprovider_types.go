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
func (s *ClusterScmProvider) GetConditions() *[]metav1.Condition {
	return &s.Status.Conditions
}

// SetObservedGeneration records the object generation that produced the current status.
func (s *ClusterScmProvider) SetObservedGeneration(generation int64) {
	s.Status.ObservedGeneration = generation
}

// SetStatusInstanceID records the instance-id label mirrored into status on each reconcile attempt.
func (s *ClusterScmProvider) SetStatusInstanceID(v *string) {
	s.Status.InstanceID = v
}

// +kubebuilder:object:root=true

// ClusterScmProviderList contains a list of ClusterScmProvider.
type ClusterScmProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterScmProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &ClusterScmProvider{}, &ClusterScmProviderList{})
		return nil
	})
}

// +kubebuilder:object:root:false
// +kubebuilder:object:generate:false
var _ GenericScmProvider = &ClusterScmProvider{}

// GetSpec returns the spec of the cluster-scoped SCM provider.
func (s *ClusterScmProvider) GetSpec() *ClusterScmProviderSpec {
	return &s.Spec
}
