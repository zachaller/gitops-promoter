// Package logr provides log handling using logr package.
// Code structure based on ginrus package.
package logr

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-logr/logr"
)

// Ginlogr returns a gin.HandlerFunc (middleware) that logs requests using logr.
//
// Requests with errors are logged using logr.Error().
// Requests without errors are logged using logr.Info().
//
// It receives:
//  1. A time package format string (e.g. time.RFC3339).
//  2. A boolean stating whether to use UTC time zone or local.
func Ginlogr(logger logr.Logger, timeFormat string, utc bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		// some evil middlewares modify this values
		path := c.Request.URL.Path
		query := c.Request.URL.RawQuery
		c.Next()

		end := time.Now()
		latency := end.Sub(start)
		if utc {
			end = end.UTC()
		}

		if len(c.Errors) > 0 {
			// Append error field if this is an erroneous request.
			for _, e := range c.Errors.Errors() {
				logger.Error(errors.New(e), "Error")
			}
			return
		}

		logger.Info(path,
			"status", c.Writer.Status(),
			"method", c.Request.Method,
			"path", path,
			"query", query,
			"ip", c.ClientIP(),
			"user-agent", c.Request.UserAgent(),
			"time", end.Format(timeFormat),
			"latency", latency,
		)
	}
}

// RecoveryWithLogr returns a gin.HandlerFunc (middleware) that recovers from any panics and logs them
// using logr. All errors are logged using logr.Error(). stack controls whether the stack trace is logged.
func RecoveryWithLogr(logger logr.Logger, timeFormat string, utc, stack bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}

			t := time.Now()
			if utc {
				t = t.UTC()
			}
			timestamp := t.Format(timeFormat)

			httpRequest, _ := httputil.DumpRequest(c.Request, false)

			err, ok := v.(error)
			if !ok {
				err = fmt.Errorf("%v", v)
			}

			// Check for a broken connection, as it is not really a
			// condition that warrants a panic stack trace.
			if syscallErr, broken := brokenConnection(v); broken {
				logger.Error(syscallErr, c.Request.URL.Path,
					"time", timestamp,
					"request", string(httpRequest),
				)
				// If the connection is dead, we can't write a status to it.
				_ = c.Error(err)
				c.Abort()
				return
			}

			kv := []any{
				"time", timestamp,
				"request", string(httpRequest),
			}
			if stack {
				kv = append(kv, "stack", string(debug.Stack()))
			}
			logger.Error(err, "[Recovery from panic]", kv...)
			c.AbortWithStatus(http.StatusInternalServerError)
		}()
		c.Next()
	}
}

// brokenConnection reports whether the panic value v is a broken pipe or connection reset error,
// returning the underlying syscall error when it is.
func brokenConnection(v any) (*os.SyscallError, bool) {
	ne, ok := v.(*net.OpError)
	if !ok {
		return nil, false
	}
	var se *os.SyscallError
	if !errors.As(ne.Err, &se) {
		return nil, false
	}
	msg := strings.ToLower(se.Error())
	if strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset by peer") {
		return se, true
	}
	return nil, false
}
