package webrequestsimulator

import (
	"context"
	"fmt"

	"github.com/argoproj-labs/gitops-promoter/internal/settings"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/internal/simulate"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// Simulate runs one WebRequestCommitStatus reconcile against the supplied Input, using
// Input.HTTPResponses in place of any real HTTP call (B1–B3). Safe for concurrent use.
func Simulate(ctx context.Context, in simulatortypes.Input) (*simulatortypes.Result, error) {
	// The simulator has no ControllerConfiguration; behave as if no controller instance-id is configured.
	_ = settings.SetControllerInstanceIDForTest(nil)

	result, err := simulate.Simulate(ctx, simulate.Args{
		WebRequestCommitStatus: in.WebRequestCommitStatus,
		PromotionStrategy:      in.PromotionStrategy,
		NamespaceMetadata: webrequest.NamespaceMetadata{
			Labels:      in.NamespaceMetadata.Labels,
			Annotations: in.NamespaceMetadata.Annotations,
		},
		HTTPResponses: in.HTTPResponses,
	})
	if err != nil {
		return nil, fmt.Errorf("simulate: %w", err)
	}
	return result, nil
}
