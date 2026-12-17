package utils

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// ConfigureDefaultHTTPTransport applies the process-wide TLS policy (and the SSL_CERT_FILE CA bundle, when set)
// to a clone of http.DefaultTransport and installs the clone as http.DefaultTransport.
func ConfigureDefaultHTTPTransport() error {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("http.DefaultTransport is %T, expected *http.Transport", http.DefaultTransport)
	}
	transport := base.Clone()
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{} //nolint:gosec // the process TLS policy is applied below
	}
	ApplyProcessTLSConfig(transport.TLSClientConfig)

	if path := os.Getenv("SSL_CERT_FILE"); path != "" {
		pem, err := os.ReadFile(path) //nolint:gosec // path comes from the operator's environment
		if err != nil {
			return fmt.Errorf("read TLS CA file %q: %w", path, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("parse TLS CA file %q: %w", path, errNoCertificates)
		}
		transport.TLSClientConfig.RootCAs = pool
	}

	http.DefaultTransport = transport
	return nil
}
