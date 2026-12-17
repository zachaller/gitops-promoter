package scmserver

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"time"
)

// maxRequestRecords is how many request records the log keeps.
const maxRequestRecords = 20000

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

// requestState carries per-request facts the pipeline records.
type requestState struct {
	principal string
	fault     bool
	git       bool
}

// statusWriter records the status code written to an http.ResponseWriter.
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
}

func (sw *statusWriter) WriteHeader(code int) {
	if sw.status == 0 {
		sw.status = code
	}
	sw.ResponseWriter.WriteHeader(code)
}

func (sw *statusWriter) Write(b []byte) (int, error) {
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	return sw.ResponseWriter.Write(b) //nolint:wrapcheck // pass-through writer
}

// Flush implements http.Flusher.
func (sw *statusWriter) Flush() {
	if f, ok := sw.ResponseWriter.(http.Flusher); ok {
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		f.Flush()
	}
}

// Hijack implements http.Hijacker.
func (sw *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := sw.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	sw.hijacked = true
	return h.Hijack() //nolint:wrapcheck // pass-through
}

// Unwrap returns the wrapped writer, for http.ResponseController.
func (sw *statusWriter) Unwrap() http.ResponseWriter { return sw.ResponseWriter }

// recordRequest appends rec to the request log.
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
