---
specmd: 1
id: ui.web
title: Embedded dashboard static assets
package: github.com/argoproj-labs/gitops-promoter/ui/web
dir: ui/web
implements:
  - ui/web/embed.go
generated: []
tests: []
depends_on: []
---

## Purpose

Go package that embeds the compiled dashboard SPA (built from `ui/dashboard` by `make build-dashboard`
or the Dockerfile's dashboard-builder stage, which copy the output into `ui/web/static/`) into the
controller binary. [[internal.webserver]] serves it via `fs.Sub(web.DashboardFS, "static")`.

## API

```go
package web

import "embed"

// DashboardFS contains the embedded dashboard static files.
//
//go:embed static
var DashboardFS embed.FS
```

## Behavior

- **B1** `DashboardFS` MUST embed the `static` directory with the `//go:embed static` directive, so the
  files are rooted at the path `static/` inside the FS (consumers call `fs.Sub(DashboardFS, "static")`
  and then expect `index.html`, `favicon.png` and an `assets/` subdirectory when a dashboard build is present).
- **B2** The package MUST compile without a dashboard build: `ui/web/static/placeholder.txt` is
  committed (and whitelisted in `.gitignore`, which ignores everything else under `ui/web/static/`),
  so `//go:embed static` always matches at least one file. The placeholder MUST NOT be deleted.

## Freedom

- Nothing else is in scope; the dashboard TypeScript sources are not part of this unit.
