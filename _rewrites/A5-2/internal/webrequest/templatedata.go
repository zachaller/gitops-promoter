package webrequest

import (
	"context"
	"errors"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// ErrHTTPResponseRequiredWhenTriggerFires is returned by a simulator HTTPEXecutor when the trigger fires
// but no mock response was provided.
var ErrHTTPResponseRequiredWhenTriggerFires = errors.New("HTTPResponse is required when the trigger fires (fill in a mock response, or craft inputs so the trigger does not fire)")

// TemplateData is the data for Go templates (URL, method, headers, body, description, URL) and, via
// triggerExprData / successWhenExprData, for expressions.
type TemplateData struct {
	NamespaceMetadata      NamespaceMetadata
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	TriggerOutput          map[string]any // last persisted trigger.when.output result
	ResponseOutput         map[string]any // last persisted trigger.response.output result
	SuccessOutput          map[string]any // last persisted success.when.output result
	TriggerVariables       map[string]any // trigger.when.variables result this reconcile (nil if unset)
	SuccessVariables       map[string]any // success.when.variables result this reconcile (nil if unset)
	HTTPRequestVariables   map[string]any // httpRequest.httpRequestVariables result (nil if unset)
	Branch                 string         // environment branch being processed ("" for the shared promotionstrategy request)
	Phase                  string         // previous phase for expressions; current phase for CommitStatus templates
}

// NamespaceMetadata holds the WRCS namespace's labels and annotations.
type NamespaceMetadata struct {
	Labels      map[string]string
	Annotations map[string]string
}

// HTTPResponse is the raw HTTP response, exposed to expressions as Response.
type HTTPResponse struct {
	Body       any
	Headers    map[string][]string
	StatusCode int
}

// HTTPEXecutor performs the HTTP round-trip (render, auth, transport) for td.
type HTTPEXecutor interface {
	Execute(ctx context.Context, wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) (HTTPResponse, error)
}

// CommitStatusEmitter creates or updates one CommitStatus per environment per reconcile.
type CommitStatusEmitter interface {
	EmitCommitStatus(
		ctx context.Context,
		wrcs *promoterv1alpha1.WebRequestCommitStatus,
		repositoryRefName, branch, sha string,
		phase promoterv1alpha1.CommitStatusPhase,
		td TemplateData,
	) (*promoterv1alpha1.CommitStatus, error)
}

// triggerExprData returns the expression environment for trigger.when (variables, expression, output).
func (td TemplateData) triggerExprData() map[string]any {
	return map[string]any{
		"Branch":                 td.Branch,
		"Phase":                  td.Phase,
		"PromotionStrategy":      td.PromotionStrategy,
		"WebRequestCommitStatus": td.WebRequestCommitStatus,
		"TriggerOutput":          td.TriggerOutput,
		"ResponseOutput":         td.ResponseOutput,
		"SuccessOutput":          td.SuccessOutput,
		"NamespaceMetadata":      td.NamespaceMetadata,
	}
}

// successWhenExprData returns the expression environment for success.when: the trigger env plus Response.
func successWhenExprData(td TemplateData, resp *HTTPResponse) map[string]any {
	env := td.triggerExprData()
	if resp != nil {
		env["Response"] = responseToExprValue(*resp)
	} else {
		env["Response"] = nil
	}
	return env
}

// responseToExprValue converts resp into the map exposed to expressions as Response.
func responseToExprValue(resp HTTPResponse) map[string]any {
	return map[string]any{
		"StatusCode": resp.StatusCode,
		"Body":       resp.Body,
		"Headers":    resp.Headers,
	}
}
