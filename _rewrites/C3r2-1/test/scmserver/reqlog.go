package scmserver

import (
	"time"
)

// maxRequestRecords is how many request records the log keeps.
const maxRequestRecords = 20000

// RequestRecord describes one request a provider listener served.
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

// recordRequest appends rec to the request log, keeping the newest maxRequestRecords.
func (s *Server) recordRequest(rec RequestRecord) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.reqLog = append(s.reqLog, rec)
	if over := len(s.reqLog) - maxRequestRecords; over > 0 {
		s.reqLog = append([]RequestRecord(nil), s.reqLog[over:]...)
	}
}

// Requests returns a copy of the request log, oldest first.
func (s *Server) Requests() []RequestRecord {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	return append([]RequestRecord{}, s.reqLog...)
}

// clearRequests empties the request log.
func (s *Server) clearRequests() {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	s.reqLog = nil
}
