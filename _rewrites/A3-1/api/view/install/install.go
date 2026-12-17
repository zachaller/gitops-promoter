// Package install registers the view aggregation API (the single v1alpha1
// version) into a scheme.
package install

import (
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"

	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
)

// Install registers the view API group (v1alpha1) into the given scheme.
func Install(scheme *runtime.Scheme) {
	utilruntime.Must(viewv1alpha1.AddToScheme(scheme))
	utilruntime.Must(scheme.SetVersionPriority(viewv1alpha1.SchemeGroupVersion))
}
