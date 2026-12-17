package scmserver

import (
	"math/rand/v2"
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

// SetBehavior replaces provider p's behavior and resets its rate-limit windows.
func (s *Server) SetBehavior(p Provider, b Behavior) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.behavior[p] = b
	delete(s.rateWindows, p)
}

// Behavior returns provider p's current behavior.
func (s *Server) Behavior(p Provider) Behavior {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.behaviorLocked(p)
}

func (s *Server) behaviorLocked(p Provider) Behavior {
	if b, ok := s.behavior[p]; ok {
		return b
	}
	return DefaultBehavior(p)
}

// resetBehaviorLocked restores every provider's default behavior.
func (s *Server) resetBehaviorLocked() {
	s.behavior = map[Provider]Behavior{}
	for _, p := range AllProviders {
		s.behavior[p] = DefaultBehavior(p)
	}
	s.rateWindows = map[Provider]map[string]*rateWindow{}
}

// latency returns the latency to add to one request of provider p.
func (b Behavior) latency() time.Duration {
	d := b.Latency.Duration
	if j := b.LatencyJitter.Duration; j > 0 {
		d += time.Duration(rand.Int64N(int64(j)))
	}
	return d
}

// rateWindow is one fixed rate-limit window of a principal key.
type rateWindow struct {
	start time.Time
	used  int
}

// rateState is the outcome of counting one request against a rate limit.
type rateState struct {
	reset     time.Time
	limit     int
	used      int
	remaining int
	exceeded  bool
	counted   bool
}

// countRequest counts one request of key against provider p's rate limit.
func (s *Server) countRequest(p Provider, key string) rateState {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.behaviorLocked(p)
	if b.RateLimit <= 0 {
		return rateState{}
	}
	window := b.RateLimitWindow.Duration
	if window <= 0 {
		window = time.Hour
	}
	now := s.now()
	windows := s.rateWindows[p]
	if windows == nil {
		windows = map[string]*rateWindow{}
		s.rateWindows[p] = windows
	}
	w := windows[key]
	if w == nil || !now.Before(w.start.Add(window)) {
		w = &rateWindow{start: now}
		windows[key] = w
	}
	w.used++
	remaining := b.RateLimit - w.used
	if remaining < 0 {
		remaining = 0
	}
	return rateState{
		counted:   true,
		limit:     b.RateLimit,
		used:      w.used,
		remaining: remaining,
		exceeded:  w.used > b.RateLimit,
		reset:     w.start.Add(window),
	}
}
