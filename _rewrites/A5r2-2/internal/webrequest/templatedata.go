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

// triggerExprData builds the expression environment used for trigger.when.variables,
// trigger.when.expression and trigger.when.output (B1).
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

// successWhenExprData is triggerExprData plus Response (B2).
func successWhenExprData(td TemplateData, resp *HTTPResponse) map[string]any {
	env := td.triggerExprData()
	if resp != nil {
		env["Response"] = responseExprValue(*resp)
	} else {
		env["Response"] = nil
	}
	return env
}

// httpRequestVariablesExprData is triggerExprData plus TriggerVariables and urlValuesEncode (B3).
func httpRequestVariablesExprData(td TemplateData) map[string]any {
	env := td.triggerExprData()
	env["TriggerVariables"] = td.TriggerVariables
	env["urlValuesEncode"] = urlValuesEncode
	return env
}

// responseExprValue is the expression view of an HTTP response.
func responseExprValue(resp HTTPResponse) map[string]any {
	return map[string]any{
		"StatusCode": resp.StatusCode,
		"Body":       resp.Body,
		"Headers":    resp.Headers,
	}
}

// urlValuesEncode encodes params as a URL query string with sorted keys (B13).
func urlValuesEncode(params map[string]any) string {
	vals := url.Values{}
	for k, v := range params {
		vals.Set(k, fmt.Sprint(v))
	}
	return vals.Encode()
}
