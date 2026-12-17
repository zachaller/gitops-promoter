package scmserver

import (
	"hash/fnv"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Behavior holds a provider's timing and limit knobs.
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

// DefaultBehavior returns the default behavior of p.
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
	}
	return b
}

// SetBehavior replaces p's behavior and resets its rate-limit windows.
func (s *Server) SetBehavior(p Provider, b Behavior) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behavior[p] = b
	delete(s.rateWindows, p)
}

// Behavior returns p's current behavior.
func (s *Server) Behavior(p Provider) Behavior {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behaviorLocked(p)
}

// behaviorLocked returns p's behavior. Callers hold s.mu.
func (s *Server) behaviorLocked(p Provider) Behavior {
	if b, ok := s.behavior[p]; ok {
		return b
	}
	return DefaultBehavior(p)
}

// resetBehaviorLocked restores every provider's default behavior. Callers hold s.mu.
func (s *Server) resetBehaviorLocked() {
	s.behavior = map[Provider]Behavior{}
	for _, p := range AllProviders {
		s.behavior[p] = DefaultBehavior(p)
	}
	s.rateWindows = map[Provider]map[string]*rateWindow{}
}

// rateWindow is a principal's fixed rate-limit window.
type rateWindow struct {
	start time.Time
	used  int
}

// rateState is the outcome of counting one request.
type rateState struct {
	reset     time.Time
	limit     int
	used      int
	remaining int
	exceeded  bool
}

// countRequest counts a request of key against p's rate limit; ok is false when there is no limit.
func (s *Server) countRequest(p Provider, key string) (rateState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.behaviorLocked(p)
	if b.RateLimit <= 0 {
		return rateState{}, false
	}
	window := b.RateLimitWindow.Duration
	if window <= 0 {
		window = time.Hour
	}
	now := s.now()
	if s.rateWindows[p] == nil {
		s.rateWindows[p] = map[string]*rateWindow{}
	}
	w := s.rateWindows[p][key]
	if w == nil || !now.Before(w.start.Add(window)) {
		w = &rateWindow{start: now}
		s.rateWindows[p][key] = w
	}
	w.used++
	return rateState{
		reset:     w.start.Add(window),
		limit:     b.RateLimit,
		used:      w.used,
		remaining: max(b.RateLimit-w.used, 0),
		exceeded:  w.used > b.RateLimit,
	}, true
}

// stableUserID derives a stable number in 1..1000000 from a rate-limit key.
func stableUserID(key string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32()%1000000) + 1
}

// applyRateLimit counts the request and sets the provider's headers. It writes the provider's answer and returns
// false when the request exceeds the limit (B-RL2).
func (s *Server) applyRateLimit(w http.ResponseWriter, p Provider, pr *principal) bool {
	st, limited := s.countRequest(p, pr.key)
	if !limited {
		return true
	}
	h := w.Header()
	resetUnix := strconv.FormatInt(st.reset.Unix(), 10)
	retryAfter := strconv.Itoa(max(int(time.Until(st.reset).Seconds()+0.999), 1))
	switch p {
	case GitHub:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("X-Ratelimit-Reset", resetUnix)
		h.Set("X-Ratelimit-Used", strconv.Itoa(st.used))
		h.Set("X-Ratelimit-Resource", "core")
		if st.exceeded {
			msg := "API rate limit exceeded for user ID " + strconv.Itoa(stableUserID(pr.key)) + "."
			if pr.installationID != 0 && strings.HasPrefix(pr.key, "installation:") {
				msg = "API rate limit exceeded for installation ID " + strconv.FormatInt(pr.installationID, 10) + "."
			}
			writeJSON(w, http.StatusForbidden, obj{
				"message":           msg,
				"documentation_url": "https://docs.github.com/rest/overview/rate-limits-for-the-rest-api",
			})
			return false
		}
	case GitLab:
		h.Set("Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("Ratelimit-Observed", strconv.Itoa(st.used))
		h.Set("Ratelimit-Remaining", strconv.Itoa(st.remaining))
		h.Set("Ratelimit-Reset", resetUnix)
		h.Set("Ratelimit-Resettime", st.reset.UTC().Format(http.TimeFormat))
		if st.exceeded {
			h.Set("Retry-After", retryAfter)
			writeText(w, http.StatusTooManyRequests, "Retry later")
			return false
		}
	case BitbucketCloud:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(st.limit))
		h.Set("X-Ratelimit-Resource", "api")
		h.Set("X-Ratelimit-Nearlimit", strconv.FormatBool(st.remaining*5 < st.limit))
		if st.exceeded {
			writeProviderError(w, p, http.StatusTooManyRequests, "Rate limit for this resource has been exceeded")
			return false
		}
	case AzureDevOps:
		if st.exceeded {
			h.Set("Retry-After", retryAfter)
			h.Set("X-Ratelimit-Resource", "ATCPU")
			writeAzureError(w, http.StatusTooManyRequests, "Request was blocked due to exceeding usage of resource 'ATCPU'.", "")
			return false
		}
	default:
		if st.exceeded {
			writeProviderError(w, p, http.StatusTooManyRequests, "rate limit exceeded")
			return false
		}
	}
	return true
}
