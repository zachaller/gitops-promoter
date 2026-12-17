package webrequest

import (
	"fmt"
	"net/url"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// TemplateData is the data for Go templates (URL, method, headers, body, description, URL) and, via
// triggerExprData / successWhenExprData, for expressions. Field names are user-facing (templates use
// {{ .Branch }}, {{ index .HTTPRequestVariables "k" }} …).
type TemplateData struct {
	NamespaceMetadata      NamespaceMetadata
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	// TriggerOutput is the last persisted trigger.when.output result.
	TriggerOutput map[string]any
	// ResponseOutput is the last persisted trigger.response.output result.
	ResponseOutput map[string]any
	// SuccessOutput is the last persisted success.when.output result.
	SuccessOutput map[string]any
	// TriggerVariables is the trigger.when.variables result of this reconcile (nil if unset).
	TriggerVariables map[string]any
	// SuccessVariables is the success.when.variables result of this reconcile (nil if unset).
	SuccessVariables map[string]any
	// HTTPRequestVariables is the httpRequest.httpRequestVariables result (nil if unset).
	HTTPRequestVariables map[string]any
	// Branch is the environment branch being processed ("" for the shared promotionstrategy request).
	Branch string
	// Phase is the previous phase for expressions and the current phase for CommitStatus templates.
	Phase string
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

// triggerExprData returns the expression environment used for trigger.when.variables,
// trigger.when.expression and trigger.when.output.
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

// responseExprValue converts an HTTPResponse into the map exposed to expressions as Response.
func responseExprValue(resp HTTPResponse) map[string]any {
	return map[string]any{
		"StatusCode": resp.StatusCode,
		"Body":       resp.Body,
		"Headers":    resp.Headers,
	}
}

// successWhenExprData returns the trigger expression environment plus Response (nil when resp is nil).
func successWhenExprData(td TemplateData, resp *HTTPResponse) map[string]any {
	env := td.triggerExprData()
	if resp != nil {
		env["Response"] = responseExprValue(*resp)
	} else {
		env["Response"] = nil
	}
	return env
}

// httpRequestVariablesExprData returns the environment used for httpRequest.httpRequestVariables.
func httpRequestVariablesExprData(td TemplateData) map[string]any {
	env := td.triggerExprData()
	env["TriggerVariables"] = td.TriggerVariables
	env["urlValuesEncode"] = urlValuesEncode
	return env
}

// urlValuesEncode encodes params as a URL query string (keys sorted, values formatted with fmt.Sprint).
func urlValuesEncode(params map[string]any) string {
	vals := url.Values{}
	for k, v := range params {
		vals.Set(k, fmt.Sprint(v))
	}
	return vals.Encode()
}
