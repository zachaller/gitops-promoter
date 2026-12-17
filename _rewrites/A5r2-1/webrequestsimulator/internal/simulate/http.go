package simulate

import (
	"context"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// simulatorHTTPResponseToWeb converts a mock entry's Response into a webrequest.HTTPResponse.
func simulatorHTTPResponseToWeb(m simulatortypes.HTTPResponse) webrequest.HTTPResponse {
	return webrequest.HTTPResponse{
		StatusCode: m.Response.StatusCode,
		Body:       m.Response.Body,
		Headers:    m.Response.Headers,
	}
}

// newResolveFromSliceByBranch returns a resolver yielding the first entry whose Branch equals the
// requested branch, or nil when there is none (environments context).
func newResolveFromSliceByBranch(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error) {
	return func(branch string) (*webrequest.HTTPResponse, error) {
		for _, entry := range entries {
			if entry.Branch == branch {
				resp := simulatorHTTPResponseToWeb(entry)
				return &resp, nil
			}
		}
		return nil, nil
	}
}

// newResolveFromSliceFirst returns a resolver yielding entries[0] regardless of the branch, or nil when
// entries is empty (promotionstrategy context).
func newResolveFromSliceFirst(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error) {
	return func(string) (*webrequest.HTTPResponse, error) {
		if len(entries) == 0 {
			return nil, nil
		}
		resp := simulatorHTTPResponseToWeb(entries[0])
		return &resp, nil
	}
}

// mockHTTPEXecutor implements webrequest.HTTPEXecutor, recording each Execute as a RenderedRequest and
// answering with a caller-supplied response.
type mockHTTPEXecutor struct {
	resolve  func(branch string) (*webrequest.HTTPResponse, error)
	rendered []simulatortypes.RenderedRequest
}

var _ webrequest.HTTPEXecutor = (*mockHTTPEXecutor)(nil)

// newMockHTTPEXecutor returns an executor that answers requests via resolve.
func newMockHTTPEXecutor(resolve func(branch string) (*webrequest.HTTPResponse, error)) *mockHTTPEXecutor {
	return &mockHTTPEXecutor{resolve: resolve}
}

// Execute records the already-rendered request and returns the mock response for its branch.
func (e *mockHTTPEXecutor) Execute(_ context.Context, _ *promoterv1alpha1.WebRequestCommitStatus, rendered webrequest.RenderedHTTPRequest) (webrequest.HTTPResponse, error) {
	e.rendered = append(e.rendered, simulatortypes.RenderedRequest{
		Branch:  rendered.Branch,
		Method:  rendered.Method,
		URL:     rendered.URL,
		Headers: rendered.Headers,
		Body:    rendered.Body,
	})
	resp, err := e.resolve(rendered.Branch)
	if err != nil {
		return webrequest.HTTPResponse{}, err
	}
	if resp == nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("branch %q: %w", rendered.Branch, webrequest.ErrHTTPResponseRequiredWhenTriggerFires)
	}
	return *resp, nil
}

// Rendered returns the requests recorded so far (nil when no request ran).
func (e *mockHTTPEXecutor) Rendered() []simulatortypes.RenderedRequest {
	return e.rendered
}
