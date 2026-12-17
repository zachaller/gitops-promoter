package scmserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const contentTypeJSON = "application/json; charset=utf-8"

// writeJSON writes v as a JSON response.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		body = []byte(fmt.Sprintf(`{"message":%q}`, err.Error()))
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", contentTypeJSON)
	writeRaw(w, status, body)
}

// writeRaw writes body verbatim with a Content-Length.
func writeRaw(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeEmpty writes a response without a body.
func writeEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// writeProviderError writes the provider-native error body for status and msg.
func writeProviderError(w http.ResponseWriter, p Provider, status int, msg string) {
	switch p {
	case AzureDevOps:
		writeAzureError(w, status, msg, "")
	case BitbucketDataCenter:
		writeBBDCError(w, status, msg, "", nil)
	default:
		writeJSON(w, status, providerErrorBody(p, status, msg))
	}
}

func providerErrorBody(p Provider, status int, msg string) any {
	switch p {
	case GitHub:
		return map[string]any{
			"message":           msg,
			"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
			"status":            strconv.Itoa(status),
		}
	case GitLab:
		return map[string]any{"message": msg}
	case AzureDevOps:
		return azureErrorBody(msg, "")
	case BitbucketCloud:
		return map[string]any{"type": "error", "error": map[string]any{"message": msg}}
	case Gitea, Forgejo:
		return map[string]any{"message": msg, "url": "/api/swagger"}
	case BitbucketDataCenter:
		return bbdcErrorBody(msg, "", nil)
	default:
		return map[string]any{"message": msg}
	}
}

func azureErrorBody(msg, typeKey string) map[string]any {
	if typeKey == "" {
		typeKey = "VssServiceException"
	}
	return map[string]any{
		"$id":            "1",
		"innerException": nil,
		"message":        msg,
		"typeName":       "Microsoft.VisualStudio.Services.Common." + typeKey + ", Microsoft.VisualStudio.Services.Common",
		"typeKey":        typeKey,
		"errorCode":      0,
		"eventId":        3000,
	}
}

// writeAzureError writes an Azure DevOps error with an optional type key.
func writeAzureError(w http.ResponseWriter, status int, msg, typeKey string) {
	writeJSON(w, status, azureErrorBody(msg, typeKey))
}

// writeBitbucketError writes a Bitbucket Cloud error with optional field errors.
func writeBitbucketError(w http.ResponseWriter, status int, msg string, fields map[string]any) {
	e := map[string]any{"message": msg}
	if len(fields) > 0 {
		e["fields"] = fields
	}
	writeJSON(w, status, map[string]any{"type": "error", "error": e})
}

func bbdcErrorBody(msg, exception string, extra map[string]any) map[string]any {
	e := map[string]any{"context": nil, "message": msg, "exceptionName": nil}
	if exception != "" {
		e["exceptionName"] = exception
	}
	for k, v := range extra {
		e[k] = v
	}
	return map[string]any{"errors": []any{e}}
}

// writeBBDCError writes a Bitbucket Data Center error with an exception name and extra fields.
func writeBBDCError(w http.ResponseWriter, status int, msg, exception string, extra map[string]any) {
	writeJSON(w, status, bbdcErrorBody(msg, exception, extra))
}

// errEmptyBody is returned by readJSON for a request without a body.
var errEmptyBody = errors.New("empty body")

// readJSON decodes the request body into v. An empty body leaves v unchanged and returns errEmptyBody.
func readJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return errEmptyBody
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errEmptyBody
	}
	if err := json.Unmarshal(data, v); err != nil {
		return err //nolint:wrapcheck // the message is shown to clients
	}
	return nil
}

// decodeBody decodes a REST body, writing the provider's 400 when it is not JSON. An empty body is allowed.
func decodeBody(w http.ResponseWriter, r *http.Request, p Provider, v any) bool {
	err := readJSON(r, v)
	if err == nil || errors.Is(err, errEmptyBody) {
		return true
	}
	writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
	return false
}

// rawFields decodes a JSON object body into a map of raw fields (nil for an empty body).
func rawFields(w http.ResponseWriter, r *http.Request, p Provider) (map[string]json.RawMessage, bool) {
	fields := map[string]json.RawMessage{}
	if !decodeBody(w, r, p, &fields) {
		return nil, false
	}
	return fields, true
}

// Timestamp formatting per provider. A zero time renders as JSON null.

func timeOrNil(t time.Time, layout string) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(layout)
}

func timePtrOrNil(t *time.Time, layout string) any {
	if t == nil {
		return nil
	}
	return timeOrNil(*t, layout)
}

const (
	layoutGitHub    = time.RFC3339
	layoutGitLab    = "2006-01-02T15:04:05.000Z"
	layoutAzure     = "2006-01-02T15:04:05.0000000Z"
	layoutBitbucket = "2006-01-02T15:04:05.000000+00:00"
	layoutBBDCHook  = "2006-01-02T15:04:05-0700"
)

// epochMillis renders t as epoch milliseconds, or null when zero.
func epochMillis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func epochMillisPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return epochMillis(*t)
}

// baseURL returns the scheme and host of r for URLs in REST responses.
func baseURL(r *http.Request) string {
	return "https://" + r.Host
}

// queryInt parses an integer query parameter, returning def when absent or invalid.
func queryInt(r *http.Request, name string, def int) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
