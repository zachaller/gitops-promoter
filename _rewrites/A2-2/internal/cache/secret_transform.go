package cache

import (
	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth"
)

// githubAppPrivateKeySecretKey is the Secret key holding a GitHub App private key.
const githubAppPrivateKeySecretKey = "githubAppPrivateKey"

// allowedSecretDataKeys are the Secret data keys the promoter reads; every other key is dropped in cache.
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

// SecretDataTransformForTest returns a new Secret data transform, identical to the one installed on the
// Secret cache entry.
func SecretDataTransformForTest() toolscache.TransformFunc {
	return newSecretDataTransform()
}

// newSecretDataTransform strips managed fields and trims Secret data to the credential keys the promoter reads.
func newSecretDataTransform() toolscache.TransformFunc {
	stripManagedFields := ctrlcache.TransformStripManagedFields()
	return func(in any) (any, error) {
		out, err := stripManagedFields(in)
		if err != nil {
			return out, err
		}
		secret, ok := out.(*corev1.Secret)
		if !ok {
			return out, nil
		}
		if len(secret.Data) == 0 && len(secret.StringData) == 0 {
			return secret, nil
		}
		var filtered map[string][]byte
		for k, v := range secret.Data {
			if _, allowed := allowedSecretDataKeys[k]; !allowed {
				continue
			}
			if filtered == nil {
				filtered = make(map[string][]byte, len(allowedSecretDataKeys))
			}
			filtered[k] = v
		}
		secret.Data = filtered
		secret.StringData = nil
		return secret, nil
	}
}
