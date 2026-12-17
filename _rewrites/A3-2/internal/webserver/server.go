// Package webserver implements the dashboard HTTP server: the embedded UI, a JSON list API and an SSE watch stream.
package webserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	controllerruntime "sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	viewv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/view/v1alpha1"
	webserverlogr "github.com/argoproj-labs/gitops-promoter/internal/webserver/logr"
	"github.com/argoproj-labs/gitops-promoter/ui/web"
)

var logger = ctrl.Log.WithName("webServer")

// promotionStrategyDetailsKind is the Kind of the bundle resource and the SSE event name the UI subscribes to.
const promotionStrategyDetailsKind = "PromotionStrategyDetails"

const (
	lastAppliedConfigurationAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
	clientChanKey                      = "clientChan"
	indexHTML                          = "index.html"
)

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

// NewWebServer creates a WebServer from the manager's scheme and client and starts the hub goroutine.
func NewWebServer(mgr controllerruntime.Manager) WebServer {
	event := &Event{
		Message:       make(chan Message, 100),
		newClients:    make(chan chan Message),
		closedClients: make(chan chan Message),
		totalClients:  make(map[chan Message]bool),
	}
	go event.listen()

	return WebServer{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Event:  event,
	}
}

// Reconcile is a no-op: events are forwarded from the watch handlers.
func (ws *WebServer) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

// asDetails returns obj as a PromotionStrategyDetails with its GVK set, or nil if obj is another type.
func asDetails(obj client.Object) *viewv1alpha1.PromotionStrategyDetails {
	details, ok := obj.(*viewv1alpha1.PromotionStrategyDetails)
	if !ok || details == nil {
		return nil
	}
	details.SetGroupVersionKind(viewv1alpha1.GroupVersion.WithKind(promotionStrategyDetailsKind))
	return details
}

// SetupWithManager registers the PromotionStrategyDetails watch that forwards bundles to SSE clients.
func (ws *WebServer) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		Named("webServer").
		Watches(&viewv1alpha1.PromotionStrategyDetails{}, handler.Funcs{
			CreateFunc: func(_ context.Context, e event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if details := asDetails(e.Object); details != nil {
					ws.sendEvent(details)
				}
			},
			UpdateFunc: func(_ context.Context, e event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if details := asDetails(e.ObjectNew); details != nil {
					ws.sendEvent(details)
				}
			},
			DeleteFunc: func(_ context.Context, e event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if details := asDetails(e.Object); details != nil {
					ws.sendDeleteEvent(details)
				}
			},
		}).
		Complete(ws)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// sendEvent strips noisy metadata from e, marshals it and pushes it to the hub.
func (ws *WebServer) sendEvent(e client.Object) {
	annotations := e.GetAnnotations()
	if annotations != nil {
		delete(annotations, lastAppliedConfigurationAnnotation)
		e.SetAnnotations(annotations)
	}
	e.SetManagedFields(nil)

	data, err := json.Marshal(e)
	if err != nil {
		logger.Error(err, "failed to marshal object for event", "name", e.GetName(), "namespace", e.GetNamespace())
		return
	}

	ws.Event.Message <- Message{
		Name:      e.GetName(),
		Namespace: e.GetNamespace(),
		Kind:      e.GetObjectKind().GroupVersionKind().Kind,
		Data:      string(data),
	}
}

// sendDeleteEvent pushes a delete notification for e to the hub.
func (ws *WebServer) sendDeleteEvent(e client.Object) {
	ws.Event.Message <- Message{
		Name:      e.GetName(),
		Namespace: e.GetNamespace(),
		Kind:      e.GetObjectKind().GroupVersionKind().Kind,
		Data:      fmt.Sprintf(`{action: "delete", name: "%s", namespace: "%s"}`, e.GetName(), e.GetNamespace()),
	}
}

// serveIndex writes index.html from distFS.
func serveIndex(c *gin.Context, distFS fs.FS) {
	f, err := distFS.Open(indexHTML)
	if err != nil {
		c.String(http.StatusInternalServerError, "Failed to open index.html: %v", err)
		return
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			logger.Error(cerr, "failed to close index.html")
		}
	}()

	data, err := io.ReadAll(f)
	if err != nil {
		c.String(http.StatusInternalServerError, "Failed to read index.html: %v", err)
		return
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", data)
}

// StartDashboard serves HTTP on addr until ctx is done.
func (ws *WebServer) StartDashboard(ctx context.Context, addr string) error {
	distFS, err := fs.Sub(web.DashboardFS, "static")
	if err != nil {
		return fmt.Errorf("failed to create sub FS: %w", err)
	}
	assetsFS, err := fs.Sub(distFS, "assets")
	if err != nil {
		return fmt.Errorf("failed to create assets sub FS: %w", err)
	}

	router := gin.New()
	router.Use(webserverlogr.Ginlogr(logger, time.RFC3339, true))
	router.Use(webserverlogr.RecoveryWithLogr(logger, time.RFC3339, true, true))
	// No minimum length: small SSE frames must be flushed immediately.
	router.Use(gzip.Gzip(gzip.DefaultCompression))

	router.GET("/watch", WatchHeadersMiddleware(), ws.Event.serveHTTP(), ws.httpWatch)
	router.GET("/list", ws.httpList)
	router.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, "ok")
	})
	router.GET("/favicon.ico", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	router.GET("/favicon.png", func(c *gin.Context) {
		data, err := fs.ReadFile(distFS, "favicon.png")
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				c.Status(http.StatusNotFound)
				return
			}
			c.String(http.StatusInternalServerError, "Failed to read favicon.png: %v", err)
			return
		}
		c.Data(http.StatusOK, "image/png", data)
	})
	router.StaticFS("/assets", http.FS(assetsFS))
	router.GET("/", func(c *gin.Context) {
		serveIndex(c, distFS)
	})
	router.GET("/:section/*path", func(c *gin.Context) {
		switch c.Param("section") {
		case "watch", "list", "healthz", "assets":
			c.Status(http.StatusNotFound)
			return
		}
		serveIndex(c, distFS)
	})
	router.NoRoute(func(c *gin.Context) {
		c.FileFromFS(indexHTML, http.FS(distFS))
	})

	server := &http.Server{
		Addr:    addr,
		Handler: router,
	}

	go func() {
		if err := server.ListenAndServe(); err != nil {
			if errors.Is(err, http.ErrServerClosed) {
				logger.Info("dashboard server closed")
				return
			}
			logger.Error(err, "dashboard server failed")
		}
	}()

	<-ctx.Done()
	if err := server.Shutdown(ctx); err != nil {
		logger.Error(err, "failed to shut down dashboard server")
	}
	return nil
}

// httpList handles GET /list?kind=<kind>[&namespace=<namespace>].
func (ws *WebServer) httpList(c *gin.Context) {
	kind := c.Query("kind")
	if kind == "" {
		c.JSON(http.StatusBadRequest, "kind is required")
		return
	}
	namespace := c.Query("namespace")

	switch strings.ToLower(kind) {
	case "promotionstrategydetails":
		var list viewv1alpha1.PromotionStrategyDetailsList
		var opts []client.ListOption
		if namespace != "" {
			opts = append(opts, client.InNamespace(namespace))
		}
		if err := ws.List(c.Request.Context(), &list, opts...); err != nil {
			c.JSON(http.StatusInternalServerError, err.Error())
			return
		}
		items := list.Items
		if items == nil {
			items = []viewv1alpha1.PromotionStrategyDetails{}
		}
		c.JSON(http.StatusOK, items)
	case "namespace":
		if namespace != "" {
			c.JSON(http.StatusBadRequest, "namespace is not valid for listing namespaces")
			return
		}
		var list promoterv1alpha1.PromotionStrategyList
		if err := ws.List(c.Request.Context(), &list); err != nil {
			c.JSON(http.StatusInternalServerError, err.Error())
			return
		}
		var namespaces []string
		seen := map[string]bool{}
		for _, ps := range list.Items {
			if seen[ps.Namespace] {
				continue
			}
			seen[ps.Namespace] = true
			namespaces = append(namespaces, ps.Namespace)
		}
		c.JSON(http.StatusOK, namespaces)
	default:
		c.JSON(http.StatusBadRequest, "invalid kind")
	}
}

// WatchHeadersMiddleware sets the SSE response headers.
func WatchHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("Transfer-Encoding", "chunked")
		c.Next()
	}
}

// httpWatch streams the messages of this client's channel that match the query filter as SSE events.
func (ws *WebServer) httpWatch(c *gin.Context) {
	v, ok := c.Get(clientChanKey)
	if !ok {
		return
	}
	clientChan, ok := v.(ClientChan)
	if !ok {
		return
	}

	channelClosed := false
	filterFailed := false
	clientGone := c.Stream(func(w io.Writer) bool {
		select {
		case <-c.Request.Context().Done():
			return false
		case msg, ok := <-clientChan:
			if !ok {
				channelClosed = true
				return false
			}
			match, err := filter(msg, c)
			if err != nil {
				logger.Error(err, "failed to filter message")
				filterFailed = true
				return false
			}
			if match {
				c.SSEvent(msg.Kind, msg.Data)
				c.Writer.Flush()
			}
			return true
		}
	})

	if channelClosed {
		return
	}
	if clientGone || filterFailed || c.Request.Context().Err() != nil {
		ws.Event.closedClients <- chan Message(clientChan)
	}
}

// listen owns the set of clients: it registers and removes clients and broadcasts messages.
func (stream *Event) listen() {
	for {
		select {
		case cl := <-stream.newClients:
			stream.totalClients[cl] = true
			logger.V(4).Info("client added", "clients", len(stream.totalClients))
		case cl := <-stream.closedClients:
			if _, ok := stream.totalClients[cl]; ok {
				delete(stream.totalClients, cl)
				close(cl)
			}
			logger.V(4).Info("client removed", "clients", len(stream.totalClients))
		case msg := <-stream.Message:
			for cl := range stream.totalClients {
				select {
				case cl <- msg:
				default:
					logger.Info("client not ready, dropping message", "kind", msg.Kind, "namespace", msg.Namespace, "name", msg.Name)
				}
			}
		}
	}
}

// serveHTTP returns a middleware that registers a new client channel and stores it in the gin context.
func (stream *Event) serveHTTP() gin.HandlerFunc {
	return func(c *gin.Context) {
		clientChan := make(ClientChan)
		stream.newClients <- clientChan
		c.Set(clientChanKey, clientChan)
		c.Next()
	}
}

// filter reports whether msg matches the kind/namespace/name query parameters (glob patterns allowed).
func filter(msg Message, c *gin.Context) (bool, error) {
	msgKey := strings.ToLower(fmt.Sprintf("%s/%s/%s", msg.Kind, msg.Namespace, msg.Name))

	kind := c.Query("kind")
	if kind == "" {
		kind = "*"
	}
	namespace := c.Query("namespace")
	if namespace == "" {
		namespace = "*"
	}
	name := c.Query("name")
	if name == "" {
		name = "*"
	}
	queryKey := strings.ToLower(fmt.Sprintf("%s/%s/%s", kind, namespace, name))

	match, err := path.Match(queryKey, msgKey)
	if err != nil {
		return false, fmt.Errorf("failed to match path: %w", err)
	}
	return match, nil
}
