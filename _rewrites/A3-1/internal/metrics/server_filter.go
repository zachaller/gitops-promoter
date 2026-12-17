package metrics

import (
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// statusRecorder captures the status code written to an http.ResponseWriter.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the status code and forwards it.
func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// ScrapeLogFilterProvider returns a metrics-server FilterProvider that logs each request to the metrics endpoint.
func ScrapeLogFilterProvider() func(*rest.Config, *http.Client) (metricsserver.Filter, error) {
	return func(_ *rest.Config, _ *http.Client) (metricsserver.Filter, error) {
		return func(log logr.Logger, handler http.Handler) (http.Handler, error) {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start := time.Now()
				rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
				handler.ServeHTTP(rec, r)
				log.Info("metrics HTTP request",
					"method", r.Method,
					"remoteAddr", r.RemoteAddr,
					"userAgent", r.UserAgent(),
					"status", rec.status,
					"duration", time.Since(start),
				)
			}), nil
		}, nil
	}
}
