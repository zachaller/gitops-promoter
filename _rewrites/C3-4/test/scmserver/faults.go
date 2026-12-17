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
	pathRe      *regexp.Regexp    // compiled Path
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

// AddFault validates and stores a fault rule, returning it with its assigned ID.
func (s *Server) AddFault(rule FaultRule) (FaultRule, error) {
	re, err := regexp.Compile(rule.Path)
	if err != nil {
		return FaultRule{}, fmt.Errorf("invalid path regexp: %w", err)
	}
	if rule.Provider != "" && !rule.Provider.Valid() {
		return FaultRule{}, fmt.Errorf("unknown provider %q", rule.Provider)
	}
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	s.nextFaultID++
	rule.ID = s.nextFaultID
	rule.Hits = 0
	rule.pathRe = re
	stored := rule
	s.faults = append(s.faults, &stored)
	return publicFault(&stored), nil
}

// ClearFaults removes every fault rule.
func (s *Server) ClearFaults() {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	s.faults = nil
}

// Faults returns copies of the fault rules with their hit counts.
func (s *Server) Faults() []FaultRule {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	out := make([]FaultRule, 0, len(s.faults))
	for _, f := range s.faults {
		out = append(out, publicFault(f))
	}
	return out
}

// deleteFault removes the rule with the given ID.
func (s *Server) deleteFault(id int64) bool {
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
	for i, f := range s.faults {
		if f.ID == id {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
			return true
		}
	}
	return false
}

func publicFault(f *FaultRule) FaultRule {
	c := *f
	c.pathRe = nil
	if f.Headers != nil {
		c.Headers = make(map[string]string, len(f.Headers))
		for k, v := range f.Headers {
			c.Headers[k] = v
		}
	}
	return c
}

// matchFault returns a copy of the first rule that applies to r, counting its hit.
func (s *Server) matchFault(p Provider, r *http.Request) (FaultRule, bool) {
	if _, exempt := r.Header[http.CanonicalHeaderKey(NoFaultHeader)]; exempt {
		return FaultRule{}, false
	}
	s.faultMu.Lock()
	defer s.faultMu.Unlock()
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
		applied := publicFault(f)
		if f.Times > 0 && f.Hits >= f.Times {
			s.faults = append(s.faults[:i], s.faults[i+1:]...)
		}
		return applied, true
	}
	return FaultRule{}, false
}

// applyFault applies a matching fault rule. It reports whether the request was answered (or dropped).
func (s *Server) applyFault(p Provider, w http.ResponseWriter, r *http.Request, info *requestInfo) bool {
	rule, ok := s.matchFault(p, r)
	if !ok {
		return false
	}
	info.fault = true
	if d := rule.Delay.Duration; d > 0 {
		select {
		case <-time.After(d):
		case <-r.Context().Done():
			return true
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
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", contentTypeJSON)
		}
		writeRaw(w, rule.Status, []byte(rule.Body))
		return true
	}
	msg := rule.Message
	if msg == "" {
		msg = http.StatusText(rule.Status)
	}
	writeProviderError(w, p, rule.Status, msg)
	return true
}
