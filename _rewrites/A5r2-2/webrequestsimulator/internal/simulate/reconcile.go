package simulate

import (
	"context"
	"errors"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// Args carries everything Simulate needs; the parent maps simulatortypes.Input here.
type Args struct {
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	NamespaceMetadata      webrequest.NamespaceMetadata
	HTTPResponses          []simulatortypes.HTTPResponse
}

// Simulate runs one reconcile against args using args.HTTPResponses instead of real HTTP (B1–B4).
// Safe for concurrent use.
func Simulate(ctx context.Context, args Args) (*simulatortypes.Result, error) {
	if args.WebRequestCommitStatus == nil {
		return nil, errors.New("WebRequestCommitStatus is required")
	}
	if args.PromotionStrategy == nil {
		return nil, errors.New("PromotionStrategy is required")
	}

	wrcs := &promoterv1alpha1.WebRequestCommitStatus{}
	args.WebRequestCommitStatus.DeepCopyInto(wrcs)
	ps := args.PromotionStrategy

	psContext := wrcs.Spec.Mode.Context == promoterv1alpha1.ContextPromotionStrategy

	var resolve func(branch string) (*webrequest.HTTPResponse, error)
	if psContext {
		resolve = newResolveFromSliceFirst(args.HTTPResponses)
	} else {
		resolve = newResolveFromSliceByBranch(args.HTTPResponses)
	}

	exec := newMockHTTPEXecutor(resolve)
	wr := webrequest.NewReconciler(exec, simulatedCommitEmitter{})

	var (
		commitStatuses []*promoterv1alpha1.CommitStatus
		err            error
	)
	if psContext {
		commitStatuses, _, err = wr.ReconcileWebRequestCommitStatusPromotionStrategy(ctx, wrcs, ps, args.NamespaceMetadata)
		if err != nil {
			return nil, fmt.Errorf("simulate promotionstrategy reconcile: %w", err)
		}
	} else {
		commitStatuses, _, err = wr.ReconcileWebRequestCommitStatusEnvironments(ctx, wrcs, ps, args.NamespaceMetadata)
		if err != nil {
			return nil, fmt.Errorf("simulate environments reconcile: %w", err)
		}
	}

	return &simulatortypes.Result{
		Status:           wrcs.Status,
		RenderedRequests: exec.Rendered(),
		CommitStatuses:   commitStatuses,
	}, nil
}
