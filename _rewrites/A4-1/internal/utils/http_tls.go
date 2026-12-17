package utils

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// ConfigureDefaultHTTPTransport replaces http.DefaultTransport with a clone that applies the process-wide
// TLS policy and, when SSL_CERT_FILE is set, trusts only the CAs in that file.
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

	if caFile := os.Getenv("SSL_CERT_FILE"); caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // path comes from the operator-controlled environment
		if err != nil {
			return fmt.Errorf("read TLS CA file %q: %w", caFile, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return fmt.Errorf("parse TLS CA file %q: no certificates found", caFile)
		}
		transport.TLSClientConfig.RootCAs = pool
	}

	http.DefaultTransport = transport
	return nil
}
