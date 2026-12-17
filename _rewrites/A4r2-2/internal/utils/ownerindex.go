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

// ControllerOwnerUIDIndexValues is the client.IndexerFunc for ControllerOwnerUIDField.
func ControllerOwnerUIDIndexValues(obj client.Object) []string {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.UID == "" {
		return nil
	}
	return []string{string(ref.UID)}
}

// ownerIndexRegistration identifies an (indexer, object type) pair whose index is already registered.
type ownerIndexRegistration struct {
	indexer any
	objType reflect.Type
}

var (
	ownerIndexMu         sync.Mutex
	ownerIndexRegistered = map[ownerIndexRegistration]struct{}{}
)

// RegisterControllerOwnerUIDFieldIndex registers ControllerOwnerUIDField for obj's type on indexer,
// at most once per (indexer, type) pair.
func RegisterControllerOwnerUIDFieldIndex(ctx context.Context, indexer client.FieldIndexer, obj client.Object) error {
	objType := reflect.TypeOf(obj)

	if indexer == nil || !reflect.ValueOf(indexer).Comparable() {
		return indexControllerOwnerUID(ctx, indexer, obj)
	}

	key := ownerIndexRegistration{indexer: indexer, objType: objType}

	ownerIndexMu.Lock()
	defer ownerIndexMu.Unlock()

	if _, ok := ownerIndexRegistered[key]; ok {
		return nil
	}
	if err := indexControllerOwnerUID(ctx, indexer, obj); err != nil {
		return err
	}
	ownerIndexRegistered[key] = struct{}{}
	return nil
}

func indexControllerOwnerUID(ctx context.Context, indexer client.FieldIndexer, obj client.Object) error {
	if err := indexer.IndexField(ctx, obj, ControllerOwnerUIDField, ControllerOwnerUIDIndexValues); err != nil {
		return fmt.Errorf("failed to set field index %s for %T: %w", ControllerOwnerUIDField, obj, err)
	}
	return nil
}
