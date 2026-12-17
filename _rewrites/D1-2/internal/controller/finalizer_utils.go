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
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/argoproj-labs/gitops-promoter/internal/metrics"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// patchSecretFinalizers applies mutate to a copy of secret and, when mutate reports a change, sends the
// difference as a JSON merge patch with optimistic locking. Update is never used: the manager cache strips
// Secret data, so an Update from a cached object would erase the Secret's keys.
func patchSecretFinalizers(ctx context.Context, c client.Client, secret *v1.Secret, mutate func(*v1.Secret) bool) error {
	original := secret.DeepCopy()
	if !mutate(secret) {
		return nil
	}
	return c.Patch(ctx, secret, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})) //nolint:wrapcheck // callers wrap
}

// ensureSecretFinalizerForProvider adds finalizer to the Secret secretNamespace/secretName referenced by an
// SCM provider. Missing or terminating Secrets are ignored.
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

// removeUnreferencedSecretFinalizers removes finalizer from every Secret in secretNamespace that is not
// marked as referenced. Failures are collected and joined; processing continues past them.
func removeUnreferencedSecretFinalizers(ctx context.Context, c client.Client, secretNamespace string, finalizer string, referenced map[string]bool) error {
	logger := logf.FromContext(ctx)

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
			errs = append(errs, fmt.Errorf("secret %s/%s: %w", secretNamespace, secret.Name, err))
		}
	}
	return errors.Join(errs...)
}

// formatDependentResourceError builds the message explaining why deletion of obj is blocked. dependents must be
// non-empty and sorted.
func formatDependentResourceError(obj client.Object, resourceType string, dependents []string) string {
	id := fmt.Sprintf("%s %s", resourceType, obj.GetName())
	if ns := obj.GetNamespace(); ns != "" {
		id = fmt.Sprintf("%s %s/%s", resourceType, ns, obj.GetName())
	}
	if len(dependents) == 1 {
		return fmt.Sprintf("%s still has dependent resource: %s", id, dependents[0])
	}
	return fmt.Sprintf("%s still has dependent resource %s and %d more", id, dependents[0], len(dependents)-1)
}

// handleResourceFinalizerWithDependencies manages finalizer on obj. While obj is live it ensures the finalizer
// is present. While obj is being deleted it removes the finalizer only when checkDependencies returns no
// dependents. deleted reports whether obj is being deleted (and the caller should stop reconciling).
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

	gauge := []string{resourceType, obj.GetName(), obj.GetNamespace()}

	if len(dependents) > 0 {
		sorted := append([]string(nil), dependents...)
		sort.Strings(sorted)
		msg := formatDependentResourceError(obj, resourceType, sorted)
		recorder.Eventf(obj, nil, "Warning", "DeletionBlocked", "Deletion", msg)
		metrics.FinalizerDependentCount.WithLabelValues(gauge...).Set(float64(len(sorted)))
		return true, errors.New(msg)
	}

	controllerutil.RemoveFinalizer(obj, finalizer)
	if err := c.Update(ctx, obj); err != nil {
		return true, fmt.Errorf("failed to remove finalizer: %w", err)
	}
	metrics.FinalizerDependentCount.DeleteLabelValues(gauge...)
	return true, nil
}

// ensureControllerInstanceIDStable fails when the live controller instance ID no longer matches the one the
// process started with.
func ensureControllerInstanceIDStable(ctx context.Context, settingsMgr *settings.Manager) error {
	if err := settingsMgr.EnsureInstanceIDStable(ctx); err != nil {
		return fmt.Errorf("controller instance ID is not stable: %w", err)
	}
	return nil
}
