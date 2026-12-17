package scmserver

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// NoFaultHeader exempts a request from every fault rule.
const NoFaultHeader = "X-Scmserver-No-Fault"

// FaultRule makes matching provider requests fail, slow down or drop.
type FaultRule struct {
	pathRe      *regexp.Regexp    // compiled Path (unexported)
	Headers     map[string]string `json:"headers,omitempty"`
	Provider    Provider          `json:"provider,omitempty"` // empty = any
	Method      string            `json:"method,omitempty"`   // empty = any
	Path        string            `json:"path,omitempty"`     // regexp matched (unanchored) against URL path
	Body        string            `json:"body,omitempty"`
	Message     string            `json:"message,omitempty"`
	Delay       Duration          `json:"delay"`
	ID          int64             `json:"id"`
	Status      int               `json:"status,omitempty"`
	Times       int               `json:"times,omitempty"` // 0 = unlimited
	Hits        int               `json:"hits"`
	Probability float64           `json:"probability,omitempty"` // 0 = always
	Drop        bool              `json:"drop,omitempty"`
}

// AddFault compiles and appends a fault rule, returning it with its assigned ID.
func (s *Server) AddFault(rule FaultRule) (FaultRule, error) {
	re, err := regexp.Compile(rule.Path)
	if err != nil {
		return FaultRule{}, fmt.Errorf("invalid path regexp: %w", err)
	}
	if rule.Provider != "" && !rule.Provider.Valid() {
		return FaultRule{}, fmt.Errorf("unknown provider %q", rule.Provider)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextFaultID++
	rule.ID = s.nextFaultID
	rule.Hits = 0
	rule.pathRe = re
	stored := rule
	s.faults = append(s.faults, &stored)
	return rule, nil
}

// ClearFaults removes every fault rule.
func (s *Server) ClearFaults() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = nil
}

// Faults returns copies of the fault rules with their hit counts.
func (s *Server) Faults() []FaultRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]FaultRule, 0, len(s.faults))
	for _, f := range s.faults {
		out = append(out, *f)
	}
	return out
}

// deleteFault removes a fault rule by ID.
func (s *Server) deleteFault(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if f.ID == id {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
			return true
		}
	}
	return false
}

// matchFault finds the first rule applying to r and counts the hit (B-FAULT2).
func (s *Server) matchFault(p Provider, r *http.Request) (FaultRule, bool) {
	if _, exempt := r.Header[http.CanonicalHeaderKey(NoFaultHeader)]; exempt {
		return FaultRule{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if f.Provider != "" && f.Provider != p {
			continue
		}
		if f.Method != "" && !strings.EqualFold(f.Method, r.Method) {
			continue
		}
		if f.pathRe != nil && !f.pathRe.MatchString(r.URL.Path) {
			continue
		}
		if f.Probability > 0 && rand.Float64() >= f.Probability {
			continue
		}
		f.Hits++
		applied := *f
		if f.Times > 0 && f.Hits >= f.Times {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
		}
		return applied, true
	}
	return FaultRule{}, false
}

// applyFault applies a matched rule. It returns true when the rule answered (or dropped) the request (B-FAULT3).
func (s *Server) applyFault(w http.ResponseWriter, r *http.Request, p Provider, f FaultRule) bool {
	if f.Delay.Duration > 0 {
		t := time.NewTimer(f.Delay.Duration)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
		}
	}
	if f.Drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return true
			}
		}
		panic(http.ErrAbortHandler)
	}
	if f.Status == 0 {
		return false
	}
	for k, v := range f.Headers {
		w.Header().Set(k, v)
	}
	if f.Body != "" {
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", jsonContentType)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(f.Body)))
		w.WriteHeader(f.Status)
		_, _ = w.Write([]byte(f.Body))
		return true
	}
	msg := f.Message
	if msg == "" {
		msg = http.StatusText(f.Status)
	}
	writeProviderError(w, p, f.Status, msg)
	return true
}
