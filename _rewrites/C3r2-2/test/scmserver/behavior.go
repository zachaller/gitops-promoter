package scmserver

import (
	"fmt"
	"hash/fnv"
	"math/rand/v2"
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

// DefaultBehavior returns the default behavior of provider p.
func DefaultBehavior(p Provider) Behavior {
	b := Behavior{
		TokenTTL:        D(time.Hour),
		RateLimitWindow: D(time.Hour),
	}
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
	default:
	}
	return b
}

// rateWindow is one principal's fixed rate-limit window.
type rateWindow struct {
	start time.Time
	used  int
}

// rateResult is the outcome of counting one request.
type rateResult struct {
	reset     time.Time
	limit     int
	used      int
	remaining int
	counted   bool
	exceeded  bool
}

// countRequestLocked counts a request for key against p's rate limit. Caller holds s.mu.
func (s *Server) countRequestLocked(p Provider, key string) rateResult {
	b := s.behavior[p]
	if b.RateLimit <= 0 {
		return rateResult{}
	}
	now := s.now()
	windows := s.rateWindows[p]
	if windows == nil {
		windows = map[string]*rateWindow{}
		s.rateWindows[p] = windows
	}
	window := b.RateLimitWindow.Duration
	if window <= 0 {
		window = time.Hour
	}
	w := windows[key]
	if w == nil || now.Sub(w.start) >= window {
		w = &rateWindow{start: now}
		windows[key] = w
	}
	w.used++
	remaining := b.RateLimit - w.used
	if remaining < 0 {
		remaining = 0
	}
	return rateResult{
		counted:   true,
		limit:     b.RateLimit,
		used:      w.used,
		remaining: remaining,
		reset:     w.start.Add(window),
		exceeded:  w.used > b.RateLimit,
	}
}

// applyRateLimit counts the request of pr against provider p's limit, sets the provider's headers and, when the
// request exceeds the limit, writes the provider's answer and returns false.
func (s *Server) applyRateLimit(w http.ResponseWriter, p Provider, pr *principal) bool {
	s.mu.Lock()
	res := s.countRequestLocked(p, pr.key)
	s.mu.Unlock()
	if !res.counted {
		return true
	}
	h := w.Header()
	resetUnix := strconv.FormatInt(res.reset.Unix(), 10)
	retryAfter := int(time.Until(res.reset).Seconds()) + 1
	if retryAfter < 1 {
		retryAfter = 1
	}
	switch p {
	case GitHub:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(res.limit))
		h.Set("X-Ratelimit-Remaining", strconv.Itoa(res.remaining))
		h.Set("X-Ratelimit-Reset", resetUnix)
		h.Set("X-Ratelimit-Used", strconv.Itoa(res.used))
		h.Set("X-Ratelimit-Resource", "core")
		if res.exceeded {
			var msg string
			if pr.installationID != 0 {
				msg = fmt.Sprintf("API rate limit exceeded for installation ID %d.", pr.installationID)
			} else {
				msg = fmt.Sprintf("API rate limit exceeded for user ID %d.", stableUserID(pr.key))
			}
			writeJSON(w, http.StatusForbidden, map[string]any{
				"message":           msg,
				"documentation_url": "https://docs.github.com/rest/overview/rate-limits-for-the-rest-api",
			})
			return false
		}
	case GitLab:
		h.Set("Ratelimit-Limit", strconv.Itoa(res.limit))
		h.Set("Ratelimit-Observed", strconv.Itoa(res.used))
		h.Set("Ratelimit-Remaining", strconv.Itoa(res.remaining))
		h.Set("Ratelimit-Reset", resetUnix)
		h.Set("Ratelimit-Resettime", res.reset.UTC().Format(http.TimeFormat))
		if res.exceeded {
			h.Set("Retry-After", strconv.Itoa(retryAfter))
			writeText(w, http.StatusTooManyRequests, "Retry later\n")
			return false
		}
	case BitbucketCloud:
		h.Set("X-Ratelimit-Limit", strconv.Itoa(res.limit))
		h.Set("X-Ratelimit-Resource", "api")
		near := "false"
		if res.remaining*20 < res.limit {
			near = "true"
		}
		h.Set("X-Ratelimit-Nearlimit", near)
		if res.exceeded {
			writeProviderError(w, p, http.StatusTooManyRequests, "Rate limit for this resource has been exceeded")
			return false
		}
	case AzureDevOps:
		if res.exceeded {
			h.Set("Retry-After", strconv.Itoa(retryAfter))
			h.Set("X-Ratelimit-Resource", "ATCPU")
			writeProviderError(w, p, http.StatusTooManyRequests, "Request was blocked due to exceeding usage of resource 'ATCPU'.")
			return false
		}
	default:
		if res.exceeded {
			writeProviderError(w, p, http.StatusTooManyRequests, "rate limit exceeded")
			return false
		}
	}
	return true
}

// stableUserID derives a stable user number in 1..1000000 from a rate-limit key.
func stableUserID(key string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int64(h.Sum32()%1000000) + 1
}

// latencyFor returns the latency to add to a request of provider p.
func (s *Server) latencyFor(p Provider) time.Duration {
	s.mu.Lock()
	b := s.behavior[p]
	s.mu.Unlock()
	d := b.Latency.Duration
	if j := b.LatencyJitter.Duration; j > 0 {
		d += time.Duration(rand.Int64N(int64(j)))
	}
	return d
}
