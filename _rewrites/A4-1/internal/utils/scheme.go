package utils

import (
	"sync"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/types/argocd"
)

var (
	schemeOnce sync.Once
	scheme     *runtime.Scheme
)

// GetScheme returns the lazily built process-wide scheme with the Kubernetes built-in types, the promoter
// API types and the Argo CD types registered. Every call returns the same pointer.
func GetScheme() *runtime.Scheme {
	schemeOnce.Do(func() {
		s := runtime.NewScheme()
		utilruntime.Must(clientgoscheme.AddToScheme(s))
		utilruntime.Must(promoterv1alpha1.AddToScheme(s))
		utilruntime.Must(argocd.AddToScheme(s))
		scheme = s
	})
	return scheme
}
