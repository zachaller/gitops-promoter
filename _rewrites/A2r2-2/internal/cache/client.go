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

// Package cache builds the controller-runtime cache and client options used by the controller
// manager: instance-id partitioning of cached objects and in-cache trimming of Secrets.
package cache

import (
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ClientOptions returns the manager client options.
//
// Read-your-own-writes consistency makes cached reads issued after a write wait until the informer has
// observed that write. Unstructured makes unstructured Get/List go through the cache, so out-of-tree
// kinds are filtered by the instance-id DefaultLabelSelector like typed ones.
func ClientOptions() client.Options {
	readYourWrites := true
	return client.Options{
		Cache: &client.CacheOptions{
			EnableReadYourWritesConsistency: &readYourWrites,
			Unstructured:                    true,
		},
	}
}
