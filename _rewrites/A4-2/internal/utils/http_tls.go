package utils

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// sslCertFileEnv names a PEM file whose certificates replace the system roots for the default transport.
const sslCertFileEnv = "SSL_CERT_FILE"

// ConfigureDefaultHTTPTransport replaces http.DefaultTransport with a clone that applies the process-wide
// TLS policy and, when SSL_CERT_FILE is set, trusts only the certificates in that file.
func ConfigureDefaultHTTPTransport() error {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("http.DefaultTransport is %T, expected *http.Transport", http.DefaultTransport)
	}
	transport := base.Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{} //nolint:gosec // MinVersion comes from the process TLS policy.
	}
	ApplyProcessTLSConfig(transport.TLSClientConfig)

	if path := os.Getenv(sslCertFileEnv); path != "" {
		data, err := os.ReadFile(path) //nolint:gosec // path is operator supplied.
		if err != nil {
			return fmt.Errorf("read TLS CA file %q: %w", path, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			return fmt.Errorf("parse TLS CA file %q: no certificates found", path)
		}
		transport.TLSClientConfig.RootCAs = pool
	}

	http.DefaultTransport = transport
	return nil
}
