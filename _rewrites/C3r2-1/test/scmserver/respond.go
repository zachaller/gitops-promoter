package scmserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const contentTypeJSON = "application/json; charset=utf-8"

// writeJSON writes v as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		data = []byte(`{"message":"internal error encoding response"}`)
		status = http.StatusInternalServerError
	}
	writeRawJSON(w, status, data)
}

// writeRawJSON writes already encoded JSON.
func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", contentTypeJSON)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// writeEmpty writes a response without a body.
func writeEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// writeText writes a plain text response.
func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(text)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

// writeProviderError writes msg in provider p's native error envelope.
func writeProviderError(w http.ResponseWriter, p Provider, status int, msg string) {
	switch p {
	case GitHub:
		writeGitHubError(w, status, msg, nil)
	case GitLab:
		writeJSON(w, status, map[string]any{"message": msg})
	case AzureDevOps:
		writeAzureError(w, status, msg, "")
	case BitbucketCloud:
		writeBitbucketError(w, status, msg, nil)
	case Gitea, Forgejo:
		writeJSON(w, status, map[string]any{"message": msg, "url": "/api/swagger"})
	case BitbucketDataCenter:
		writeBBDCError(w, status, msg, "", nil)
	default:
		writeText(w, status, msg)
	}
}

// writeGitHubError writes a GitHub error, optionally with an errors array.
func writeGitHubError(w http.ResponseWriter, status int, msg string, errs []map[string]any) {
	body := map[string]any{
		"message":           msg,
		"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
		"status":            strconv.Itoa(status),
	}
	if len(errs) > 0 {
		body["errors"] = errs
	}
	writeJSON(w, status, body)
}

// writeAzureError writes an Azure DevOps error with the given type key (default VssServiceException).
func writeAzureError(w http.ResponseWriter, status int, msg, typeKey string) {
	if typeKey == "" {
		typeKey = "VssServiceException"
	}
	writeJSON(w, status, map[string]any{
		"$id":            "1",
		"innerException": nil,
		"message":        msg,
		"typeName":       "Microsoft.VisualStudio.Services.Common." + typeKey + ", Microsoft.VisualStudio.Services.Common",
		"typeKey":        typeKey,
		"errorCode":      0,
		"eventId":        3000,
	})
}

// writeBitbucketError writes a Bitbucket Cloud error, optionally with field errors.
func writeBitbucketError(w http.ResponseWriter, status int, msg string, fields map[string]any) {
	e := map[string]any{"message": msg}
	if len(fields) > 0 {
		e["fields"] = fields
	}
	writeJSON(w, status, map[string]any{"type": "error", "error": e})
}

// writeBBDCError writes a Bitbucket Data Center error. An empty exception name is written as null.
func writeBBDCError(w http.ResponseWriter, status int, msg, exception string, extra map[string]any) {
	e := map[string]any{"context": nil, "message": msg, "exceptionName": nil}
	if exception != "" {
		e["exceptionName"] = exception
	}
	for k, v := range extra {
		e[k] = v
	}
	writeJSON(w, status, map[string]any{"errors": []any{e}})
}

// readBody reads the request body.
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return data, nil
}

// decodeJSONBody decodes the request body into v. An empty body leaves v unchanged. It writes the provider's
// 400 "Problems parsing JSON" error and returns false when the body is not valid JSON.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, p Provider, v any) bool {
	data, err := readBody(r)
	if err != nil {
		writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return false
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return true
	}
	if err := json.Unmarshal(data, v); err != nil {
		writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return false
	}
	return true
}

// Timestamp layouts per provider.
const (
	layoutGitLab         = "2006-01-02T15:04:05.000Z"
	layoutAzure          = "2006-01-02T15:04:05.0000000Z"
	layoutBitbucket      = "2006-01-02T15:04:05.000000+00:00"
	layoutBBDCWebhookDay = "2006-01-02T15:04:05-0700"
)

// providerTime renders t in provider p's timestamp format; a zero time is nil (JSON null).
func providerTime(p Provider, t time.Time) any {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	switch p {
	case GitLab:
		return t.Format(layoutGitLab)
	case AzureDevOps:
		return t.Format(layoutAzure)
	case BitbucketCloud:
		return t.Format(layoutBitbucket)
	case BitbucketDataCenter:
		return t.UnixMilli()
	default:
		return t.Format(time.RFC3339)
	}
}

// providerTimePtr is providerTime for an optional time.
func providerTimePtr(p Provider, t *time.Time) any {
	if t == nil {
		return nil
	}
	return providerTime(p, *t)
}
