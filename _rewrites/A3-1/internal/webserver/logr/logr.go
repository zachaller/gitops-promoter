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

// Ginlogr returns a gin middleware that logs each request with logger after it has been handled.
// timeFormat is a time package layout (e.g. time.RFC3339); utc selects UTC instead of local time.
func Ginlogr(logger logr.Logger, timeFormat string, utc bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		// Other middlewares may modify these, so capture them first.
		path := c.Request.URL.Path
		query := c.Request.URL.RawQuery

		c.Next()

		end := time.Now()
		latency := end.Sub(start)
		if utc {
			end = end.UTC()
		}

		if len(c.Errors) > 0 {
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

// RecoveryWithLogr returns a gin middleware that recovers from panics in later handlers, logs them with logger
// and responds with status 500. stack controls whether the stack trace is logged.
func RecoveryWithLogr(logger logr.Logger, timeFormat string, utc, stack bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}

			now := time.Now()
			if utc {
				now = now.UTC()
			}
			timestamp := now.Format(timeFormat)
			httpRequest, _ := httputil.DumpRequest(c.Request, false)

			err, ok := v.(error)
			if !ok {
				err = fmt.Errorf("%v", v)
			}

			// A broken connection is not really a condition that warrants a panic stack trace.
			if syscallErr := brokenConnectionError(v); syscallErr != nil {
				logger.Error(syscallErr, c.Request.URL.Path,
					"time", timestamp,
					"request", string(httpRequest),
				)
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

// brokenConnectionError returns the underlying syscall error when v is a broken pipe or connection reset, else nil.
func brokenConnectionError(v any) *os.SyscallError {
	ne, ok := v.(*net.OpError)
	if !ok {
		return nil
	}
	se, ok := ne.Err.(*os.SyscallError)
	if !ok {
		return nil
	}
	msg := strings.ToLower(se.Error())
	if strings.Contains(msg, "broken pipe") || strings.Contains(msg, "connection reset by peer") {
		return se
	}
	return nil
}
