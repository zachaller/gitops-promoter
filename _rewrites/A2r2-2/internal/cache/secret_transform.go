/*
Copyright 2026.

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

package cache

import (
	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
	"github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth"
)

// githubAppPrivateKeySecretKey is the Secret data key holding a GitHub App private key.
const githubAppPrivateKeySecretKey = "githubAppPrivateKey"

// allowedSecretDataKeys are the Secret data keys the promoter reads; every other key is dropped from
// the cached copy of a Secret.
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
// Secret ByObject entry.
func SecretDataTransformForTest() toolscache.TransformFunc {
	return newSecretDataTransform()
}

// newSecretDataTransform returns a transform that strips managed fields and trims Secret data to the
// credential keys the promoter reads.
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
				filtered = make(map[string][]byte)
			}
			filtered[k] = v
		}
		secret.Data = filtered
		secret.StringData = nil
		return secret, nil
	}
}
