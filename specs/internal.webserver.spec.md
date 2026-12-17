---
specmd: 1
id: internal.webserver
title: Dashboard web server (static UI, list API and SSE watch stream)
package: github.com/argoproj-labs/gitops-promoter/internal/webserver
dir: internal/webserver
implements:
  - internal/webserver/server.go
generated: []
tests: []
depends_on:
  - api.v1alpha1
  - api.view.v1alpha1
  - internal.webserver.logr
  - ui.web
---

## Purpose

The HTTP server behind the `promoter dashboard` subcommand ([[cmd]]). It serves the embedded
React UI (`ui/web.DashboardFS`, directory `static`), a small JSON list API, and a Server-Sent Events
(SSE) stream. Updates come from a controller-runtime "controller" that watches the aggregated
`PromotionStrategyDetails` resource ([[internal.apiserver]], types in [[api.view.v1alpha1]]) through the
manager's cache and forwards every bundle to all connected SSE clients. The unit has no tests; the UI
([[ui.web]]) is the consumer, so the HTTP paths, query parameters, SSE event names and JSON shapes below are
the contract.

## Concepts

- **Event hub** (`Event`): one goroutine owning the set of connected client channels; it adds/removes
  clients and broadcasts messages.
- **Message**: one SSE payload: `{name, namespace, kind, data}`.

## API

```go
package webserver

import (
	"context"

	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"
)

var logger = ctrl.Log.WithName("webServer")

// promotionStrategyDetailsKind is the Kind of the bundle resource and the SSE event name the UI subscribes to.
const promotionStrategyDetailsKind = "PromotionStrategyDetails"

// WebServer handles the dashboard web server and its API endpoints.
type WebServer struct {
	client.Client
	Scheme *runtime.Scheme
	Event  *Event
}

// Event is the SSE hub; it keeps the set of attached client channels.
type Event struct {
	// Events are pushed to this channel by the main events-gathering routine (buffer 100).
	Message chan Message
	// New client connections.
	newClients chan chan Message
	// Closed client connections.
	closedClients chan chan Message
	// Total client connections.
	totalClients map[chan Message]bool
}

// Message is one SSE message.
type Message struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Kind      string `json:"kind"`
	Data      string `json:"data"`
}

// ClientChan is the per-client channel type stored in the gin context under "clientChan".
type ClientChan chan Message

// NewWebServer creates a WebServer from the manager's scheme and client and starts the hub goroutine (B1).
func NewWebServer(mgr controllerruntime.Manager) WebServer

// Reconcile is a no-op (events are forwarded from watch handlers, B3).
func (ws *WebServer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error)

// SetupWithManager registers the bundle watch (B2).
func (ws *WebServer) SetupWithManager(mgr ctrl.Manager) error

// StartDashboard serves HTTP on addr until ctx is done (B5–B12).
func (ws *WebServer) StartDashboard(ctx context.Context, addr string) error

// WatchHeadersMiddleware sets the SSE response headers (B9).
func WatchHeadersMiddleware() gin.HandlerFunc

func (ws *WebServer) sendEvent(e client.Object)       // B3
func (ws *WebServer) sendDeleteEvent(e client.Object) // B4
func (ws *WebServer) httpList(c *gin.Context)         // B8
func (ws *WebServer) httpWatch(c *gin.Context)        // B10
func (stream *Event) listen()                         // B13
func (stream *Event) serveHTTP() gin.HandlerFunc      // B14
func filter(msg Message, c *gin.Context) (bool, error) // B11
```

## Behavior

- **B1** `NewWebServer(mgr)` MUST build an `Event` with `Message` buffered to 100, unbuffered `newClients` and
  `closedClients`, an empty `totalClients` map, start `listen()` in a goroutine, and return a `WebServer` (by value)
  with `Event`, `Scheme = mgr.GetScheme()` and the embedded `Client = mgr.GetClient()`.
- **B2** `SetupWithManager` MUST register a controller named `webServer` (`ctrl.NewControllerManagedBy(mgr).Named("webServer")`)
  that `Watches(&viewv1alpha1.PromotionStrategyDetails{}, handler.Funcs{...})` and `Complete(ws)`:
  Create → `sendEvent(obj)`; Update → `sendEvent(ObjectNew)`; Delete → `sendDeleteEvent(obj)`. Only objects whose
  dynamic type is `*viewv1alpha1.PromotionStrategyDetails` are handled, and before sending, their GVK is set to
  `viewv1alpha1.GroupVersion.WithKind("PromotionStrategyDetails")` (cache objects come without TypeMeta). Nothing is
  enqueued. Error → `failed to create controller: %w`.
- **B3** `sendEvent(obj)` MUST remove the `kubectl.kubernetes.io/last-applied-configuration` annotation and set
  `managedFields` to nil on the object, JSON-marshal it, and push `Message{Name, Namespace, Kind: GVK.Kind, Data: <json>}`
  to `Event.Message`. A marshal error is logged and nothing is sent. `Reconcile` always returns `ctrl.Result{}, nil`.
- **B4** `sendDeleteEvent(obj)` pushes `Message{Name, Namespace, Kind}` with `Data` exactly
  `{action: "delete", name: "<name>", namespace: "<namespace>"}` (this literal, unquoted keys — not valid JSON).
- **B5** `StartDashboard(ctx, addr)` MUST take `fs.Sub(web.DashboardFS, "static")` (error →
  `failed to create sub FS: %w`) and its `assets` sub-directory (error → `failed to create assets sub FS: %w`), build a
  `gin.New()` router with middlewares in this order: `webserverlogr.Ginlogr(logger, time.RFC3339, true)`,
  `webserverlogr.RecoveryWithLogr(logger, time.RFC3339, true, true)` ([[internal.webserver.logr]]),
  `gzip.Gzip(gzip.DefaultCompression)` (gin-contrib/gzip, **no** min-length option, so small SSE frames are flushed
  immediately; registered before routes so `/watch` is compressed too).
- **B6** Routes:

  | Method/path | Response |
  |---|---|
  | `GET /watch` | handlers `WatchHeadersMiddleware()`, `ws.Event.serveHTTP()`, `ws.httpWatch` (B9–B11, B14) |
  | `GET /list` | `httpList` (B8) |
  | `GET /healthz` | 200, JSON `"ok"` |
  | `GET /favicon.ico` | 204, no body |
  | `GET /favicon.png` | `favicon.png` from the static FS, 200 `image/png`; 404 if missing; 500 if unreadable |
  | `/assets/*` | `router.StaticFS("/assets", http.FS(assetsFS))` |
  | `GET /` | `index.html`, 200 `text/html; charset=utf-8`; open/read failure → 500 text `Failed to open index.html: <err>` / `Failed to read index.html: <err>` |
  | `GET /:section/*path` | 404 (empty) when section is `watch`, `list`, `healthz` or `assets`; else `index.html` as for `/` (SPA deep links) |
  | no route | `c.FileFromFS("index.html", http.FS(distFS))` |
- **B7** The server is an `http.Server{Addr: addr, Handler: router}` started with `ListenAndServe` in a goroutine
  (`http.ErrServerClosed` logged as info, other errors logged). `StartDashboard` blocks until `ctx` is done, then calls
  `server.Shutdown(ctx)` (errors only logged) and returns nil.
- **B8** `GET /list?kind=<k>[&namespace=<ns>]`:
  - missing `kind` → 400 JSON `"kind is required"`;
  - `kind` is lower-cased; `promotionstrategydetails` → list `PromotionStrategyDetailsList` through the embedded client
    (namespace option when given); error → 500 JSON of `err.Error()`; success → 200 JSON array of items (`[]`, never
    `null`, when empty);
  - `namespace` → if a `namespace` query is given, 400 JSON `"namespace is not valid for listing namespaces"`; else list
    all `PromotionStrategy` objects and return 200 JSON array of their distinct namespaces in first-seen order (JSON `null`
    when there are none); list error → 500 JSON of the error string;
  - anything else → 400 JSON `"invalid kind"`.
- **B9** `WatchHeadersMiddleware` sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`,
  `Connection: keep-alive`, `Transfer-Encoding: chunked`, then `c.Next()`.
- **B10** `httpWatch` reads the `ClientChan` stored under gin key `clientChan` (returns silently if absent/wrong type) and
  streams with `c.Stream`: for each message received from the client channel, if `filter` matches, write
  `c.SSEvent(msg.Kind, msg.Data)` (SSE event name = Kind, data = JSON string) and flush; a filter error is logged and ends
  the stream; a closed channel ends the stream. If the client went away, send the channel to `closedClients`.
- **B11** `filter(msg, c)`: message key = lower-case `"<kind>/<namespace>/<name>"`; query key = lower-case
  `"<kind>/<namespace>/<name>"` from query params `kind`, `namespace`, `name`, each defaulting to `*` when empty; match with
  `path.Match(queryKey, msgKey)` (so glob patterns work). Match error → `failed to match path: %w`.
- **B13** `listen()` loops forever: new client → add to `totalClients`; closed client → remove and close the channel;
  message → for each client do a **non-blocking** send (drop the message for that client when it isn't ready, logging it).
- **B14** `serveHTTP()` returns a middleware that creates an unbuffered `ClientChan`, registers it via `newClients`,
  stores it in the gin context under `"clientChan"`, and calls `c.Next()`.

## Literals

- **L1** Logger name `webServer`; controller name `webServer`; SSE event name / Kind `PromotionStrategyDetails`.
- **L2** List kinds: `promotionstrategydetails`, `namespace`. Query params: `kind`, `namespace`, `name`.

## State and Concurrency

- **S1** `totalClients` is owned exclusively by the `listen` goroutine; all mutation goes through the channels.
- **S2** `Event.Message` is buffered (100); watch handlers block when it is full.

## Side Effects

- **X1** Listens on `addr`; reads (lists) `PromotionStrategyDetails` and `PromotionStrategy` via the manager client. No writes.

## Freedom

- Log messages and keys; helper decomposition; whether `/` and the SPA route share a helper.
- Behavior when the embedded UI lacks `index.html` beyond returning a 5xx.

## Notes

- Known quirk, intentionally preserved: the `NoRoute` handler calls `c.FileFromFS("index.html", http.FS(distFS))`,
  and `http.FileServer` answers any request for a path ending in `/index.html` with a redirect to `./`. With a
  real dashboard build the redirect lands on `/`, which serves the SPA; without one (or for a missing
  `/assets/...` file) clients can loop on redirects. Rewrites MUST keep the same handler (tests and the UI do not
  depend on the loop, but changing it changes routing behavior).

- `sendEvent` mutates the cached object's annotations/managedFields in place (it's the event's object); harmless because
  the cache transform of the dashboard manager already strips these.
