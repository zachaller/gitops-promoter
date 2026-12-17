package utils

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
)

// ConfigureDefaultHTTPTransport replaces http.DefaultTransport with a clone that applies the process-wide TLS
// policy and, when SSL_CERT_FILE is set, trusts only the CAs in that file.
func ConfigureDefaultHTTPTransport() error {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("http.DefaultTransport is %T, expected *http.Transport", http.DefaultTransport)
	}
	clone := transport.Clone()
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{} //nolint:gosec // MinVersion comes from the process policy or Go defaults
	}
	ApplyProcessTLSConfig(clone.TLSClientConfig)

	if path := os.Getenv("SSL_CERT_FILE"); path != "" {
		data, err := os.ReadFile(path) //nolint:gosec // path is operator-provided configuration
		if err != nil {
			return fmt.Errorf("read TLS CA file %q: %w", path, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			return fmt.Errorf("parse TLS CA file %q: no certificates found", path)
		}
		clone.TLSClientConfig.RootCAs = pool
	}

	http.DefaultTransport = clone
	return nil
}
