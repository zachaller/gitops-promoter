package simulate

import (
	"context"
	"encoding/json"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// simulatorHTTPResponseToWeb converts a mock entry into the engine's HTTPResponse (B3).
// A string body that holds valid JSON is decoded, as the controller does for real response bodies;
// any other body is passed through unchanged.
func simulatorHTTPResponseToWeb(m simulatortypes.HTTPResponse) webrequest.HTTPResponse {
	body := m.Response.Body
	if s, ok := body.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err == nil {
			body = parsed
		}
	}
	return webrequest.HTTPResponse{
		StatusCode: m.Response.StatusCode,
		Body:       body,
		Headers:    m.Response.Headers,
	}
}

// newResolveFromSliceByBranch resolves the first entry whose Branch matches (environments context, B3).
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

// newResolveFromSliceFirst always resolves entries[0], ignoring the branch (promotionstrategy context, B3).
func newResolveFromSliceFirst(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error) {
	return func(_ string) (*webrequest.HTTPResponse, error) {
		if len(entries) == 0 {
			return nil, nil
		}
		resp := simulatorHTTPResponseToWeb(entries[0])
		return &resp, nil
	}
}

// mockHTTPEXecutor implements webrequest.HTTPEXecutor, recording each Execute as a RenderedRequest (B5).
type mockHTTPEXecutor struct {
	resolve  func(branch string) (*webrequest.HTTPResponse, error)
	rendered []simulatortypes.RenderedRequest
}

func newMockHTTPEXecutor(resolve func(branch string) (*webrequest.HTTPResponse, error)) *mockHTTPEXecutor {
	return &mockHTTPEXecutor{resolve: resolve}
}

// Execute records the already-rendered request and returns the resolved mock response (B5).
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

// Rendered returns the requests recorded so far (nil when none ran).
func (e *mockHTTPEXecutor) Rendered() []simulatortypes.RenderedRequest {
	return e.rendered
}
