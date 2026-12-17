---
specmd: 1
id: internal.k8sfault
title: Test-only fault injection for Kubernetes API writes
package: github.com/argoproj-labs/gitops-promoter/internal/k8sfault
dir: internal/k8sfault
implements:
  - internal/k8sfault/transport.go
generated: []
tests:
  - internal/k8sfault/suite_test.go
  - internal/k8sfault/transport_test.go
test_cmd: go test ./internal/k8sfault/
depends_on: []
---

## Purpose

Fails a random fraction of the controller's write requests to the Kubernetes API server with a
synthetic HTTP 500, to exercise retry paths in the envtest integration suite. The controller test
suite (`internal/controller/suite_test.go`) calls `MaybeWrap` on the manager's `rest.Config` after
building its own reliable client. CI sets `K8S_FAULT_PROBABILITY=0.02`.

## API

```go
package k8sfault

import (
	"net/http"

	"k8s.io/client-go/rest"
)

// ProbabilityEnv is the environment variable that enables fault injection.
const ProbabilityEnv = "K8S_FAULT_PROBABILITY"

// MaybeWrap wraps cfg's transport with faultyTransport when ProbabilityEnv holds a valid
// probability (see B1–B3). Returns the parsed probability and true when enabled.
func MaybeWrap(cfg *rest.Config) (probability float64, enabled bool)

// faultyTransport fails a fraction of eligible write requests (B4–B7). Tests construct it
// directly with a composite literal using exactly these two field names.
type faultyTransport struct {
	base        http.RoundTripper
	probability float64
}

// RoundTrip implements http.RoundTripper.
func (t *faultyTransport) RoundTrip(req *http.Request) (*http.Response, error)
```

## Behavior

- **B1** `MaybeWrap` reads `os.Getenv(ProbabilityEnv)`. If empty → return `(0, false)` and MUST NOT
  touch `cfg` (`cfg.WrapTransport` stays nil).
- **B2** The value is parsed with `strconv.ParseFloat(raw, 64)`. A parse error, or a value not in the
  half-open range `(0, 1]` → `(0, false)`, cfg untouched. `NaN` and `Inf` (which ParseFloat accepts)
  MUST be rejected; e.g. `0`, `-0.1`, `1.5`, `NaN`, `Inf`, `nope` are all rejected; `1` and `0.25` are
  accepted.
- **B3** On a valid value, `MaybeWrap` calls `cfg.Wrap(...)` installing a `*faultyTransport{base: rt,
  probability: p}` around the existing transport and returns `(p, true)`.
- **B4** `RoundTrip` faults a request only when ALL hold: method is `PATCH`, `POST`, `PUT` or `DELETE`;
  the URL path does not contain `/coordination.k8s.io/` (lease writes stay reliable for leader
  election); and a uniform random sample in [0,1) is `< probability` (so probability 1 always faults
  eligible writes). GET (including watch) is never faulted.
- **B5** A non-faulted request is forwarded unchanged to `base.RoundTrip`, returning its result as is.
- **B6** A faulted request MUST NOT be forwarded to `base`. Its body, if non-nil, MUST be closed. It
  returns a nil error and a response with `StatusCode` 500, `Status` `500 Internal Server Error`,
  the request's `Proto`/`ProtoMajor`/`ProtoMinor`, header `Content-Type: text/plain; charset=utf-8`,
  body `injected fault (K8S_FAULT_PROBABILITY)` (closable), and `Request` set to the request.

## Freedom

- Random source (`math/rand/v2` is fine; not security-relevant).
- Helper decomposition (e.g. a `shouldFault` method).
