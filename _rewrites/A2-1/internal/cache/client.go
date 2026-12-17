// Package cache builds the controller-runtime cache and client options used by the controller
// manager: instance-id label partitioning of cached objects and trimming of cached Secrets.
package cache

import (
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions returns the manager client options: read-your-writes consistency for cached reads
// and cache-backed unstructured reads (so out-of-tree kinds are filtered by DefaultLabelSelector).
func ClientOptions() client.Options {
	return client.Options{
		Cache: &client.CacheOptions{
			EnableReadYourWritesConsistency: ptr.To(true),
			Unstructured:                    true,
		},
	}
}
