// Package certrotation issues and rotates the dashboard aggregation apiserver's serving certificate
// with the open-policy-agent cert-controller rotator. It runs inside the controller-manager, writes
// the CA, certificate and key into a pre-existing Secret mounted by the apiserver, and injects the CA
// into the APIService's spec.caBundle.
package certrotation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	"github.com/spf13/pflag"
	"k8s.io/apimachinery/pkg/types"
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

	certName = "tls.crt" // cert file / Secret key name
	keyName  = "tls.key" // key file / Secret key name

	caName         = "promoter-apiserver-ca"
	caOrganization = "gitops-promoter"

	markerDirPattern = "promoter-apiserver-cert-rotation-"
)

// Options configures serving-cert management for the dashboard aggregation apiserver.
type Options struct {
	SecretName     string // Secret (in Namespace) holding CA + serving cert; must already exist
	Namespace      string // namespace of the Secret and the apiserver Service (no flag; set by cmd)
	ServiceName    string // apiserver Service name, used for DNS names
	APIServiceName string // APIService whose caBundle is kept in sync
	Enabled        bool   // turns on serving-cert management
}

// NewOptions returns Options with the defaults.
func NewOptions() Options {
	return Options{
		SecretName:     DefaultSecretName,
		ServiceName:    DefaultServiceName,
		APIServiceName: DefaultAPIServiceName,
	}
}

// AddFlags registers the controller flags.
func (o *Options) AddFlags(fs *pflag.FlagSet) {
	fs.BoolVar(&o.Enabled, "apiserver-cert-rotation", o.Enabled,
		"Generate, rotate and inject the dashboard aggregation apiserver's serving certificate with the built-in cert-controller. "+
			"The CA and cert are written to --apiserver-cert-rotation-secret-name and the CA is injected into the APIService. "+
			"Leave disabled when the serving cert comes from cert-manager or is provided by you.")
	fs.StringVar(&o.SecretName, "apiserver-cert-rotation-secret-name", o.SecretName,
		"Name of the Secret the dashboard apiserver's CA and serving certificate are stored in.")
	fs.StringVar(&o.ServiceName, "apiserver-cert-rotation-service-name", o.ServiceName,
		"Name of the dashboard apiserver Service; used to build the serving certificate DNS names.")
	fs.StringVar(&o.APIServiceName, "apiserver-cert-rotation-apiservice-name", o.APIServiceName,
		"Name of the APIService whose caBundle is kept in sync with the generated CA.")
}

// Validate validates the options. It returns nil when rotation is disabled.
func (o *Options) Validate() error {
	if !o.Enabled {
		return nil
	}
	var errs []error
	if o.SecretName == "" {
		errs = append(errs, errors.New("--apiserver-cert-rotation-secret-name must be set when --apiserver-cert-rotation is enabled"))
	}
	if o.Namespace == "" {
		errs = append(errs, errors.New("apiserver cert rotation namespace must be set when --apiserver-cert-rotation is enabled"))
	}
	if o.ServiceName == "" {
		errs = append(errs, errors.New("--apiserver-cert-rotation-service-name must be set when --apiserver-cert-rotation is enabled"))
	}
	if o.APIServiceName == "" {
		errs = append(errs, errors.New("--apiserver-cert-rotation-apiservice-name must be set when --apiserver-cert-rotation is enabled"))
	}
	return errors.Join(errs...)
}

// newCertRotator builds the cert-controller CertRotator writing to certDir.
func (o *Options) newCertRotator(certDir string) *rotator.CertRotator {
	svc := o.ServiceName + "." + o.Namespace
	return &rotator.CertRotator{
		SecretKey: types.NamespacedName{
			Namespace: o.Namespace,
			Name:      o.SecretName,
		},
		CertDir:        certDir,
		CertName:       certName,
		KeyName:        keyName,
		CAName:         caName,
		CAOrganization: caOrganization,
		DNSName:        svc + ".svc",
		ExtraDNSNames:  []string{svc, svc + ".svc.cluster.local"},
		IsReady:        make(chan struct{}),
		Webhooks: []rotator.WebhookInfo{{
			Name: o.APIServiceName,
			Type: rotator.APIService,
		}},
		FieldOwner:             FieldManager,
		ControllerName:         FieldManager,
		RestartOnSecretRefresh: false,
		RequireLeaderElection:  true,
	}
}

// markerCertDir creates a temp dir holding empty files named certName and keyName. cert-controller
// waits for the cert file in CertDir before reporting ready; the controller-manager does not mount
// the Secret, so cert-controller is pointed at this marker dir instead.
func markerCertDir() (string, error) {
	dir, err := os.MkdirTemp("", markerDirPattern)
	if err != nil {
		return "", fmt.Errorf("failed to create cert rotation marker directory: %w", err)
	}
	for _, name := range []string{certName, keyName} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("failed to create cert rotation marker file: %w", err)
		}
	}
	return dir, nil
}

// AddToManager registers serving-cert rotation on mgr.
func AddToManager(mgr manager.Manager, opts *Options) error {
	markerDir, err := markerCertDir()
	if err != nil {
		return err
	}

	if err := mgr.Add(markerDirCleanup{dir: markerDir}); err != nil {
		_ = os.RemoveAll(markerDir)
		return fmt.Errorf("failed to add cert rotation marker directory cleanup: %w", err)
	}

	// A direct writer: the manager's client reads from a cache that partitions and strips
	// Secrets, and makes writes wait on that cache.
	writer, err := client.New(mgr.GetConfig(), client.Options{
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		FieldOwner: FieldManager,
	})
	if err != nil {
		_ = os.RemoveAll(markerDir)
		return fmt.Errorf("failed to create cert rotation client: %w", err)
	}

	if err := rotator.AddRotator(fieldOwnerManager{Manager: mgr, client: writer}, opts.newCertRotator(markerDir)); err != nil {
		_ = os.RemoveAll(markerDir)
		return fmt.Errorf("failed to add cert rotator: %w", err)
	}
	return nil
}

// fieldOwnerManager is mgr with GetClient replaced by the cert-rotation writer.
type fieldOwnerManager struct {
	manager.Manager
	client client.Client
}

// GetClient returns the cert-rotation writer.
func (m fieldOwnerManager) GetClient() client.Client {
	return m.client
}

// markerDirCleanup removes the marker dir when the manager stops.
type markerDirCleanup struct{ dir string }

// Start blocks until ctx is done, then removes the marker dir.
func (m markerDirCleanup) Start(ctx context.Context) error {
	<-ctx.Done()
	_ = os.RemoveAll(m.dir)
	return nil
}

// NeedLeaderElection returns false: every replica creates its own marker dir.
func (m markerDirCleanup) NeedLeaderElection() bool {
	return false
}
