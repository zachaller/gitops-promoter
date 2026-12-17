---
specmd: 1
id: internal.certrotation
title: Dashboard aggregation apiserver serving-cert rotation (cert-controller)
package: github.com/argoproj-labs/gitops-promoter/internal/certrotation
dir: internal/certrotation
implements:
  - internal/certrotation/certrotation.go
generated: []
tests:
  - internal/certrotation/certrotation_test.go
  - internal/certrotation/suite_test.go
test_cmd: go test ./internal/certrotation/
depends_on:
  - internal.utils
---

## Purpose

Issues and rotates the dashboard aggregation apiserver's serving certificate with
`github.com/open-policy-agent/cert-controller/pkg/rotator`. It runs inside the controller-manager
(which already reads Secrets), writes the CA/cert/key into a pre-existing Secret that the apiserver
mounts, and injects the CA into the APIService's `spec.caBundle`. Wired from `cmd` via
`NewOptions`, `AddFlags`, `Validate` and `AddToManager`.

## API

```go
package certrotation

import (
	"context"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	"github.com/spf13/pflag"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const (
	// DefaultSecretName is the Secret holding the dashboard apiserver's CA and serving cert.
	DefaultSecretName = "promoter-apiserver-serving-cert"
	// DefaultServiceName is the dashboard apiserver's Service.
	DefaultServiceName = "promoter-apiserver"
	// DefaultAPIServiceName is the dashboard's APIService.
	DefaultAPIServiceName = "v1alpha1.view.promoter.argoproj.io"
	// FieldManager is the field manager of every field the rotator writes.
	FieldManager = "promoter-apiserver-cert-rotator"

	certName = "tls.crt" // cert file / Secret key name (used by tests)
	keyName  = "tls.key" // key file / Secret key name (used by tests)
)

// Options configures serving-cert management for the dashboard aggregation apiserver.
type Options struct {
	SecretName     string // Secret (in Namespace) holding CA + serving cert; must already exist
	Namespace      string // namespace of the Secret and the apiserver Service (no flag; set by cmd)
	ServiceName    string // apiserver Service name, used for DNS names
	APIServiceName string // APIService whose caBundle is kept in sync
	Enabled        bool   // turns on serving-cert management
}

// NewOptions returns Options with the defaults (B1).
func NewOptions() Options

// AddFlags registers the controller flags (B2).
func (o *Options) AddFlags(fs *pflag.FlagSet)

// Validate validates the options (B3).
func (o *Options) Validate() error

// newCertRotator builds the cert-controller CertRotator (B4). Used by tests.
func (o *Options) newCertRotator(certDir string) *rotator.CertRotator

// markerCertDir creates a temp dir holding empty files named certName and keyName (B5).
func markerCertDir() (string, error)

// AddToManager registers serving-cert rotation on mgr (B6–B9).
func AddToManager(mgr manager.Manager, opts *Options) error

// fieldOwnerManager is mgr with GetClient replaced by the cert-rotation writer (B8).
type fieldOwnerManager struct {
	manager.Manager
	client client.Client
}

func (m fieldOwnerManager) GetClient() client.Client

// markerDirCleanup removes the marker dir when the manager stops (B7).
type markerDirCleanup struct{ dir string }

func (m markerDirCleanup) Start(ctx context.Context) error
func (m markerDirCleanup) NeedLeaderElection() bool // false
```

## Behavior

- **B1** `NewOptions` returns `{SecretName: DefaultSecretName, ServiceName: DefaultServiceName,
  APIServiceName: DefaultAPIServiceName}` with `Enabled` false and `Namespace` empty.
- **B2** `AddFlags` registers on `fs`, each defaulting to the current field value:
  | flag | field | type |
  |---|---|---|
  | `--apiserver-cert-rotation` | `Enabled` | bool |
  | `--apiserver-cert-rotation-secret-name` | `SecretName` | string |
  | `--apiserver-cert-rotation-service-name` | `ServiceName` | string |
  | `--apiserver-cert-rotation-apiservice-name` | `APIServiceName` | string |
  There is no flag for `Namespace`. The usage strings are user-visible (`promoter controller --help`) and
  MUST be exactly:
  - `--apiserver-cert-rotation`: `Generate, rotate and inject the dashboard aggregation apiserver's serving certificate with the built-in cert-controller. The CA and cert are written to --apiserver-cert-rotation-secret-name and the CA is injected into the APIService. Leave disabled when the serving cert comes from cert-manager or is provided by you.`
  - `--apiserver-cert-rotation-secret-name`: `Name of the Secret the dashboard apiserver's CA and serving certificate are stored in.`
  - `--apiserver-cert-rotation-service-name`: `Name of the dashboard apiserver Service; used to build the serving certificate DNS names.`
  - `--apiserver-cert-rotation-apiservice-name`: `Name of the APIService whose caBundle is kept in sync with the generated CA.`
- **B3** `Validate` returns nil when `Enabled` is false (regardless of other fields). When enabled it
  collects one error per empty field and returns `errors.Join` of them (nil if none):
  - SecretName: `--apiserver-cert-rotation-secret-name must be set when --apiserver-cert-rotation is enabled`
  - Namespace: `apiserver cert rotation namespace must be set when --apiserver-cert-rotation is enabled`
  - ServiceName: `--apiserver-cert-rotation-service-name must be set when --apiserver-cert-rotation is enabled`
  - APIServiceName: `--apiserver-cert-rotation-apiservice-name must be set when --apiserver-cert-rotation is enabled`
- **B4** `newCertRotator(certDir)` returns a `*rotator.CertRotator` with:
  `SecretKey = {Namespace: o.Namespace, Name: o.SecretName}`, `CertDir = certDir`,
  `CertName = "tls.crt"`, `KeyName = "tls.key"`, `CAName = "promoter-apiserver-ca"`,
  `CAOrganization = "gitops-promoter"`, `DNSName = "<service>.<namespace>.svc"`,
  `ExtraDNSNames = ["<service>.<namespace>", "<service>.<namespace>.svc.cluster.local"]`,
  `IsReady` a new non-nil `chan struct{}`, `Webhooks = [{Name: o.APIServiceName, Type: rotator.APIService}]`,
  `FieldOwner = FieldManager`, `ControllerName = FieldManager`, `RestartOnSecretRefresh = false`,
  `RequireLeaderElection = true`.
- **B5** `markerCertDir` creates a fresh temp directory (`os.MkdirTemp("", "promoter-apiserver-cert-rotation-")`)
  containing empty files `tls.crt` and `tls.key` (mode 0600) and returns its path. cert-controller
  waits for the cert file in `CertDir` before reporting ready and errors if it never appears; the
  controller-manager does not mount the Secret, so it points cert-controller at this marker dir.
  Errors are wrapped (`failed to create cert rotation marker directory: …` / `… marker file: …`).
- **B6** `AddToManager` creates the marker dir first (returning its error).
- **B7** It then `mgr.Add(markerDirCleanup{dir})`: a runnable that blocks until its context is done,
  removes the dir, and returns nil; `NeedLeaderElection()` is false (every replica creates the dir).
  On add failure remove the dir and return a wrapped error.
- **B8** It builds a direct (non-cached) writer with `client.New(mgr.GetConfig(), client.Options{Scheme:
  mgr.GetScheme(), Mapper: mgr.GetRESTMapper(), FieldOwner: FieldManager})` — NOT `mgr.GetClient()`,
  because the controller's cache partitions and strips Secrets and makes writes wait on the cache.
  It passes `fieldOwnerManager{Manager: mgr, client: writer}` (whose `GetClient` returns the writer)
  and `opts.newCertRotator(markerDir)` to `rotator.AddRotator`. On any failure after the dir was created,
  remove the dir and return a wrapped error.
- **B9** Observable integration outcome (envtest, running as ServiceAccount
  `system:serviceaccount:promoter-system:promoter-controller-manager` with the RBAC from
  `config/rbac/role.yaml` plus `config/apiserver/certs-builtin-controller/rbac.yaml`, which only grants
  `update` on the one Secret): the Secret gets `tls.crt`, `tls.key` and `ca.crt`; the serving cert's
  DNS names include `promoter-apiserver.promoter-system.svc` and
  `promoter-apiserver.promoter-system.svc.cluster.local`; the APIService `spec.caBundle` is set; managed
  fields for `FieldManager` include `f:tls.crt` on the Secret and `f:caBundle` on the APIService; the
  manager keeps running (no error) without cert files mounted, and returns nil when its context is cancelled.

## Freedom

- Wrapping message wording other than B3. (Flag help text is NOT free: see B2.)

## Notes

- The apiserver reloads its cert files from the mounted Secret, so no restart on rotation.
