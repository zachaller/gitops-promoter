---
specmd: 1
id: test.scmserver.cmd
title: scmserver command-line entry point
package: github.com/argoproj-labs/gitops-promoter/test/scmserver/cmd
dir: test/scmserver/cmd
implements:
  - test/scmserver/cmd/main.go
generated: []
tests: []
test_cmd: go build -o /dev/null ./test/scmserver/cmd/
depends_on:
  - test.scmserver
---

## Purpose

The `scmserver` binary runs the fake SCM server of [[test.scmserver]] as a standalone process: one HTTPS
listener per provider on fixed default ports plus the plain-HTTP admin API. It is what the
`test/scmserver/Dockerfile` image (`make docker-build-scm-server`, image `scm-server:e2e`) runs in the Kind
cluster for the e2e suite ([[test.e2e]]), with args
`--public-host=scm-server.scm-server.svc --tls-cert=/tls/tls.crt --tls-key=/tls/tls.key --ca-cert=/tls/ca.crt`
and a readiness probe on `GET /healthz` of the admin port 9000.

## API

```go
package main

func main() // executes the cobra command; exits with status 1 when it returns an error
```

Only standard library, `github.com/spf13/cobra` and `test/scmserver` are imported. All other identifiers
(an options struct, the command constructor, `run`, TLS loading, de-duplication helper, default port table) are
unexported and free.

## Behavior

- **B1** Cobra command `Use: "scmserver"`, `SilenceUsage: true`, no positional args. Flags:

  | Flag | Default | Meaning |
  |---|---|---|
  | `--github-addr` | `:9001` | listen address of the github HTTPS API |
  | `--gitlab-addr` | `:9002` | gitlab |
  | `--azuredevops-addr` | `:9003` | azuredevops |
  | `--bitbucket-addr` | `:9004` | bitbucket (Cloud) |
  | `--gitea-addr` | `:9005` | gitea |
  | `--forgejo-addr` | `:9006` | forgejo |
  | `--bitbucketdatacenter-addr` | `:9007` | bitbucketdatacenter |
  | `--admin-addr` | `:9000` | plain HTTP admin API |
  | `--data-dir` | `""` | bare repo directory (empty = temporary, removed at shutdown) |
  | `--public-host` | `localhost` | host used in generated URLs (`Options.PublicHost`) |
  | `--hostnames` | none | string slice: extra DNS names / IPs for the self-generated serving cert |
  | `--tls-cert` | `""` | PEM serving certificate file |
  | `--tls-key` | `""` | PEM key file for `--tls-cert` |
  | `--ca-cert` | `""` | PEM CA file served at `/ca.pem` when `--tls-cert` is set |
  | `--ca-out` | `""` | write the CA clients must trust to this file |
  | `--config` | `""` | YAML/JSON preload file (`scmserver.LoadConfig`) |
  | `--token` | none | string slice, repeatable: token accepted by every provider |
  | `--log-level` | `info` | `debug`, `info`, `warn`, `error` |

  Per-provider flags are named `<string(provider)>-addr` for each of `scmserver.AllProviders`.
- **B2** `run` order:
  1. Parse `--log-level` with `slog.Level.UnmarshalText`; failure → `invalid --log-level: %w`. Logger =
     `slog` text handler on stderr at that level.
  2. Derive a context cancelled on SIGINT or SIGTERM.
  3. Build `scmserver.Options{Logger, Listen: <every provider flag>, AdminListen, DataDir, PublicHost}`.
  4. TLS: if `--tls-cert` is empty: `--tls-key` set → error `--tls-key requires --tls-cert`; else
     `GenerateCA("scmserver test CA")` (error `generate CA: %w`) and `GenerateServingCert` for the de-duplicated
     (whitespace-trimmed, empties dropped, first occurrence kept) list
     `[public-host, "localhost", "127.0.0.1", "::1", hostnames...]` (error
     `generate serving certificate: %w`); set CertPEM/KeyPEM/CAPEM. If `--tls-cert` is set: read it
     (`read --tls-cert: %w`), read `--tls-key` (`read --tls-key: %w`), and when `--ca-cert` is set read it into
     CAPEM (`read --ca-cert: %w`).
  5. `scmserver.New` (`create server: %w`), `Start` (`start server: %w`); only after a successful Start, defer
     `Shutdown` with a 10s timeout on `context.WithoutCancel(ctx)`, logging (not returning) a shutdown error as
     `logger.Error("shutdown", "error", err)`. A failed Start returns without calling Shutdown.
  6. If `--ca-out` is set and `len(srv.CAPEM()) > 0`: write it with mode 0600 (`write CA: %w`), log
     `logger.Info("wrote CA certificate", "path", <ca-out>)`.
  7. For each `--token`, `AddCredential{Provider: p, Token: token}` for every provider (`add token: %w`).
  8. If `--config` is set: `LoadConfig` (error returned unwrapped) then `ApplyConfig` (`apply config: %w`).
  9. Block until the context is done, then return nil (graceful exit 0 on SIGTERM).

## Errors

- **E1** Error message prefixes in B2 are normative. Any error makes `main` exit with status 1 (cobra prints it).

## Side Effects

- **X1** Binds the listed TCP ports, writes `--ca-out`, reads TLS/config files, logs to stderr.

## Freedom

- Help text wording, internal helper names, the order flags are registered in.
- Whether shutdown is deferred or explicit, as long as it happens with a 10s budget after the signal.

## Notes

- No tests exist for this package; `test_cmd` only checks it builds. Its behavior is exercised by the e2e suite
  through the container image.
