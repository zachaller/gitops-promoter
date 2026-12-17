package scmserver

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"time"
)

// RequestRecord is one provider request in the request log.
type RequestRecord struct {
	Time       time.Time `json:"time"`
	Provider   Provider  `json:"provider"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Query      string    `json:"query,omitempty"`
	Principal  string    `json:"principal,omitempty"`
	Duration   Duration  `json:"duration"`
	StatusCode int       `json:"statusCode"`
	Fault      bool      `json:"fault,omitempty"`
	Git        bool      `json:"git,omitempty"`
}

// maxRequestRecords is how many records the request log keeps.
const maxRequestRecords = 20000

// recordRequest appends a record, keeping the newest maxRequestRecords.
func (s *Server) recordRequest(rec RequestRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, rec)
	if over := len(s.requests) - maxRequestRecords; over > 0 {
		s.requests = append([]RequestRecord(nil), s.requests[over:]...)
	}
}

// Requests returns a copy of the request log, oldest first.
func (s *Server) Requests() []RequestRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]RequestRecord{}, s.requests...)
}

// clearRequests empties the request log.
func (s *Server) clearRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// requestState carries per-request facts recorded in the request log.
type requestState struct {
	principal string
	fault     bool
	git       bool
}

// statusWriter records the response status.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b) //nolint:wrapcheck // pass-through writer
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking is not supported")
	}
	return hj.Hijack() //nolint:wrapcheck // pass-through writer
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
