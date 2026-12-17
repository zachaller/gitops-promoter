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

const jsonContentType = "application/json; charset=utf-8"

// writeJSON writes v as a JSON response with Content-Type and Content-Length.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		buf.Reset()
		fmt.Fprintf(&buf, `{"message":%q}`, err.Error())
		status = http.StatusInternalServerError
	}
	body := bytes.TrimRight(buf.Bytes(), "\n")
	writeRaw(w, status, jsonContentType, body)
}

// writeRaw writes body with the given content type (unless already set) and Content-Length.
func writeRaw(w http.ResponseWriter, status int, contentType string, body []byte) {
	h := w.Header()
	if h.Get("Content-Type") == "" && contentType != "" {
		h.Set("Content-Type", contentType)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeText writes a plain-text response.
func writeText(w http.ResponseWriter, status int, text string) {
	writeRaw(w, status, "text/plain; charset=utf-8", []byte(text))
}

// writeEmpty writes a response without a body.
func writeEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// writeProviderError writes the provider-native error body for status and msg.
func writeProviderError(w http.ResponseWriter, p Provider, status int, msg string) {
	writeProviderErrorExtra(w, p, status, msg, nil)
}

// writeProviderErrorExtra writes a provider-native error. extra adds fields: for Azure DevOps "typeKey"; for
// Bitbucket Cloud "fields"; for Bitbucket Data Center "exceptionName" (nil for JSON null) and any extra fields.
func writeProviderErrorExtra(w http.ResponseWriter, p Provider, status int, msg string, extra map[string]any) {
	switch p {
	case GitHub:
		body := map[string]any{
			"message":           msg,
			"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
			"status":            strconv.Itoa(status),
		}
		for k, v := range extra {
			body[k] = v
		}
		writeJSON(w, status, body)
	case GitLab:
		writeJSON(w, status, map[string]any{"message": msg})
	case AzureDevOps:
		typeKey := "VssServiceException"
		if tk, ok := extra["typeKey"].(string); ok && tk != "" {
			typeKey = tk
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
	case BitbucketCloud:
		errObj := map[string]any{"message": msg}
		if f, ok := extra["fields"]; ok {
			errObj["fields"] = f
		}
		writeJSON(w, status, map[string]any{"type": "error", "error": errObj})
	case Gitea, Forgejo:
		writeJSON(w, status, map[string]any{"message": msg, "url": "/api/swagger"})
	case BitbucketDataCenter:
		entry := map[string]any{"context": nil, "message": msg, "exceptionName": nil}
		for k, v := range extra {
			entry[k] = v
		}
		writeJSON(w, status, map[string]any{"errors": []any{entry}})
	default:
		writeJSON(w, status, map[string]any{"message": msg})
	}
}

// readBody reads a request body (up to 64 MiB).
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return b, nil
}

// decodeJSONBody decodes the request body into v. An empty body leaves v unchanged. On a decode error it writes
// the provider's 400 "Problems parsing JSON" error and returns false.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, p Provider, v any) bool {
	b, err := readBody(r)
	if err != nil {
		writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return false
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return true
	}
	if err := json.Unmarshal(b, v); err != nil {
		writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
		return false
	}
	return true
}

// Timestamp formats.
const (
	gitlabTimeFormat    = "2006-01-02T15:04:05.000Z"
	azureTimeFormat     = "2006-01-02T15:04:05.0000000Z"
	bitbucketTimeFormat = "2006-01-02T15:04:05.000000+00:00"
	bbdcWebhookTime     = "2006-01-02T15:04:05-0700"
)

// ts formats t for provider p; a zero time is JSON null.
func ts(p Provider, t time.Time) any {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	switch p {
	case GitLab:
		return t.Format(gitlabTimeFormat)
	case AzureDevOps:
		return t.Format(azureTimeFormat)
	case BitbucketCloud:
		return t.Format(bitbucketTimeFormat)
	case BitbucketDataCenter:
		return t.UnixMilli()
	default:
		return t.Format(time.RFC3339)
	}
}

// tsPtr formats an optional time.
func tsPtr(p Provider, t *time.Time) any {
	if t == nil {
		return nil
	}
	return ts(p, *t)
}

// baseURLFromRequest returns https://<Host> of r.
func baseURLFromRequest(r *http.Request) string {
	return "https://" + r.Host
}
