---
specmd: 1
id: internal.webhookreceiver
title: SCM push webhook receiver (provider detection, payload parsing, CTP enqueue, miss retry)
package: github.com/argoproj-labs/gitops-promoter/internal/webhookreceiver
dir: internal/webhookreceiver
implements:
  - internal/webhookreceiver/server.go
generated: []
tests:
  - internal/webhookreceiver/server_bitbucketdc_test.go
  - internal/webhookreceiver/server_test.go
  - internal/webhookreceiver/webhookreceiver_suite_test.go
test_cmd: go test ./internal/webhookreceiver/
depends_on:
  - api.v1alpha1
  - internal.metrics
  - internal.controller--changetransferpolicy
---

## Purpose

An HTTP server (started from `cmd`) that receives SCM push webhooks from GitHub, GitLab, Forgejo,
Gitea, Bitbucket Cloud, Bitbucket Data Center and Azure DevOps. It detects the provider, extracts the
pre-push ("before") SHA, finds the single ChangeTransferPolicy (CTP) whose proposed (or else active)
hydrated SHA equals it via field indexes, and enqueues a reconcile of that CTP without modifying it.
When nothing matches yet (e.g. the CTP status has not caught up) it retries the lookup asynchronously
with exponential backoff.

## API

```go
package webhookreceiver

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"
)

// Provider identifiers returned by DetectProvider (values are normative).
const (
	ProviderGitHub              = "github"
	ProviderGitLab              = "gitlab"
	ProviderForgejo             = "forgejo"
	ProviderGitea               = "gitea"
	ProviderBitbucketCloud      = "bitbucketCloud"
	ProviderBitbucketDataCenter = "bitbucketDataCenter"
	ProviderAzureDevops         = "azureDevOps"
	ProviderUnknown             = ""
)

// Miss-retry defaults (used when the corresponding WebhookReceiver override is zero).
const (
	missRetryTimeout      = 15 * time.Second
	missRetryBaseDelay    = 100 * time.Millisecond
	missRetryMaxDelay     = 2 * time.Second
	missRetryFactor       = 2.0
	maxPendingMissRetries = 256
)

// EnqueueFunc enqueues a CTP reconcile request (matches controller.CTPEnqueueFunc).
type EnqueueFunc func(namespace, name string)

// WebhookReceiver listens for webhooks and triggers CTP reconciles. Tests build it with a composite
// literal using the unexported fields below, so these names and types are required.
type WebhookReceiver struct {
	mgr        controllerruntime.Manager
	k8sClient  client.Client // used for CTP List with field selectors
	enqueueCTP EnqueueFunc   // may be nil (then nothing is enqueued)

	baseCtx context.Context // server-lifetime context (set by Start); nil → context.Background()

	pendingMissRetries atomic.Int64 // in-flight miss-retry goroutines

	// Test overrides; values <= 0 mean the package defaults above.
	retryTimeout      time.Duration
	retryBaseDelay    time.Duration
	retryMaxDelay     time.Duration
	retryFactor       float64
	maxPendingRetries int
}

// NewWebhookReceiver returns a receiver using mgr.GetClient() for lookups.
func NewWebhookReceiver(mgr controllerruntime.Manager, enqueueCTP EnqueueFunc) *WebhookReceiver

// Start serves on addr until ctx is done (B1).
func (wr *WebhookReceiver) Start(ctx context.Context, addr string) error

// DetectProvider determines the SCM provider from headers (and body for Azure DevOps) (B2).
func (wr *WebhookReceiver) DetectProvider(r *http.Request) string

// postRoot is the HTTP handler for every path (B3–B8). Called directly by tests.
func (wr *WebhookReceiver) postRoot(w http.ResponseWriter, r *http.Request)

// extractBitbucketDCPayload returns fromHash and ref.id of the first change of a Bitbucket DC
// repo:refs_changed payload (B12). Called directly by tests.
func extractBitbucketDCPayload(jsonBytes []byte) (sha, ref string)

// lookupCTPByHydratedSHA performs the field-index lookup (B13).
func (wr *WebhookReceiver) lookupCTPByHydratedSHA(ctx context.Context, sha, ref string) (*promoterv1alpha1.ChangeTransferPolicy, ctpLookupOutcome, error)

type ctpLookupOutcome int

const (
	ctpLookupFound ctpLookupOutcome = iota
	ctpLookupNotFound
	ctpLookupTooManyMatches
	ctpLookupListError
)
```

## Behavior

- **B1** `Start(ctx, addr)`: store ctx as `baseCtx`; serve an `http.ServeMux` with handler `postRoot`
  on pattern `/` (all paths) via `http.Server{Addr: addr}` in a goroutine; block until `ctx.Done()`;
  then `server.Shutdown(ctx)` (errors logged) and return nil. Listen errors other than
  `http.ErrServerClosed` are logged, not returned.
- **B2** `DetectProvider` checks, in this order, and returns the first match (header lookups are
  canonical/case-insensitive via `Header.Get`):
  1. `X-Github-Event` or `X-Github-Delivery` non-empty → `github`
  2. `X-Gitlab-Event` or `X-Gitlab-Token` → `gitlab`
  3. `X-Forgejo-Event` → `forgejo`
  4. `X-Gitea-Event` → `gitea`
  5. `X-Hook-Uuid` → `bitbucketCloud`
  6. `X-Event-Key` → `bitbucketDataCenter`
  7. if `r.ContentLength > 0`: read the whole body, then restore `r.Body` with the same bytes so the
     handler can read it again; if the JSON has both top-level `eventType` and `publisherId` (gjson
     `Exists`) → `azureDevOps`. A body read error → `""`.
  8. otherwise `""` (ProviderUnknown).
  Note Forgejo/Gitea servers also send `X-Github-Event`, so they are detected as `github`; this is
  expected and their payloads parse identically.
- **B3** `postRoot`: method other than POST → 405 with body `must be a POST request` (via `http.Error`).
- **B4** Provider unknown → 400 `unable to detect SCM provider from headers`. Body read failure → 500
  `error reading body`.
- **B5** Parse the payload (B11). Empty before-SHA → 204 with no body; no lookup.
- **B6** Otherwise run one lookup (B13) synchronously:
  - found (exactly one CTP) → call `enqueueCTP(ctp.Namespace, ctp.Name)` (if non-nil) before responding;
  - not found, or a List error (transient) → schedule a miss retry (B9);
  - too many matches → log an error (`too many changetransferpolicies found for sha: <sha>, ref: <ref>`),
    no retry, no enqueue.
  In all these cases respond 204 with no body.
- **B7** Every request (all status codes) is recorded with `metrics.RecordWebhookCall(ctpFound,
  responseCode, elapsed)` when the handler returns; `ctpFound` is true only when the synchronous lookup
  found exactly one CTP. A nil `enqueueCTP` is skipped (no panic) and still counts as found: `ctpFound`
  is true, the `Triggered reconcile ...` log line is written, and the response is 204 as for every lookup outcome.
- **B8** The request logger carries `provider` and `deliveryID`; the delivery ID is the first non-empty
  header among: `X-Github-Delivery`, `X-Gitlab-Event-Uuid`, `X-Gitlab-Delivery`, `X-Forgejo-Delivery`,
  `X-Gitea-Delivery`, `X-Vss-Activityid`, `X-Request-Uuid`, `X-Hook-Uuid`, `X-Request-ID`; else `""`.
- **B9** Miss retry scheduling: increment `pendingMissRetries`; if the new value exceeds the max pending
  retries (override or 256), decrement it again and drop the retry (no goroutine, gauge unchanged).
  Otherwise call `metrics.IncWebhookMissRetryPending()` and start a goroutine that, on exit, decrements
  `pendingMissRetries` and calls `metrics.DecWebhookMissRetryPending()`. The goroutine's context is
  `context.WithTimeout(baseCtx or Background, retryTimeout)` — derived from the server context, NOT the
  HTTP request, so it outlives the handler and stops on shutdown. The HTTP response does not wait for it.
- **B10** Retry loop: `wait.ExponentialBackoffWithContext` with `Backoff{Duration: baseDelay, Factor:
  factor, Cap: maxDelay, Steps: math.MaxInt32}`; each attempt is one lookup (B13): found → enqueue and
  stop; not found / list error → keep retrying; too many matches (or unexpected outcome) → stop with an
  error (logged). Timeout/cancellation ends the loop silently (V(4) log). While the loop runs, the
  `webhook_miss_retry_pending` gauge reflects it (e.g. 1 for one in-flight retry).
- **B11** Payload parsing (gjson), returning (beforeSha, ref):

  | provider | condition | beforeSha | ref |
  |---|---|---|---|
  | github, forgejo, gitea | `before` and `pusher` exist | `before` | `ref` |
  | gitlab | `before` and `user_name` exist | `before` | `ref` |
  | bitbucketCloud | `push.changes` and `actor` exist, `push.changes` is a non-empty array | first change `old.target.hash` | `refs/heads/` + first change `new.name` if it exists, else `refs/heads/` + `old.name` if it exists, else `""` |
  | bitbucketDataCenter | B12 | | |
  | azureDevOps | `resource.refUpdates` is a non-empty array | first `oldObjectId` | first `name` |
  | other | — | `""` | `""` |

- **B12** `extractBitbucketDCPayload`: if top-level `eventKey` or `changes` does not exist, or
  `changes` is not a non-empty array → `("", "")`. Otherwise sha = first change's `fromHash` (string,
  `""` if absent) and ref = first change's `ref.id` if it exists, else `""`.
- **B13** Lookup: `k8sClient.List` of `ChangeTransferPolicyList` with field selector
  `.status.proposed.hydrated.sha=<sha>` (no namespace restriction). If that returns zero items, List
  again with `.status.active.hydrated.sha=<sha>` (catches PRs merged manually on the SCM). Any List
  error → outcome ListError (wrapped error). Zero items → NotFound; exactly one → Found (that CTP);
  more than one → TooManyMatches. Note: when the proposed query matches several CTPs the active query is
  not consulted.

## Literals

- **L1** HTTP: path `/` (any), method POST; status codes 405, 400, 500, 204 as above; error bodies as
  written by `http.Error` (`must be a POST request`, `unable to detect SCM provider from headers`,
  `error reading body`).
- **L2** Field-index names (registered by the CTP controller): `.status.proposed.hydrated.sha`,
  `.status.active.hydrated.sha`.

## State and Concurrency

- **S1** `pendingMissRetries` is an atomic counter; nothing blocks on it. Concurrent handlers may run.

## Side Effects

- **X1** Calls `enqueueCTP` (no Kubernetes writes). Records `webhook_calls_total`/
  `webhook_processing_duration_seconds` and `webhook_miss_retry_pending` via [[internal.metrics]].

## Examples

- **EX1** CTP `default/ctp-match` with proposed SHA A; POST GitHub push `{"before": A, "ref": …,
  "pusher": {…}}` with `X-Github-Event: push` → 204, one enqueue (`default`, `ctp-match`), gauge 0.
- **EX2** No CTP yet → 204, no enqueue, gauge becomes 1; creating the CTP later → enqueued once by the
  retry, then gauge returns to 0.
- **EX3** Two CTPs with proposed SHA A → 204, no enqueue, gauge stays 0 (no retry).
- **EX4** Client whose first two Lists fail → sync lookup fails (retry scheduled), first retry fails,
  next succeeds → one enqueue.
- **EX5** maxPendingRetries 1 and never-matching pushes for SHA A then B → both 204; gauge stays 1.

## Freedom

- Log messages and verbosity; whether helpers for defaults are methods or inline.
- Server timeouts (none are set in the original).
