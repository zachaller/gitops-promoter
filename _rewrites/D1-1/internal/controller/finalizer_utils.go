/*
Copyright 2025.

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

package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"

	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// patchSecretFinalizers applies mutate to a copy of secret and, when mutate reports a change, sends a
// JSON merge patch with optimistic locking. A merge patch is used instead of Update because the
// manager cache strips Secret data; an Update from a cached Secret would erase its keys.
func patchSecretFinalizers(ctx context.Context, c client.Client, secret *v1.Secret, mutate func(*v1.Secret) bool) error {
	original := secret.DeepCopy()
	updated := secret.DeepCopy()
	if !mutate(updated) {
		return nil
	}
	//nolint:wrapcheck // callers wrap with context
	return c.Patch(ctx, updated, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

// ensureSecretFinalizerForProvider adds finalizer to the Secret secretNamespace/secretName so that it
// cannot be deleted while a provider references it.
func ensureSecretFinalizerForProvider(ctx context.Context, c client.Client, secretNamespace string, secretName string, finalizer string) error {
	var secret v1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: secretNamespace, Name: secretName}, &secret); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get Secret: %w", err)
	}

	if !secret.DeletionTimestamp.IsZero() {
		return nil
	}

	if err := patchSecretFinalizers(ctx, c, &secret, func(s *v1.Secret) bool {
		return controllerutil.AddFinalizer(s, finalizer)
	}); err != nil {
		return fmt.Errorf("failed to add finalizer to Secret: %w", err)
	}
	return nil
}

// removeSecretFinalizerForProvider removes finalizer from the Secret secretNamespace/secretName unless
// checkOtherProviders reports that another provider still references it.
func removeSecretFinalizerForProvider(ctx context.Context, c client.Client, secretNamespace string, secretName string, finalizer string, checkOtherProviders func() (bool, error)) error {
	var secret v1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: secretNamespace, Name: secretName}, &secret); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get Secret: %w", err)
	}

	if !controllerutil.ContainsFinalizer(&secret, finalizer) {
		return nil
	}

	inUse, err := checkOtherProviders()
	if err != nil {
		return fmt.Errorf("failed to check for other providers: %w", err)
	}
	if inUse {
		return nil
	}

	if err := patchSecretFinalizers(ctx, c, &secret, func(s *v1.Secret) bool {
		return controllerutil.RemoveFinalizer(s, finalizer)
	}); err != nil {
		return fmt.Errorf("failed to remove finalizer from Secret: %w", err)
	}
	return nil
}

// removeUnreferencedSecretFinalizers removes finalizer from every Secret in secretNamespace whose name
// is not marked as referenced. Failures are collected so one stuck Secret does not block the others.
func removeUnreferencedSecretFinalizers(ctx context.Context, c client.Client, secretNamespace string, finalizer string, referenced map[string]bool) error {
	logger := log.FromContext(ctx)

	var secrets v1.SecretList
	if err := c.List(ctx, &secrets, client.InNamespace(secretNamespace)); err != nil {
		return fmt.Errorf("failed to list Secrets: %w", err)
	}

	var errs []error
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		if referenced[secret.Name] {
			continue
		}
		if !controllerutil.ContainsFinalizer(secret, finalizer) {
			continue
		}
		if err := removeSecretFinalizerForProvider(ctx, c, secretNamespace, secret.Name, finalizer, func() (bool, error) {
			return false, nil
		}); err != nil {
			logger.Error(err, "failed to remove finalizer from unreferenced Secret",
				"secret", secret.Name, "namespace", secretNamespace, "finalizer", finalizer)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// formatDependentResourceError builds the message reported when deletion of obj is blocked by
// dependents. dependents must be non-empty and sorted.
func formatDependentResourceError(obj client.Object, resourceType string, dependents []string) string {
	resourceID := resourceType + " " + obj.GetName()
	if ns := obj.GetNamespace(); ns != "" {
		resourceID = resourceType + " " + ns + "/" + obj.GetName()
	}
	if len(dependents) == 1 {
		return fmt.Sprintf("%s still has dependent resource: %s", resourceID, dependents[0])
	}
	return fmt.Sprintf("%s still has dependent resource %s and %d more", resourceID, dependents[0], len(dependents)-1)
}

// handleResourceFinalizerWithDependencies manages finalizer on obj. While obj is live it ensures the
// finalizer is present. Once obj is being deleted it removes the finalizer only when checkDependencies
// reports no dependents. deleted is true when obj is being deleted and carried the finalizer.
func handleResourceFinalizerWithDependencies(ctx context.Context, c client.Client, recorder events.EventRecorder, obj client.Object, finalizer string, resourceType string, checkDependencies func() ([]string, error)) (deleted bool, err error) {
	if obj.GetDeletionTimestamp().IsZero() {
		if !controllerutil.AddFinalizer(obj, finalizer) {
			return false, nil
		}
		if err := c.Update(ctx, obj); err != nil {
			return false, fmt.Errorf("failed to add finalizer: %w", err)
		}
		return false, nil
	}

	if !controllerutil.ContainsFinalizer(obj, finalizer) {
		return false, nil
	}

	dependents, err := checkDependencies()
	if err != nil {
		return false, fmt.Errorf("failed to check for dependent resources: %w", err)
	}

	gauge := metrics.FinalizerDependentCount
	if len(dependents) > 0 {
		sorted := append([]string(nil), dependents...)
		sort.Strings(sorted)
		msg := formatDependentResourceError(obj, resourceType, sorted)
		recorder.Eventf(obj, nil, "Warning", "DeletionBlocked", "Deletion", msg)
		gauge.WithLabelValues(resourceType, obj.GetName(), obj.GetNamespace()).Set(float64(len(sorted)))
		return true, errors.New(msg)
	}

	controllerutil.RemoveFinalizer(obj, finalizer)
	if err := c.Update(ctx, obj); err != nil {
		return true, fmt.Errorf("failed to remove finalizer: %w", err)
	}
	gauge.DeleteLabelValues(resourceType, obj.GetName(), obj.GetNamespace())
	return true, nil
}

// ensureControllerInstanceIDStable fails when the controller instance ID recorded in the
// ControllerConfiguration drifted since this process started.
func ensureControllerInstanceIDStable(ctx context.Context, settingsMgr *settings.Manager) error {
	if err := settingsMgr.EnsureInstanceIDStable(ctx); err != nil {
		return fmt.Errorf("controller instance ID is not stable: %w", err)
	}
	return nil
}
