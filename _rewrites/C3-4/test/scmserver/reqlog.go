package scmserver

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"time"
)

// maxRequestRecords bounds the request log.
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

// Requests returns a copy of the request log, oldest first.
func (s *Server) Requests() []RequestRecord {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	out := make([]RequestRecord, len(s.reqlog))
	copy(out, s.reqlog)
	return out
}

// clearRequests empties the request log.
func (s *Server) clearRequests() {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.reqlog = nil
}

func (s *Server) recordRequest(rec RequestRecord) {
	s.logMu.Lock()
	s.reqlog = append(s.reqlog, rec)
	if n := len(s.reqlog); n > maxRequestRecords {
		s.reqlog = append([]RequestRecord(nil), s.reqlog[n-maxRequestRecords:]...)
	}
	s.logMu.Unlock()
	s.logger.Debug("provider request", "provider", rec.Provider, "method", rec.Method, "path", rec.Path,
		"status", rec.StatusCode, "duration", rec.Duration.Duration, "principal", rec.Principal)
}

// requestInfo carries per-request facts that end up in the request log.
type requestInfo struct {
	principal string
	fault     bool
	git       bool
}

// statusRecorder records the status code written to a ResponseWriter.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	hijacked    bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b) //nolint:wrapcheck // pass-through writer
}

// Flush supports streaming responses (git http-backend).
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack supports dropping connections.
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("connection cannot be hijacked")
	}
	r.hijacked = true
	return hj.Hijack() //nolint:wrapcheck // pass-through
}

func (r *statusRecorder) code() int {
	if !r.wroteHeader {
		if r.hijacked {
			return 0
		}
		return http.StatusOK
	}
	return r.status
}
