// Package k8sfault injects synthetic HTTP 500 failures into a fraction of Kubernetes API write
// requests. It is meant for tests only, to exercise controller retry paths.
package k8sfault

import (
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"

	"k8s.io/client-go/rest"
)

// ProbabilityEnv is the environment variable that enables fault injection.
const ProbabilityEnv = "K8S_FAULT_PROBABILITY"

const (
	faultBody            = "injected fault (K8S_FAULT_PROBABILITY)"
	coordinationPathPart = "/coordination.k8s.io/"
)

// MaybeWrap wraps cfg's transport with faultyTransport when ProbabilityEnv holds a valid probability
// in (0, 1]. It returns the parsed probability and true when fault injection was enabled.
func MaybeWrap(cfg *rest.Config) (probability float64, enabled bool) {
	raw := os.Getenv(ProbabilityEnv)
	if raw == "" {
		return 0, false
	}
	p, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(p) || math.IsInf(p, 0) || p <= 0 || p > 1 {
		return 0, false
	}
	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &faultyTransport{base: rt, probability: p}
	})
	return p, true
}

// faultyTransport fails a fraction of eligible write requests with a synthetic 500 response.
type faultyTransport struct {
	base        http.RoundTripper
	probability float64
}

// RoundTrip implements http.RoundTripper.
func (t *faultyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.shouldFault(req) {
		return t.base.RoundTrip(req)
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode:    http.StatusInternalServerError,
		Status:        "500 Internal Server Error",
		Proto:         req.Proto,
		ProtoMajor:    req.ProtoMajor,
		ProtoMinor:    req.ProtoMinor,
		Header:        http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
		Body:          io.NopCloser(strings.NewReader(faultBody)),
		ContentLength: int64(len(faultBody)),
		Request:       req,
	}, nil
}

// shouldFault reports whether req is an eligible write that the random draw selects for failure.
func (t *faultyTransport) shouldFault(req *http.Request) bool {
	switch req.Method {
	case http.MethodPatch, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		return false
	}
	if req.URL != nil && strings.Contains(req.URL.Path, coordinationPathPart) {
		return false
	}
	return rand.Float64() < t.probability //nolint:gosec // not security relevant
}
