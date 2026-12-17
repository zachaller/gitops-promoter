package webrequest

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// TemplateData is the data for Go templates (URL, method, headers, body, description, CommitStatus URL)
// and, via triggerExprData / successWhenExprData, for expressions. Field names are user-facing
// (templates use {{ .Branch }}, {{ index .HTTPRequestVariables "k" }} …).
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

// RenderedHTTPRequest is a fully rendered HTTP request (diagnostics / executor input).
type RenderedHTTPRequest struct {
	Branch  string
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}

// allowedHTTPMethods lists the HTTP methods a WebRequestCommitStatus may use, in order.
var allowedHTTPMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

// triggerExprData returns the expression environment for trigger.when.variables, trigger.when.expression
// and trigger.when.output.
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

// responseExprValue converts an HTTPResponse into the value exposed to expressions as Response.
func responseExprValue(resp HTTPResponse) map[string]any {
	return map[string]any{
		"StatusCode": resp.StatusCode,
		"Body":       resp.Body,
		"Headers":    resp.Headers,
	}
}

// successWhenExprData returns the expression environment for success.when (variables, expression and
// output): triggerExprData plus Response (nil when no request was made this reconcile).
func successWhenExprData(td TemplateData, resp *HTTPResponse) map[string]any {
	data := td.triggerExprData()
	if resp != nil {
		data["Response"] = responseExprValue(*resp)
	} else {
		data["Response"] = nil
	}
	return data
}

// httpRequestVariablesExprData returns the expression environment for httpRequest.httpRequestVariables.
func httpRequestVariablesExprData(td TemplateData) map[string]any {
	data := td.triggerExprData()
	data["TriggerVariables"] = td.TriggerVariables
	data["urlValuesEncode"] = urlValuesEncode
	return data
}

// urlValuesEncode encodes params as a URL query string (keys sorted, values formatted with fmt.Sprint).
func urlValuesEncode(params map[string]any) string {
	vals := url.Values{}
	for k, v := range params {
		vals.Set(k, fmt.Sprint(v))
	}
	return vals.Encode()
}

// BuildRenderedHTTPRequestFromTemplates renders spec.httpRequest (method, URL, body and headers) with td.
func BuildRenderedHTTPRequestFromTemplates(wrcs *promoterv1alpha1.WebRequestCommitStatus, td TemplateData) (RenderedHTTPRequest, error) {
	spec := wrcs.Spec.HTTPRequest

	method := spec.Method
	if spec.MethodTemplate != "" {
		rendered, err := utils.RenderStringTemplate(spec.MethodTemplate, td)
		if err != nil {
			return RenderedHTTPRequest{}, fmt.Errorf("failed to render method template: %w", err)
		}
		method = strings.ToUpper(strings.TrimSpace(rendered))
	}
	if !slices.Contains(allowedHTTPMethods, method) {
		return RenderedHTTPRequest{}, fmt.Errorf("invalid HTTP method %q (must be one of %s)", method, strings.Join(allowedHTTPMethods, ", "))
	}

	renderedURL, err := utils.RenderStringTemplate(spec.URLTemplate, td)
	if err != nil {
		return RenderedHTTPRequest{}, fmt.Errorf("failed to render URL template: %w", err)
	}

	var body string
	if spec.BodyTemplate != "" {
		body, err = utils.RenderStringTemplate(spec.BodyTemplate, td)
		if err != nil {
			return RenderedHTTPRequest{}, fmt.Errorf("failed to render body template: %w", err)
		}
	}

	var headers map[string]string
	if len(spec.HeaderTemplates) > 0 {
		headers = make(map[string]string, len(spec.HeaderTemplates))
		names := make([]string, 0, len(spec.HeaderTemplates))
		for name := range spec.HeaderTemplates {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			value, err := utils.RenderStringTemplate(spec.HeaderTemplates[name], td)
			if err != nil {
				return RenderedHTTPRequest{}, fmt.Errorf("failed to render header template %q: %w", name, err)
			}
			headers[name] = value
		}
	}

	return RenderedHTTPRequest{
		Branch:  td.Branch,
		Method:  method,
		URL:     renderedURL,
		Headers: headers,
		Body:    body,
	}, nil
}
