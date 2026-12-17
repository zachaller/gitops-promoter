package scmserver

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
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

// AddFault validates and appends a fault rule, returning it with its assigned ID.
func (s *Server) AddFault(rule FaultRule) (FaultRule, error) {
	re, err := regexp.Compile(rule.Path)
	if err != nil {
		return FaultRule{}, fmt.Errorf("invalid path regexp: %w", err)
	}
	if rule.Provider != "" && !rule.Provider.Valid() {
		return FaultRule{}, fmt.Errorf("unknown provider %q", rule.Provider)
	}
	rule.pathRe = re
	rule.Hits = 0
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextFaultID++
	rule.ID = s.nextFaultID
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

// listFaults returns copies of the fault rules with their hit counts.
func (s *Server) listFaults() []FaultRule {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]FaultRule, 0, len(s.faults))
	for _, f := range s.faults {
		out = append(out, *f)
	}
	return out
}

// removeFault deletes the rule with id, reporting whether it existed.
func (s *Server) removeFault(id int64) bool {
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

// matchFault finds the first rule matching r for provider p, counts the hit and returns a copy.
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
		out := *f
		if f.Times > 0 && f.Hits >= f.Times {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
		}
		return out, true
	}
	return FaultRule{}, false
}

// applyFault applies rule to the request. It returns true when the request was answered (or dropped) and must not
// continue.
func (s *Server) applyFault(w http.ResponseWriter, r *http.Request, p Provider, rule FaultRule) bool {
	if d := rule.Delay.Duration; d > 0 {
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-r.Context().Done():
			t.Stop()
		}
	}
	if rule.Drop {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return true
			}
		}
		panic(http.ErrAbortHandler)
	}
	if rule.Status == 0 {
		return false
	}
	for k, v := range rule.Headers {
		w.Header().Set(k, v)
	}
	if rule.Body != "" {
		writeRaw(w, rule.Status, jsonContentType, []byte(rule.Body))
		return true
	}
	msg := rule.Message
	if msg == "" {
		msg = http.StatusText(rule.Status)
	}
	writeProviderError(w, p, rule.Status, msg)
	return true
}
