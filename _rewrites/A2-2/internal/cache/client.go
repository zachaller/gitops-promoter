// Package cache builds the controller-runtime cache and client options used by the controller manager.
package cache

import (
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions returns manager client options: cached reads wait for the manager's own writes, and
// unstructured Get/List go through the (instance-id filtered) cache.
func ClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			EnableReadYourWritesConsistency: ptr.To(true),
			Unstructured:                    true,
		},
	}
}
