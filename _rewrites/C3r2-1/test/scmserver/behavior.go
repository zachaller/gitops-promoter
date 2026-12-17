package scmserver

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"time"
)

// Behavior holds per-provider timing and limit knobs.
type Behavior struct {
	Latency                      Duration `json:"latency"`           // added to every provider request
	LatencyJitter                Duration `json:"latencyJitter"`     // random extra in [0, jitter)
	ListLag                      Duration `json:"listLag"`           // new PRs hidden from list endpoints this long
	MergeabilityDelay            Duration `json:"mergeabilityDelay"` // mergeability unknown this long after head/base change
	CompletionDelay              Duration `json:"completionDelay"`   // Azure: queued completion lands after this
	AzureAsyncCompletionFailures bool     `json:"azureAsyncCompletionFailures"`
	AsyncMergeDelay              Duration `json:"asyncMergeDelay"` // Bitbucket Cloud: >0 => merges answer 202 and land later
	TokenTTL                     Duration `json:"tokenTTL"`        // GitHub installation token lifetime
	RateLimitWindow              Duration `json:"rateLimitWindow"`
	WebhookDelay                 Duration `json:"webhookDelay"`
	WebhookDropRate              float64  `json:"webhookDropRate"` // 0..1
	RateLimit                    int      `json:"rateLimit"`       // requests per window per principal; 0 = unlimited
}

// DefaultBehavior returns the default behavior of provider p (B9).
func DefaultBehavior(p Provider) Behavior {
	b := Behavior{TokenTTL: D(time.Hour), RateLimitWindow: D(time.Hour)}
	switch p {
	case GitHub:
		b.MergeabilityDelay = D(500 * time.Millisecond)
		b.RateLimit = 5000
	case GitLab:
		b.MergeabilityDelay = D(500 * time.Millisecond)
		b.RateLimit = 2000
		b.RateLimitWindow = D(time.Minute)
	case AzureDevOps:
		b.MergeabilityDelay = D(500 * time.Millisecond)
		b.CompletionDelay = D(2 * time.Second)
	case BitbucketCloud:
		b.RateLimit = 1000
	case Gitea, Forgejo, BitbucketDataCenter:
	}
	return b
}

// SetBehavior replaces p's behavior and resets its rate-limit windows.
func (s *Server) SetBehavior(p Provider, b Behavior) {
	s.behMu.Lock()
	defer s.behMu.Unlock()
	s.behaviors[p] = b
	delete(s.rlWindows, p)
}

// Behavior returns p's current behavior.
func (s *Server) Behavior(p Provider) Behavior {
	s.behMu.Lock()
	defer s.behMu.Unlock()
	if b, ok := s.behaviors[p]; ok {
		return b
	}
	return DefaultBehavior(p)
}

// behaviorsCopy returns every provider's behavior.
func (s *Server) behaviorsCopy() map[Provider]Behavior {
	s.behMu.Lock()
	defer s.behMu.Unlock()
	out := map[Provider]Behavior{}
	for _, p := range AllProviders {
		b, ok := s.behaviors[p]
		if !ok {
			b = DefaultBehavior(p)
		}
		out[p] = b
	}
	return out
}

// resetBehaviors restores every provider's default behavior.
func (s *Server) resetBehaviors() {
	s.behMu.Lock()
	defer s.behMu.Unlock()
	for _, p := range AllProviders {
		s.behaviors[p] = DefaultBehavior(p)
	}
	s.rlWindows = map[Provider]map[string]*rateWindow{}
}

// ---- rate limiting (B-RL) ----

type rateWindow struct {
	start time.Time
	used  int
}

type rateState struct {
	limit     int
	used      int
	remaining int
	reset     time.Time
	exceeded  bool
}

// countRequest counts one request for key and reports the window state; ok is false when rate limiting is off.
func (s *Server) countRequest(p Provider, key string) (rateState, bool) {
	s.behMu.Lock()
	defer s.behMu.Unlock()
	b, ok := s.behaviors[p]
	if !ok {
		b = DefaultBehavior(p)
	}
	if b.RateLimit <= 0 {
		return rateState{}, false
	}
	window := b.RateLimitWindow.Duration
	if window <= 0 {
		window = time.Hour
	}
	now := s.now()
	m := s.rlWindows[p]
	if m == nil {
		m = map[string]*rateWindow{}
		s.rlWindows[p] = m
	}
	w := m[key]
	if w == nil || !now.Before(w.start.Add(window)) {
		w = &rateWindow{start: now}
		m[key] = w
	}
	w.used++
	st := rateState{limit: b.RateLimit, used: w.used, reset: w.start.Add(window)}
	st.remaining = max(b.RateLimit-w.used, 0)
	st.exceeded = w.used > b.RateLimit
	return st, true
}

// stableUserID derives a stable number in 1..1000000 from key.
func stableUserID(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32()%1000000 + 1
}

// rateLimited applies the rate limit to an authenticated request; it answers and returns true when exceeded.
func (s *Server) rateLimited(c *reqCtx) bool {
	st, ok := s.countRequest(c.p, c.principal.key)
	if !ok {
		return false
	}
	h := c.w.Header()
	now := s.now()
	retryAfter := strconv.Itoa(max(int(st.reset.Sub(now).Round(time.Second)/time.Second), 1))
	switch c.p {
	case GitHub:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("X-Ratelimit-Reset", strconv.FormatInt(st.reset.Unix(), 10))
		h.Set("X-Ratelimit-Used", strconv.Itoa(min(st.used, st.limit)))
		h.Set("X-Ratelimit-Resource", "core")
		if st.exceeded {
			msg := fmt.Sprintf("API rate limit exceeded for user ID %d.", stableUserID(c.principal.key))
			if c.principal.installationID != 0 {
				msg = fmt.Sprintf("API rate limit exceeded for installation ID %d.", c.principal.installationID)
			}
			writeJSON(c.w, http.StatusForbidden, map[string]any{
				"message":           msg,
				"documentation_url": "https://docs.github.com/rest/overview/rate-limits-for-the-rest-api",
			})
			return true
		}
	case GitLab:
		h.Set("Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("Ratelimit-Observed", strconv.Itoa(st.used))
		h.Set("Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("Ratelimit-Reset", strconv.FormatInt(st.reset.Unix(), 10))
		h.Set("Ratelimit-Resettime", st.reset.UTC().Format(http.TimeFormat))
		if st.exceeded {
			h.Set("Retry-After", retryAfter)
			writeText(c.w, http.StatusTooManyRequests, "Retry later\n")
			return true
		}
	case BitbucketCloud:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Resource", "api")
		h.Set("X-Ratelimit-Nearlimit", strconv.FormatBool(st.remaining*5 < st.limit))
		if st.exceeded {
			writeBitbucketError(c.w, http.StatusTooManyRequests, "Rate limit for this resource has been exceeded", nil)
			return true
		}
	case AzureDevOps:
		if st.exceeded {
			h.Set("Retry-After", retryAfter)
			h.Set("X-Ratelimit-Resource", "ATCPU")
			writeAzureError(c.w, http.StatusTooManyRequests, "Request was blocked due to exceeding usage of resource 'ATCPU'.", "")
			return true
		}
	default:
		if st.exceeded {
			writeProviderError(c.w, c.p, http.StatusTooManyRequests, "rate limit exceeded")
			return true
		}
	}
	return false
}
