package simulate

import (
	"context"
	"fmt"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/webrequest"
	"github.com/argoproj-labs/gitops-promoter/webrequestsimulator/simulatortypes"
)

// simulatorHTTPResponseToWeb converts a simulator mock entry into a webrequest.HTTPResponse.
func simulatorHTTPResponseToWeb(m simulatortypes.HTTPResponse) webrequest.HTTPResponse {
	return webrequest.HTTPResponse{
		StatusCode: m.Response.StatusCode,
		Body:       m.Response.Body,
		Headers:    m.Response.Headers,
	}
}

// newResolveFromSliceByBranch returns a resolver yielding the first entry whose Branch matches, or nil.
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

// newResolveFromSliceFirst returns a resolver that always yields entries[0] (ignoring the branch), or nil
// when entries is empty.
func newResolveFromSliceFirst(entries []simulatortypes.HTTPResponse) func(branch string) (*webrequest.HTTPResponse, error) {
	return func(string) (*webrequest.HTTPResponse, error) {
		if len(entries) == 0 {
			return nil, nil
		}
		resp := simulatorHTTPResponseToWeb(entries[0])
		return &resp, nil
	}
}

// mockHTTPEXecutor implements webrequest.HTTPEXecutor, recording each Execute as a RenderedRequest.
type mockHTTPEXecutor struct {
	resolve  func(branch string) (*webrequest.HTTPResponse, error)
	rendered []simulatortypes.RenderedRequest
}

// newMockHTTPEXecutor returns an executor answering with responses from resolve.
func newMockHTTPEXecutor(resolve func(branch string) (*webrequest.HTTPResponse, error)) *mockHTTPEXecutor {
	return &mockHTTPEXecutor{resolve: resolve}
}

// Execute renders the request, records it, and returns the mock response for td.Branch.
func (e *mockHTTPEXecutor) Execute(_ context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td webrequest.TemplateData) (webrequest.HTTPResponse, error) {
	req, err := webrequest.BuildRenderedHTTPRequestFromTemplates(wrcs, td)
	if err != nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("failed to render HTTP request templates: %w", err)
	}
	e.rendered = append(e.rendered, simulatortypes.RenderedRequest{
		Branch:  req.Branch,
		Method:  req.Method,
		URL:     req.URL,
		Headers: req.Headers,
		Body:    req.Body,
	})

	resp, err := e.resolve(td.Branch)
	if err != nil {
		return webrequest.HTTPResponse{}, err
	}
	if resp == nil {
		return webrequest.HTTPResponse{}, fmt.Errorf("branch %q: %w", td.Branch, webrequest.ErrHTTPResponseRequiredWhenTriggerFires)
	}
	return *resp, nil
}

// Rendered returns the requests recorded so far (nil when none ran).
func (e *mockHTTPEXecutor) Rendered() []simulatortypes.RenderedRequest {
	return e.rendered
}
