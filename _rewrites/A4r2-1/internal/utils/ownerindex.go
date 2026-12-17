package utils

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ControllerOwnerUIDField is the cache field index mapping an object to the UID of its controller
// owner reference.
const ControllerOwnerUIDField = ".metadata.ownerReferences.controllerUID"

// ControllerOwnerUIDIndexValues is the client.IndexerFunc for ControllerOwnerUIDField. It returns the UID of
// the object's controller owner reference, or nil when there is none.
func ControllerOwnerUIDIndexValues(obj client.Object) []string {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.UID == "" {
		return nil
	}
	return []string{string(ref.UID)}
}

// ownerIndexKey identifies one (indexer, object type) registration.
type ownerIndexKey struct {
	indexer client.FieldIndexer
	objType reflect.Type
}

var (
	ownerIndexMu         sync.Mutex
	ownerIndexRegistered = map[ownerIndexKey]struct{}{}
)

// RegisterControllerOwnerUIDFieldIndex registers ControllerOwnerUIDField for obj's type on indexer, at most once
// per (indexer, type) pair, so several controllers can request the same index on one manager.
func RegisterControllerOwnerUIDFieldIndex(ctx context.Context, indexer client.FieldIndexer, obj client.Object) error {
	objType := reflect.TypeOf(obj)

	register := func() error {
		if err := indexer.IndexField(ctx, obj, ControllerOwnerUIDField, ControllerOwnerUIDIndexValues); err != nil {
			return fmt.Errorf("failed to set field index %s for %s: %w", ControllerOwnerUIDField, objType, err)
		}
		return nil
	}

	if indexer == nil || !reflect.ValueOf(indexer).Comparable() {
		return register()
	}

	key := ownerIndexKey{indexer: indexer, objType: objType}

	ownerIndexMu.Lock()
	defer ownerIndexMu.Unlock()
	if _, ok := ownerIndexRegistered[key]; ok {
		return nil
	}
	if err := register(); err != nil {
		return err
	}
	ownerIndexRegistered[key] = struct{}{}
	return nil
}
