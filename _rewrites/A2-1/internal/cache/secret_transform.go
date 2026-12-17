package cache

import (
	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth"
	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
)

// githubAppPrivateKeySecretKey is the Secret key holding a GitHub App private key.
const githubAppPrivateKeySecretKey = "githubAppPrivateKey"

// allowedSecretDataKeys are the Secret data keys the promoter reads; everything else is dropped
// from the cache.
var allowedSecretDataKeys = map[string]struct{}{
	httpauth.UsernameKey:          {},
	httpauth.PasswordKey:          {},
	httpauth.TokenKey:             {},
	httpauth.ClientIDKey:          {},
	httpauth.ClientSecretKey:      {},
	httpauth.TLSCertKey:           {},
	httpauth.TLSKeyKey:            {},
	httpauth.TLSCAKey:             {},
	constants.KubeconfigSecretKey: {},
	githubAppPrivateKeySecretKey:  {},
}

// SecretDataTransformForTest returns a new Secret data transform, identical to the one installed
// on the Secret ByObject entry.
func SecretDataTransformForTest() toolscache.TransformFunc {
	return newSecretDataTransform()
}

// newSecretDataTransform strips managed fields and drops Secret data keys the promoter never reads.
func newSecretDataTransform() toolscache.TransformFunc {
	stripManagedFields := ctrlcache.TransformStripManagedFields()
	return func(in any) (any, error) {
		obj, err := stripManagedFields(in)
		if err != nil {
			return nil, err
		}
		secret, ok := obj.(*corev1.Secret)
		if !ok {
			return obj, nil
		}
		if len(secret.Data) == 0 && len(secret.StringData) == 0 {
			return secret, nil
		}

		var filtered map[string][]byte
		for k, v := range secret.Data {
			if _, keep := allowedSecretDataKeys[k]; !keep {
				continue
			}
			if filtered == nil {
				filtered = make(map[string][]byte)
			}
			filtered[k] = v
		}
		secret.Data = filtered
		secret.StringData = nil
		return secret, nil
	}
}
