package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// EnqueueCommitStatusGatesForPromotionStrategy lists GateList objects in ps.Namespace whose
// PromotionStrategyRefField index equals ps.Name and returns one request per item.
func EnqueueCommitStatusGatesForPromotionStrategy[
	GateList any,
	GateListPtr interface {
		*GateList
		client.ObjectList
	},
](ctx context.Context, c client.Client, ps *promoterv1alpha1.PromotionStrategy) []reconcile.Request {
	logger := logf.FromContext(ctx)

	list := GateListPtr(new(GateList))
	if err := c.List(ctx, list,
		client.InNamespace(ps.Namespace),
		client.MatchingFields{PromotionStrategyRefField: ps.Name},
	); err != nil {
		logger.Error(err, "failed to list commit status gates for PromotionStrategy",
			"listType", list, "promotionStrategy", client.ObjectKeyFromObject(ps))
		return nil
	}

	items, err := meta.ExtractList(list)
	if err != nil {
		logger.Error(err, "failed to extract commit status gate list items",
			"listType", list, "promotionStrategy", client.ObjectKeyFromObject(ps))
		return nil
	}

	requests := make([]reconcile.Request, 0, len(items))
	for _, item := range items {
		obj, ok := item.(client.Object)
		if !ok {
			continue
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	}
	return requests
}

// CommitStatusGatePromotionStrategyWatchHandler is used as
// Watches(&PromotionStrategy{}, CommitStatusGatePromotionStrategyWatchHandler[XCommitStatusList](r.Client)).
func CommitStatusGatePromotionStrategyWatchHandler[
	GateList any,
	GateListPtr interface {
		*GateList
		client.ObjectList
	},
](c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		ps, ok := obj.(*promoterv1alpha1.PromotionStrategy)
		if !ok {
			return nil
		}
		return EnqueueCommitStatusGatesForPromotionStrategy[GateList, GateListPtr](ctx, c, ps)
	})
}
