// Package ordercommitstatusgate resolves a PromotionStrategy's ordering gate (spec.orderCommitStatusRef) to the
// commit status key it publishes.
package ordercommitstatusgate

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Resolve returns the spec.key of the gate referenced by ps.Spec.OrderCommitStatusRef, after checking that the gate
// points back at ps. mapper may be nil. Resolve never writes to the cluster.
func Resolve(ctx context.Context, c client.Client, mapper meta.RESTMapper, ps *promoterv1alpha1.PromotionStrategy) (string, error) {
	ref := ps.Spec.OrderCommitStatusRef.WithDefaults()
	if ref.Name == "" {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name is required", ps.Name)
	}

	if ref.Group == promoterv1alpha1.DefaultOrderCommitStatusGroup && ref.Kind == promoterv1alpha1.DefaultOrderCommitStatusKind {
		return resolveInTree(ctx, c, ps, ref)
	}
	return resolveOutOfTree(ctx, c, mapper, ps, ref)
}

// resolveInTree reads the built-in DependentsSuccessfulCommitStatus gate with a typed Get, so the typed
// (instance-id partitioned) informer serves it.
func resolveInTree(ctx context.Context, c client.Client, ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef) (string, error) {
	var gate promoterv1alpha1.DependentsSuccessfulCommitStatus
	if err := c.Get(ctx, client.ObjectKey{Namespace: ps.Namespace, Name: ref.Name}, &gate); err != nil {
		if k8serrors.IsNotFound(err) {
			return "", notFoundError(ps, ref)
		}
		return "", fmt.Errorf("failed to get %s/%s %q for PromotionStrategy %q: %w", ref.Group, ref.Kind, ref.Name, ps.Name, err)
	}
	return validate(ps, ref, gate.Spec.Key, gate.Spec.PromotionStrategyRef.Name)
}

// resolveOutOfTree reads an out-of-tree gate as unstructured, trying each candidate version until one is found.
func resolveOutOfTree(ctx context.Context, c client.Client, mapper meta.RESTMapper, ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef) (string, error) {
	gk := ref.GroupKind()

	var lastErr error
	for _, gvk := range candidateGVKs(mapper, gk) {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		err := c.Get(ctx, client.ObjectKey{Namespace: ps.Namespace, Name: ref.Name}, obj)
		if err != nil {
			if k8serrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				lastErr = err
				continue
			}
			return "", fmt.Errorf("failed to get %s %q for PromotionStrategy %q: %w", gvk, ref.Name, ps.Name, err)
		}

		key, _, err := unstructured.NestedString(obj.Object, "spec", "key")
		if err != nil {
			return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q: failed to read spec.key: %w", ps.Name, ref.Name, err)
		}
		psRef, _, err := unstructured.NestedString(obj.Object, "spec", "promotionStrategyRef", "name")
		if err != nil {
			return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q: failed to read spec.promotionStrategyRef.name: %w", ps.Name, ref.Name, err)
		}
		return validate(ps, ref, key, psRef)
	}

	if lastErr != nil && meta.IsNoMatchError(lastErr) && !k8serrors.IsNotFound(lastErr) {
		return "", fmt.Errorf("no API resource found for ordering gate %s: %w", gk.String(), lastErr)
	}
	return "", notFoundError(ps, ref)
}

// validate checks the gate's key and back-reference and returns the key.
func validate(ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef, key, psRef string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q points to %s/%s with an empty spec.key", ps.Name, ref.Name, ref.Group, ref.Kind)
	}
	if psRef != ps.Name {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q points to %s/%s whose promotionStrategyRef.name is %q", ps.Name, ref.Name, ref.Group, ref.Kind, psRef)
	}
	return key, nil
}

// notFoundError is a fresh error (the NotFound cause is deliberately not wrapped).
func notFoundError(ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef) error {
	return fmt.Errorf("PromotionStrategy %q references %s/%s %q via orderCommitStatusRef, but it was not found", ps.Name, ref.Group, ref.Kind, ref.Name)
}
