// Package cache builds the controller-runtime cache and client options used by the controller manager.
package cache

import (
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions returns manager client options: read-your-own-writes consistency for cached reads and
// cached unstructured Get/List (so out-of-tree gate kinds are filtered by the default label selector).
func ClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			EnableReadYourWritesConsistency: ptr.To(true),
			Unstructured:                    true,
		},
	}
}
