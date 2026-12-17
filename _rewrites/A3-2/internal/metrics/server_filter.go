package metrics

import (
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// statusCapturingResponseWriter records the status code written to the wrapped ResponseWriter.
type statusCapturingResponseWriter struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the status code and forwards it.
func (w *statusCapturingResponseWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap returns the underlying ResponseWriter (used by http.ResponseController).
func (w *statusCapturingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// ScrapeLogFilterProvider returns a metrics-server FilterProvider that logs each request.
func ScrapeLogFilterProvider() func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(_ *rest.Config, _ *http.Client) (metricsserver.Filter, error) {
		return func(log logr.Logger, handler http.Handler) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				start := time.Now()
				sw := &statusCapturingResponseWriter{ResponseWriter: w, status: http.StatusOK}
				handler.ServeHTTP(sw, req)
				log.Info("metrics HTTP request",
					"method", req.Method,
					"remoteAddr", req.RemoteAddr,
					"userAgent", req.UserAgent(),
					"status", sw.status,
					"duration", time.Since(start),
				)
			}), nil
		}, nil
	}
}
