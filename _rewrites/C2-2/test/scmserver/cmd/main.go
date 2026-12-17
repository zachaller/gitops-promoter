// Command scmserver runs the test SCM server (package test/scmserver) as a standalone process: one HTTPS listener
// per impersonated provider plus the plain-HTTP admin API.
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

// defaultAddrs are the default listen addresses of each provider's HTTPS API.
var defaultAddrs = map[scmserver.Provider]string{
	scmserver.GitHub:              ":9001",
	scmserver.GitLab:              ":9002",
	scmserver.AzureDevOps:         ":9003",
	scmserver.BitbucketCloud:      ":9004",
	scmserver.Gitea:               ":9005",
	scmserver.Forgejo:             ":9006",
	scmserver.BitbucketDataCenter: ":9007",
}

// shutdownTimeout bounds the graceful shutdown of the server.
const shutdownTimeout = 10 * time.Second

// options holds the command-line flags.
type options struct {
	providerAddrs map[scmserver.Provider]*string
	adminAddr     string
	dataDir       string
	publicHost    string
	hostnames     []string
	tlsCert       string
	tlsKey        string
	caCert        string
	caOut         string
	config        string
	tokens        []string
	logLevel      string
}

func main() {
	if err := newCommand().Execute(); err != nil {
		os.Exit(1)
	}
}

// newCommand builds the root cobra command.
func newCommand() *cobra.Command {
	opts := &options{providerAddrs: map[scmserver.Provider]*string{}}
	cmd := &cobra.Command{
		Use:          "scmserver",
		Short:        "Run the test SCM server",
		Long:         "Run a fake SCM server impersonating every supported provider, for e2e tests and local development.",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd.Context(), opts)
		},
	}

	flags := cmd.Flags()
	for _, p := range scmserver.AllProviders {
		def := defaultAddrs[p]
		opts.providerAddrs[p] = flags.String(string(p)+"-addr", def, fmt.Sprintf("listen address of the %s HTTPS API", p))
	}
	flags.StringVar(&opts.adminAddr, "admin-addr", ":9000", "listen address of the plain HTTP admin API")
	flags.StringVar(&opts.dataDir, "data-dir", "", "directory holding the bare git repositories (empty: a temporary directory removed at shutdown)")
	flags.StringVar(&opts.publicHost, "public-host", "localhost", "host name used in URLs the server generates")
	flags.StringSliceVar(&opts.hostnames, "hostnames", nil, "extra DNS names or IP addresses for the self-generated serving certificate")
	flags.StringVar(&opts.tlsCert, "tls-cert", "", "PEM serving certificate file (default: generate a CA and serving certificate)")
	flags.StringVar(&opts.tlsKey, "tls-key", "", "PEM private key file for --tls-cert")
	flags.StringVar(&opts.caCert, "ca-cert", "", "PEM CA certificate file served at /ca.pem when --tls-cert is set")
	flags.StringVar(&opts.caOut, "ca-out", "", "write the CA certificate clients must trust to this file")
	flags.StringVar(&opts.config, "config", "", "YAML or JSON file with credentials, repositories and webhooks to preload")
	flags.StringSliceVar(&opts.tokens, "token", nil, "token accepted by every provider (repeatable)")
	flags.StringVar(&opts.logLevel, "log-level", "info", "log level: debug, info, warn or error")
	return cmd
}

// run starts the server and blocks until SIGINT or SIGTERM.
func run(parent context.Context, opts *options) error {
	var level slog.Level
	if err := level.UnmarshalText([]byte(opts.logLevel)); err != nil {
		return fmt.Errorf("invalid --log-level: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	serverOpts := scmserver.Options{
		Logger:      logger,
		Listen:      map[scmserver.Provider]string{},
		AdminListen: opts.adminAddr,
		DataDir:     opts.dataDir,
		PublicHost:  opts.publicHost,
	}
	for p, addr := range opts.providerAddrs {
		serverOpts.Listen[p] = *addr
	}

	if err := loadTLS(opts, &serverOpts); err != nil {
		return err
	}

	srv, err := scmserver.New(ctx, serverOpts)
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}
	if err := srv.Start(ctx); err != nil {
		return fmt.Errorf("start server: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown failed", "error", err)
		}
	}()

	if opts.caOut != "" {
		if ca := srv.CAPEM(); len(ca) > 0 {
			if err := os.WriteFile(opts.caOut, ca, 0o600); err != nil {
				return fmt.Errorf("write CA: %w", err)
			}
			logger.Info("wrote CA certificate", "path", opts.caOut)
		}
	}

	for _, token := range opts.tokens {
		for _, p := range scmserver.AllProviders {
			if err := srv.AddCredential(scmserver.Credential{Provider: p, Token: token}); err != nil {
				return fmt.Errorf("add token: %w", err)
			}
		}
	}

	if opts.config != "" {
		cfg, err := scmserver.LoadConfig(opts.config)
		if err != nil {
			return err
		}
		if err := srv.ApplyConfig(ctx, cfg); err != nil {
			return fmt.Errorf("apply config: %w", err)
		}
	}

	<-ctx.Done()
	return nil
}

// loadTLS fills the certificate fields of serverOpts, either from the files given on the command line or from a
// freshly generated CA and serving certificate.
func loadTLS(opts *options, serverOpts *scmserver.Options) error {
	if opts.tlsCert == "" {
		if opts.tlsKey != "" {
			return errors.New("--tls-key requires --tls-cert")
		}
		caPEM, caKey, err := scmserver.GenerateCA("scmserver test CA")
		if err != nil {
			return fmt.Errorf("generate CA: %w", err)
		}
		hosts := dedupe(append([]string{opts.publicHost, "localhost", "127.0.0.1", "::1"}, opts.hostnames...))
		certPEM, keyPEM, err := scmserver.GenerateServingCert(caPEM, caKey, hosts)
		if err != nil {
			return fmt.Errorf("generate serving certificate: %w", err)
		}
		serverOpts.CertPEM = certPEM
		serverOpts.KeyPEM = keyPEM
		serverOpts.CAPEM = caPEM
		return nil
	}

	certPEM, err := os.ReadFile(opts.tlsCert)
	if err != nil {
		return fmt.Errorf("read --tls-cert: %w", err)
	}
	keyPEM, err := os.ReadFile(opts.tlsKey)
	if err != nil {
		return fmt.Errorf("read --tls-key: %w", err)
	}
	serverOpts.CertPEM = certPEM
	serverOpts.KeyPEM = keyPEM
	if opts.caCert != "" {
		caPEM, err := os.ReadFile(opts.caCert)
		if err != nil {
			return fmt.Errorf("read --ca-cert: %w", err)
		}
		serverOpts.CAPEM = caPEM
	}
	return nil
}

// dedupe trims whitespace, drops empty entries and keeps the first occurrence of each value.
func dedupe(values []string) []string {
	seen := map[string]struct{}{}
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
