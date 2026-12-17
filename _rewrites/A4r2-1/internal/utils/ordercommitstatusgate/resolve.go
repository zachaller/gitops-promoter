// Package ordercommitstatusgate resolves a PromotionStrategy's ordering gate (spec.orderCommitStatusRef)
// to the commit status key it publishes.
package ordercommitstatusgate

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Resolve returns the spec.key of the gate referenced by ps.Spec.OrderCommitStatusRef.
// The in-tree DependentsSuccessfulCommitStatus is read with a typed Get; any other group/kind is read as
// unstructured, trying the versions known to mapper (which may be nil) or a fallback version list.
// Resolve never writes to the cluster.
func Resolve(ctx context.Context, c client.Client, mapper meta.RESTMapper, ps *promoterv1alpha1.PromotionStrategy) (string, error) {
	ref := ps.Spec.OrderCommitStatusRef.WithDefaults()
	if ref.Name == "" {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name is required", ps.Name)
	}

	key := client.ObjectKey{Namespace: ps.Namespace, Name: ref.Name}

	if ref.Group == promoterv1alpha1.DefaultOrderCommitStatusGroup && ref.Kind == promoterv1alpha1.DefaultOrderCommitStatusKind {
		var gate promoterv1alpha1.DependentsSuccessfulCommitStatus
		if err := c.Get(ctx, key, &gate); err != nil {
			if apierrors.IsNotFound(err) {
				return "", notFoundError(ps, ref)
			}
			return "", fmt.Errorf("failed to get %s/%s %q for PromotionStrategy %q: %w", ref.Group, ref.Kind, ref.Name, ps.Name, err)
		}
		return validate(ps, ref, gate.Spec.Key, gate.Spec.PromotionStrategyRef.Name)
	}

	var lastErr error
	for _, gvk := range candidateGVKs(mapper, ref.GroupKind()) {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := c.Get(ctx, key, obj); err != nil {
			if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
				lastErr = err
				continue
			}
			return "", fmt.Errorf("failed to get %s %q for PromotionStrategy %q: %w", gvk.String(), ref.Name, ps.Name, err)
		}

		gateKey, _, err := unstructured.NestedString(obj.Object, "spec", "key")
		if err != nil {
			return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q: failed to read spec.key: %w", ps.Name, ref.Name, err)
		}
		psRef, _, err := unstructured.NestedString(obj.Object, "spec", "promotionStrategyRef", "name")
		if err != nil {
			return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q: failed to read spec.promotionStrategyRef.name: %w", ps.Name, ref.Name, err)
		}
		return validate(ps, ref, gateKey, psRef)
	}

	switch {
	case lastErr == nil, apierrors.IsNotFound(lastErr):
		return "", notFoundError(ps, ref)
	case meta.IsNoMatchError(lastErr):
		return "", fmt.Errorf("no API resource found for ordering gate %s: %w", ref.GroupKind().String(), lastErr)
	default:
		return "", notFoundError(ps, ref)
	}
}

// notFoundError is a fresh error (the NotFound cause is intentionally not wrapped).
func notFoundError(ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef) error {
	return fmt.Errorf("PromotionStrategy %q references %s/%s %q via orderCommitStatusRef, but it was not found",
		ps.Name, ref.Group, ref.Kind, ref.Name)
}

// validate checks the gate's key and back-reference and returns the key.
func validate(ps *promoterv1alpha1.PromotionStrategy, ref promoterv1alpha1.OrderCommitStatusRef, key, psRef string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q points to %s/%s with an empty spec.key",
			ps.Name, ref.Name, ref.Group, ref.Kind)
	}
	if psRef != ps.Name {
		return "", fmt.Errorf("PromotionStrategy %q orderCommitStatusRef.name %q points to %s/%s whose promotionStrategyRef.name is %q",
			ps.Name, ref.Name, ref.Group, ref.Kind, psRef)
	}
	return key, nil
}
