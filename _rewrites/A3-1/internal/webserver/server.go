// Package webserver implements the dashboard web server: the embedded UI, a small JSON list API and a
// Server-Sent Events stream of PromotionStrategyDetails bundles.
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
	// Events are pushed to this channel by the main events-gathering routine.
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

// NewWebServer creates a WebServer from the manager's scheme and client and starts the event hub goroutine.
func NewWebServer(mgr controllerruntime.Manager) WebServer {
	ev := &Event{
		Message:       make(chan Message, 100),
		newClients:    make(chan chan Message),
		closedClients: make(chan chan Message),
		totalClients:  make(map[chan Message]bool),
	}
	go ev.listen()

	return WebServer{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		Event:  ev,
	}
}

// Reconcile is a no-op; events are forwarded directly from the watch handlers.
func (ws *WebServer) Reconcile(_ context.Context, _ ctrl.Request) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

// asDetails returns obj as a PromotionStrategyDetails with its GVK set, or nil when it is of another type.
func asDetails(obj client.Object) *viewv1alpha1.PromotionStrategyDetails {
	psd, ok := obj.(*viewv1alpha1.PromotionStrategyDetails)
	if !ok {
		return nil
	}
	psd.SetGroupVersionKind(viewv1alpha1.GroupVersion.WithKind(promotionStrategyDetailsKind))
	return psd
}

// SetupWithManager registers a controller that watches PromotionStrategyDetails and forwards them to SSE clients.
func (ws *WebServer) SetupWithManager(mgr ctrl.Manager) error {
	err := ctrl.NewControllerManagedBy(mgr).
		Named("webServer").
		Watches(&viewv1alpha1.PromotionStrategyDetails{}, handler.Funcs{
			CreateFunc: func(_ context.Context, e event.CreateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if psd := asDetails(e.Object); psd != nil {
					ws.sendEvent(psd)
				}
			},
			UpdateFunc: func(_ context.Context, e event.UpdateEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if psd := asDetails(e.ObjectNew); psd != nil {
					ws.sendEvent(psd)
				}
			},
			DeleteFunc: func(_ context.Context, e event.DeleteEvent, _ workqueue.TypedRateLimitingInterface[reconcile.Request]) {
				if psd := asDetails(e.Object); psd != nil {
					ws.sendDeleteEvent(psd)
				}
			},
		}).
		Complete(ws)
	if err != nil {
		return fmt.Errorf("failed to create controller: %w", err)
	}
	return nil
}

// sendEvent pushes the object, stripped of noisy metadata, to all SSE clients.
func (ws *WebServer) sendEvent(e client.Object) {
	annotations := e.GetAnnotations()
	if annotations != nil {
		delete(annotations, lastAppliedConfigurationAnnotation)
		e.SetAnnotations(annotations)
	}
	e.SetManagedFields(nil)

	data, err := json.Marshal(e)
	if err != nil {
		logger.Error(err, "failed to marshal object", "name", e.GetName(), "namespace", e.GetNamespace())
		return
	}

	ws.Event.Message <- Message{
		Name:      e.GetName(),
		Namespace: e.GetNamespace(),
		Kind:      e.GetObjectKind().GroupVersionKind().Kind,
		Data:      string(data),
	}
}

// sendDeleteEvent notifies all SSE clients that the object was deleted.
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
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		c.String(http.StatusInternalServerError, "Failed to read index.html: %v", err)
		return
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", data)
}

// StartDashboard serves the dashboard on addr until ctx is done.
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
	// No minimum length, so small SSE frames are flushed immediately.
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
		f, err := distFS.Open("favicon.png")
		if err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(f)
		if err != nil {
			c.Status(http.StatusInternalServerError)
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

// httpList serves GET /list?kind=<kind>[&namespace=<namespace>].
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
		var psList promoterv1alpha1.PromotionStrategyList
		if err := ws.List(c.Request.Context(), &psList); err != nil {
			c.JSON(http.StatusInternalServerError, err.Error())
			return
		}
		var namespaces []string
		seen := map[string]bool{}
		for _, ps := range psList.Items {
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

// WatchHeadersMiddleware sets the Server-Sent Events response headers.
func WatchHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("Transfer-Encoding", "chunked")
		c.Next()
	}
}

// httpWatch streams the messages of the client's channel that match the request's filter as SSE events.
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
	c.Stream(func(_ io.Writer) bool {
		select {
		case msg, ok := <-clientChan:
			if !ok {
				channelClosed = true
				return false
			}
			match, err := filter(msg, c)
			if err != nil {
				logger.Error(err, "failed to filter message")
				return false
			}
			if match {
				c.SSEvent(msg.Kind, msg.Data)
				c.Writer.Flush()
			}
			return true
		case <-c.Request.Context().Done():
			return false
		}
	})

	if !channelClosed {
		ws.Event.closedClients <- clientChan
	}
}

// filter reports whether msg matches the kind/namespace/name glob given in the request's query.
func filter(msg Message, c *gin.Context) (bool, error) {
	msgKey := strings.ToLower(fmt.Sprintf("%s/%s/%s", msg.Kind, msg.Namespace, msg.Name))

	queryKind := c.Query("kind")
	if queryKind == "" {
		queryKind = "*"
	}
	queryNamespace := c.Query("namespace")
	if queryNamespace == "" {
		queryNamespace = "*"
	}
	queryName := c.Query("name")
	if queryName == "" {
		queryName = "*"
	}
	queryKey := strings.ToLower(fmt.Sprintf("%s/%s/%s", queryKind, queryNamespace, queryName))

	match, err := path.Match(queryKey, msgKey)
	if err != nil {
		return false, fmt.Errorf("failed to match path: %w", err)
	}
	return match, nil
}

// listen owns the set of clients: it adds and removes clients and broadcasts messages to them.
func (stream *Event) listen() {
	for {
		select {
		case cl := <-stream.newClients:
			stream.totalClients[cl] = true
			logger.V(1).Info("client added", "clients", len(stream.totalClients))
		case cl := <-stream.closedClients:
			delete(stream.totalClients, cl)
			close(cl)
			logger.V(1).Info("client removed", "clients", len(stream.totalClients))
		case msg := <-stream.Message:
			for cl := range stream.totalClients {
				select {
				case cl <- msg:
				default:
					logger.V(1).Info("client not ready, dropping message", "name", msg.Name, "namespace", msg.Namespace, "kind", msg.Kind)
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
