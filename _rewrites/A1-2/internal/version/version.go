// Package version exposes build version information for the gitops-promoter binary.
package version

import (
	"fmt"
	"runtime"
)

// CommandCLI is the user-facing name of the gitops-promoter CLI binary.
const CommandCLI = "gitops-promoter"

// These are set via -ldflags "-X" during release builds.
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

// Get returns the version information for the current binary.
func Get() Info {
	return Info{
		Version:   version,
		BuildDate: buildDate,
		GoVersion: runtime.Version(),
		Compiler:  runtime.Compiler,
		Platform:  fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
	}
}
