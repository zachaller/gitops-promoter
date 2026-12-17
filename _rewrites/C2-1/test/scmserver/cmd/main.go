// Command scmserver runs the test SCM server as a standalone process: one HTTPS listener per impersonated provider
// plus the plain HTTP admin API. It is used by the e2e suite and for local development.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/argoproj-labs/gitops-promoter/test/scmserver"
)

// shutdownTimeout bounds how long a graceful shutdown may take.
const shutdownTimeout = 10 * time.Second

// defaultAddrs are the default listen addresses of the provider HTTPS listeners.
var defaultAddrs = map[scmserver.Provider]string{
	scmserver.GitHub:              ":9001",
	scmserver.GitLab:              ":9002",
	scmserver.AzureDevOps:         ":9003",
	scmserver.BitbucketCloud:      ":9004",
	scmserver.Gitea:               ":9005",
	scmserver.Forgejo:             ":9006",
	scmserver.BitbucketDataCenter: ":9007",
}

type options struct {
	addrs      map[scmserver.Provider]*string
	adminAddr  string
	dataDir    string
	publicHost string
	hostnames  []string
	tlsCert    string
	tlsKey     string
	caCert     string
	caOut      string
	config     string
	tokens     []string
	logLevel   string
}

func main() {
	if err := newCommand().Execute(); err != nil {
		os.Exit(1)
	}
}

func newCommand() *cobra.Command {
	o := &options{addrs: map[scmserver.Provider]*string{}}
	cmd := &cobra.Command{
		Use:          "scmserver",
		Short:        "Run the test SCM server impersonating every supported SCM provider",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), o)
		},
	}

	f := cmd.Flags()
	for _, p := range scmserver.AllProviders {
		addr := new(string)
		o.addrs[p] = addr
		f.StringVar(addr, string(p)+"-addr", defaultAddrs[p], fmt.Sprintf("listen address of the %s HTTPS API", p))
	}
	f.StringVar(&o.adminAddr, "admin-addr", ":9000", "listen address of the plain HTTP admin API")
	f.StringVar(&o.dataDir, "data-dir", "", "directory holding the bare git repositories (empty: a temporary directory removed at shutdown)")
	f.StringVar(&o.publicHost, "public-host", "localhost", "host name used in URLs the server generates")
	f.StringSliceVar(&o.hostnames, "hostnames", nil, "extra DNS names or IP addresses for the self-generated serving certificate")
	f.StringVar(&o.tlsCert, "tls-cert", "", "PEM serving certificate file (default: a self-generated certificate)")
	f.StringVar(&o.tlsKey, "tls-key", "", "PEM private key file for --tls-cert")
	f.StringVar(&o.caCert, "ca-cert", "", "PEM CA certificate file served at /ca.pem when --tls-cert is set")
	f.StringVar(&o.caOut, "ca-out", "", "write the CA certificate clients must trust to this file")
	f.StringVar(&o.config, "config", "", "YAML or JSON file preloading server state")
	f.StringSliceVar(&o.tokens, "token", nil, "token accepted by every provider (repeatable)")
	f.StringVar(&o.logLevel, "log-level", "info", "log level: debug, info, warn or error")
	return cmd
}

func run(parent context.Context, o *options) error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(o.logLevel)); err != nil {
		return fmt.Errorf("invalid --log-level: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := scmserver.Options{
		Logger:      logger,
		Listen:      map[scmserver.Provider]string{},
		AdminListen: o.adminAddr,
		DataDir:     o.dataDir,
		PublicHost:  o.publicHost,
	}
	for p, addr := range o.addrs {
		opts.Listen[p] = *addr
	}

	if err := loadTLS(o, &opts); err != nil {
		return err
	}

	srv, err := scmserver.New(ctx, opts)
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}
	if err := srv.Start(ctx); err != nil {
		shutdown(srv, logger)
		return fmt.Errorf("start server: %w", err)
	}
	defer shutdown(srv, logger)

	if o.caOut != "" {
		if ca := srv.CAPEM(); len(ca) > 0 {
			if err := os.WriteFile(o.caOut, ca, 0o600); err != nil {
				return fmt.Errorf("write CA: %w", err)
			}
			logger.Info("wrote CA certificate", "path", o.caOut)
		}
	}

	for _, token := range o.tokens {
		for _, p := range scmserver.AllProviders {
			if err := srv.AddCredential(scmserver.Credential{Provider: p, Token: token}); err != nil {
				return fmt.Errorf("add token: %w", err)
			}
		}
	}

	if o.config != "" {
		cfg, err := scmserver.LoadConfig(o.config)
		if err != nil {
			return err //nolint:wrapcheck // LoadConfig already describes the failure
		}
		if err := srv.ApplyConfig(ctx, cfg); err != nil {
			return fmt.Errorf("apply config: %w", err)
		}
	}

	<-ctx.Done()
	return nil
}

// shutdown stops the server with a bounded budget on a context that is not canceled by the signal.
func shutdown(srv *scmserver.Server, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("shutdown failed", "error", err)
	}
}

// loadTLS fills the certificate fields of opts from the TLS flags, generating a CA and serving certificate when no
// certificate file is given.
func loadTLS(o *options, opts *scmserver.Options) error {
	if o.tlsCert == "" {
		if o.tlsKey != "" {
			return errors.New("--tls-key requires --tls-cert")
		}
		caPEM, caKey, err := scmserver.GenerateCA("scmserver test CA")
		if err != nil {
			return fmt.Errorf("generate CA: %w", err)
		}
		hosts := dedupe(append([]string{o.publicHost, "localhost", "127.0.0.1", "::1"}, o.hostnames...))
		certPEM, keyPEM, err := scmserver.GenerateServingCert(caPEM, caKey, hosts)
		if err != nil {
			return fmt.Errorf("generate serving certificate: %w", err)
		}
		opts.CertPEM, opts.KeyPEM, opts.CAPEM = certPEM, keyPEM, caPEM
		return nil
	}

	certPEM, err := os.ReadFile(o.tlsCert)
	if err != nil {
		return fmt.Errorf("read --tls-cert: %w", err)
	}
	keyPEM, err := os.ReadFile(o.tlsKey)
	if err != nil {
		return fmt.Errorf("read --tls-key: %w", err)
	}
	opts.CertPEM, opts.KeyPEM = certPEM, keyPEM
	if o.caCert != "" {
		caPEM, err := os.ReadFile(o.caCert)
		if err != nil {
			return fmt.Errorf("read --ca-cert: %w", err)
		}
		opts.CAPEM = caPEM
	}
	return nil
}

// dedupe trims whitespace, drops empty entries and keeps the first occurrence of each value.
func dedupe(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
