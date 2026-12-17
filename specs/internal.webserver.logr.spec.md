---
specmd: 1
id: internal.webserver.logr
title: Gin request-logging and panic-recovery middleware using go-logr
package: github.com/argoproj-labs/gitops-promoter/internal/webserver/logr
dir: internal/webserver/logr
implements:
  - internal/webserver/logr/logr.go
generated: []
tests: []
depends_on: []
---

## Purpose

Two gin middlewares used by the dashboard web server ([[internal.webserver]]): one logs every request with a
`logr.Logger`, the other recovers from panics in handlers and logs them. Modelled on the `ginrus` package.
Package doc: "Package logr provides log handling using logr package. Code structure based on ginrus package."

## API

```go
package logr

import (
	"github.com/gin-gonic/gin"
	"github.com/go-logr/logr"
)

// Ginlogr returns a middleware that logs each request after it completes (B1–B3).
// timeFormat is a time package layout (e.g. time.RFC3339); utc selects UTC instead of local time.
func Ginlogr(logger logr.Logger, timeFormat string, utc bool) gin.HandlerFunc

// RecoveryWithLogr returns a middleware that recovers panics, logs them and responds 500 (B4–B7).
// stack controls whether the stack trace is logged.
func RecoveryWithLogr(logger logr.Logger, timeFormat string, utc, stack bool) gin.HandlerFunc
```

## Behavior

- **B1** `Ginlogr` captures the start time, `c.Request.URL.Path` and `RawQuery` **before** calling `c.Next()`
  (later middlewares may modify them), then computes latency; the end time is converted to UTC when `utc` is true.
- **B2** If the request accumulated gin errors (`c.Errors`), each error string is logged with
  `logger.Error(errors.New(<msg>), "Error")` and no info line is written.
- **B3** Otherwise one `logger.Info(<path>, ...)` line with key/value pairs, in this order: `status`
  (`c.Writer.Status()`), `method`, `path`, `query`, `ip` (`c.ClientIP()`), `user-agent`, `time` (end time formatted with
  `timeFormat`), `latency` (a `time.Duration`).
- **B4** `RecoveryWithLogr` wraps `c.Next()` in a deferred `recover()`. With no panic it does nothing.
- **B5** On panic: compute the timestamp (UTC if `utc`), dump the request headers with
  `httputil.DumpRequest(c.Request, false)`, and convert the panic value to an `error` (`fmt.Errorf("%v", v)` when it is not
  one).
- **B6** Broken connection: when the panic value is a `*net.OpError` whose wrapped error is an `*os.SyscallError` whose
  lower-cased text contains `broken pipe` or `connection reset by peer`, log an error (message = request path, keys `time`,
  `request`), record the error on the context (`c.Error`) and `c.Abort()` **without** writing a status.
- **B7** Any other panic: `logger.Error(err, "[Recovery from panic]", "time", ..., "request", ..., ["stack", string(debug.Stack())] )`
  — the `stack` key only when `stack` is true — then `c.AbortWithStatus(500)`.

## Freedom

- Internal structure; how the broken-pipe error is passed to `logger.Error` (the original type-asserts the panic value to
  `*os.SyscallError`, which would itself panic for a `*net.OpError`; a rewrite SHOULD log the unwrapped syscall error instead).

## Notes

- Nothing in the repository tests this package directly; it is exercised only through the dashboard server.
