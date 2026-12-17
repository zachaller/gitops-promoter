---
specmd: 1
id: test.utils
title: Shell helpers for the e2e suite (kubectl, kind, project directory)
package: github.com/argoproj-labs/gitops-promoter/test/utils
dir: test/utils
implements:
  - test/utils/utils.go
generated: []
tests: []
test_cmd: go vet ./test/utils/
depends_on: []
---

## Purpose

Small helpers used by the e2e suite ([[test.e2e]]) to run shell commands from the repository root, install and
remove cluster add-ons (Prometheus operator, cert-manager) with `kubectl`, and load images into a Kind cluster.
Command logs go to Ginkgo's `GinkgoWriter`.

## API

```go
package utils

import "os/exec"

// InstallPrometheusOperator runs `kubectl create -f <prometheus operator bundle URL>`.
func InstallPrometheusOperator() error

// UninstallPrometheusOperator runs `kubectl delete -f <bundle URL>`; errors are only logged as warnings.
func UninstallPrometheusOperator()

// InstallCertManager applies the cert-manager manifest and waits for its webhook deployment.
func InstallCertManager() error

// UninstallCertManager runs `kubectl delete -f <cert-manager URL>`; errors are only logged as warnings.
func UninstallCertManager()

// Run executes cmd from the project directory and returns its combined output.
func Run(cmd *exec.Cmd) ([]byte, error)

// LoadImageToKindClusterWithName runs `kind load docker-image <name> --name <cluster>`.
func LoadImageToKindClusterWithName(name string) error

// GetNonEmptyLines splits output on "\n" and drops empty elements.
func GetNonEmptyLines(output string) []string

// GetProjectDir returns the working directory with "/test/e2e" removed.
func GetProjectDir() (string, error)
```

## Behavior

- **B1** `Run(cmd)`: set `cmd.Dir` to `GetProjectDir()` (error ignored) and also `os.Chdir` there (a chdir
  failure is written to GinkgoWriter as `chdir dir: <err>\n`, not returned); set
  `cmd.Env = append(os.Environ(), "GO111MODULE=on")`; `command = strings.Join(cmd.Args, " ")` (so it includes
  the program name as `cmd.Args[0]`); write `running: <command>\n` to GinkgoWriter;
  return `cmd.CombinedOutput()`. On error return the output and
  `fmt.Errorf("%s failed with error: (%w) %s", command, err, string(output))`.
- **B2** `InstallPrometheusOperator`: `kubectl create -f https://github.com/prometheus-operator/prometheus-operator/releases/download/v0.68.0/bundle.yaml`
  via `Run`; returns its error.
- **B3** `InstallCertManager`: `kubectl apply -f https://github.com/jetstack/cert-manager/releases/download/v1.5.3/cert-manager.yaml`;
  on success `kubectl wait deployment.apps/cert-manager-webhook --for condition=Available --namespace cert-manager --timeout 5m`;
  returns the first error.
- **B4** Uninstall functions run `kubectl delete -f <same URL>`; on error they write `warning: <err>\n` to
  GinkgoWriter and return nothing.
- **B5** `LoadImageToKindClusterWithName(name)`: cluster = env `KIND_CLUSTER` if set (even empty), else `kind`;
  runs `kind load docker-image <name> --name <cluster>` via `Run`.
- **B6** `GetNonEmptyLines`: split on `\n`, keep non-empty elements in order; returns nil when none.
- **B7** `GetProjectDir`: `os.Getwd()`; on error return the (possibly empty) wd and
  `failed to get current working directory: %w`; otherwise replace every `/test/e2e` substring with `""`.

## Literals

- **L1** Versions: Prometheus operator `v0.68.0`, cert-manager `v1.5.3`; URL templates
  `https://github.com/prometheus-operator/prometheus-operator/releases/download/%s/bundle.yaml` and
  `https://github.com/jetstack/cert-manager/releases/download/%s/cert-manager.yaml`.

## Side Effects

- **X1** Spawns `kubectl`/`kind`/arbitrary processes; changes the process working directory in `Run`.

## Freedom

- Use of `exec.Command` vs `exec.CommandContext(context.Background(), ...)`; helper names (e.g. a
  warning-logging helper).

## Notes

- No tests exist for this package; it is exercised by the e2e suite.
