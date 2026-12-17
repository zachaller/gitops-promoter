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

// obj is a JSON object under construction.
type obj = map[string]any

const jsonContentType = "application/json; charset=utf-8"

// writeJSON writes v as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		data = []byte(`{"message":"internal error encoding the response"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", jsonContentType)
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

// writeProviderError writes the provider-native error body for status and msg.
func writeProviderError(w http.ResponseWriter, p Provider, status int, msg string) {
	switch p {
	case GitHub:
		writeJSON(w, status, obj{
			"message":           msg,
			"documentation_url": "https://docs.github.com/enterprise-server@3.14/rest",
			"status":            strconv.Itoa(status),
		})
	case GitLab:
		writeJSON(w, status, obj{"message": msg})
	case AzureDevOps:
		writeAzureError(w, status, msg, "")
	case BitbucketCloud:
		writeBitbucketError(w, status, msg, nil)
	case Gitea, Forgejo:
		writeJSON(w, status, obj{"message": msg, "url": "/api/swagger"})
	case BitbucketDataCenter:
		writeBBDCError(w, status, msg, "", nil)
	default:
		writeJSON(w, status, obj{"message": msg})
	}
}

// writeAzureError writes an Azure DevOps error with the given typeKey (default VssServiceException).
func writeAzureError(w http.ResponseWriter, status int, msg, typeKey string) {
	if typeKey == "" {
		typeKey = "VssServiceException"
	}
	writeJSON(w, status, obj{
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
func writeBitbucketError(w http.ResponseWriter, status int, msg string, fields map[string][]string) {
	e := obj{"message": msg}
	if len(fields) > 0 {
		e["fields"] = fields
	}
	writeJSON(w, status, obj{"type": "error", "error": e})
}

// writeBBDCError writes a Bitbucket Data Center error with an exception name and extra fields.
func writeBBDCError(w http.ResponseWriter, status int, msg, exception string, extra obj) {
	e := obj{"context": nil, "message": msg, "exceptionName": nil}
	if exception != "" {
		e["exceptionName"] = exception
	}
	for k, v := range extra {
		e[k] = v
	}
	writeJSON(w, status, obj{"errors": []any{e}})
}

// errEmptyBody is returned by decodeJSON for an empty request body.
var errEmptyBody = errors.New("empty body")

// readBody reads the request body (at most 32 MiB).
func readBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	return data, nil
}

// decodeJSON decodes the request body into v. An empty body leaves v untouched and returns errEmptyBody.
func decodeJSON(r *http.Request, v any) error {
	data, err := readBody(r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errEmptyBody
	}
	if err := json.Unmarshal(data, v); err != nil {
		return err //nolint:wrapcheck // reported verbatim to the client
	}
	return nil
}

// decodeProviderBody decodes a REST body, writing the provider's 400 when it is not JSON. An empty body is allowed.
func decodeProviderBody(w http.ResponseWriter, r *http.Request, p Provider, v any) bool {
	err := decodeJSON(r, v)
	if err == nil || errors.Is(err, errEmptyBody) {
		return true
	}
	writeProviderError(w, p, http.StatusBadRequest, "Problems parsing JSON: "+err.Error())
	return false
}

// rawFields decodes a JSON object body into raw fields so handlers can tell absent from empty.
func rawFields(data []byte) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(data)) == 0 {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

// fmtTime renders t in the provider's timestamp format; a zero time is null.
func fmtTime(p Provider, t time.Time) any {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	switch p {
	case GitLab:
		return t.Format("2006-01-02T15:04:05.000Z")
	case AzureDevOps:
		return t.Format("2006-01-02T15:04:05.0000000Z")
	case BitbucketCloud:
		return t.Format("2006-01-02T15:04:05.000000+00:00")
	case BitbucketDataCenter:
		return t.UnixMilli()
	default:
		return t.Format(time.RFC3339)
	}
}

// fmtTimePtr renders an optional time.
func fmtTimePtr(p Provider, t *time.Time) any {
	if t == nil {
		return nil
	}
	return fmtTime(p, *t)
}

// requestBase returns "https://<Host>" for URLs generated while answering r.
func requestBase(r *http.Request) string {
	return "https://" + r.Host
}

func itoa(n int) string { return strconv.Itoa(n) }

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
