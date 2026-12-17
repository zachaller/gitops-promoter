---
specmd: 1
id: internal.version
title: Build version information
package: github.com/argoproj-labs/gitops-promoter/internal/version
dir: internal/version
implements:
  - internal/version/version.go
generated: []
tests:
  - internal/version/suite_test.go
  - internal/version/version_test.go
test_cmd: go test ./internal/version/
depends_on: []
---

## Purpose

Exposes the binary's version metadata (version string, build date, Go toolchain, platform) for the
`version` CLI command and the dashboard. Version and build date are injected at release time via
linker flags.

## API

```go
package version

// CommandCLI is the user-facing name of the gitops-promoter CLI binary.
const CommandCLI = "gitops-promoter"

// Set by -ldflags "-X" during release builds (see L1). MUST be package-level string variables
// with exactly these names, because .goreleaser*.yaml reference them by import path.
var (
	version   = "dev"
	buildDate = "unknown"
)

// Info contains gitops-promoter version information.
type Info struct {
	Version   string
	BuildDate string
	GoVersion string
	Compiler  string
	Platform  string
}

// Get returns the version information for the current binary (B1).
func Get() Info
```

## Behavior

- **B1** `Get` MUST return `Info{Version: version, BuildDate: buildDate, GoVersion: runtime.Version(),
  Compiler: runtime.Compiler, Platform: "<GOOS>/<GOARCH>"}` (from `runtime.GOOS` and `runtime.GOARCH`).
- **B2** Without linker flags, `Version` is `dev` and `BuildDate` is `unknown`.

## Literals

- **L1** Linker flag targets: `github.com/argoproj-labs/gitops-promoter/internal/version.version` and
  `github.com/argoproj-labs/gitops-promoter/internal/version.buildDate`.

## Freedom

- Nothing else; this unit is tiny.
