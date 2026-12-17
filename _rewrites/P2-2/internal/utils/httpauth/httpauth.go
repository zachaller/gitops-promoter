// Package httpauth provides helpers that authenticate outgoing HTTP requests using credentials stored in
// Kubernetes secrets or the credentials of an SCM provider.
package httpauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"time"

	"golang.org/x/oauth2/clientcredentials"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/log"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/azuredevops"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_cloud"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/bitbucket_datacenter"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/forgejo"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitea"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/github"
	"github.com/argoproj-labs/gitops-promoter/internal/scms/gitlab"
	"github.com/argoproj-labs/gitops-promoter/internal/utils"
)

// Secret data keys.
const (
	UsernameKey     = "username"
	PasswordKey     = "password"
	TokenKey        = "token"
	ClientIDKey     = "clientID"
	ClientSecretKey = "clientSecret"
	TLSCertKey      = "tls.crt"
	TLSKeyKey       = "tls.key"
	TLSCAKey        = "ca.crt"
)

// OAuth2Config configures the client-credentials flow.
type OAuth2Config struct {
	// SecretName is the name of the secret containing client credentials (informative; not read here).
	SecretName string
	// TokenURL is the OAuth2 token endpoint.
	TokenURL string
	// Scopes are the OAuth2 scopes to request.
	Scopes []string
}

// GetSecretValue returns the value stored under key in the secret's Data.
func GetSecretValue(secret *corev1.Secret, key string) (string, error) {
	if secret != nil && secret.Data != nil {
		if value, ok := secret.Data[key]; ok {
			return string(value), nil
		}
	}
	name := ""
	if secret != nil {
		name = secret.Name
	}
	return "", fmt.Errorf("key %q not found in secret %q", key, name)
}

// ApplyBasicAuth sets an HTTP Basic Authorization header from the secret's username and password.
func ApplyBasicAuth(ctx context.Context, secret *corev1.Secret, req *http.Request) error {
	username, err := GetSecretValue(secret, UsernameKey)
	if err != nil {
		return fmt.Errorf("failed to get username from secret: %w", err)
	}
	password, err := GetSecretValue(secret, PasswordKey)
	if err != nil {
		return fmt.Errorf("failed to get password from secret: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	req.Header.Set("Authorization", "Basic "+encoded)
	log.FromContext(ctx).V(4).Info("Applied basic auth to request")
	return nil
}

// ApplyBearerAuth sets an HTTP Bearer Authorization header from the secret's token.
func ApplyBearerAuth(ctx context.Context, secret *corev1.Secret, req *http.Request) error {
	token, err := GetSecretValue(secret, TokenKey)
	if err != nil {
		return fmt.Errorf("failed to get token from secret: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	log.FromContext(ctx).V(4).Info("Applied bearer auth to request")
	return nil
}

// ApplyOAuth2Auth obtains an access token using the OAuth2 client-credentials flow and sets it as a Bearer
// Authorization header.
func ApplyOAuth2Auth(ctx context.Context, secret *corev1.Secret, config *OAuth2Config, req *http.Request) error {
	if config == nil {
		return errors.New("OAuth2 config is required")
	}
	clientID, err := GetSecretValue(secret, ClientIDKey)
	if err != nil {
		return fmt.Errorf("failed to get client ID from secret: %w", err)
	}
	clientSecret, err := GetSecretValue(secret, ClientSecretKey)
	if err != nil {
		return fmt.Errorf("failed to get client secret from secret: %w", err)
	}

	ccConfig := clientcredentials.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     config.TokenURL,
		Scopes:       config.Scopes,
	}
	token, err := ccConfig.TokenSource(ctx).Token()
	if err != nil {
		return fmt.Errorf("failed to obtain OAuth2 access token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	log.FromContext(ctx).V(4).Info("Applied OAuth2 auth to request", "tokenURL", config.TokenURL)
	return nil
}

// BuildTLSClient builds an HTTP client that presents the secret's client certificate (mutual TLS) and, when
// the secret has a CA bundle, trusts only those CAs.
func BuildTLSClient(ctx context.Context, secret *corev1.Secret, timeout time.Duration) (*http.Client, error) {
	certPEM, err := GetSecretValue(secret, TLSCertKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get certificate from secret: %w", err)
	}
	keyPEM, err := GetSecretValue(secret, TLSKeyKey)
	if err != nil {
		return nil, fmt.Errorf("failed to get private key from secret: %w", err)
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, fmt.Errorf("failed to load client certificate: %w", err)
	}

	tlsConfig := &tls.Config{Certificates: []tls.Certificate{cert}} //nolint:gosec // MinVersion is set by the process-wide TLS policy
	utils.ApplyProcessTLSConfig(tlsConfig)

	if ca, ok := secret.Data[TLSCAKey]; ok && len(ca) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, errors.New("failed to parse CA certificate")
		}
		tlsConfig.RootCAs = pool
	}

	log.FromContext(ctx).V(4).Info("Built TLS client", "timeout", timeout)
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
	}, nil
}

// ApplySCMAuth authenticates req with the given SCM provider's credentials (B6). For GitHub it
// returns a client to use instead of mutating req; otherwise it mutates req and returns (nil, nil).
func ApplySCMAuth(ctx context.Context, scmProvider promoterv1alpha1.GenericScmProvider, secret corev1.Secret, req *http.Request, gitRepo *promoterv1alpha1.GitRepository) (*http.Client, error) {
	spec := scmProvider.GetSpec()
	switch {
	case spec.GitHub != nil:
		transport, err := github.ApplyHTTPAuth(ctx, scmProvider, secret, gitRepo)
		if err != nil {
			return nil, fmt.Errorf("failed to build GitHub auth transport: %w", err)
		}
		return &http.Client{Transport: transport}, nil
	case spec.GitLab != nil:
		if err := gitlab.ApplyHTTPAuth(secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply GitLab SCM auth: %w", err)
		}
		return nil, nil
	case spec.Forgejo != nil:
		if err := forgejo.ApplyHTTPAuth(secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply Forgejo SCM auth: %w", err)
		}
		return nil, nil
	case spec.Gitea != nil:
		if err := gitea.ApplyHTTPAuth(secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply Gitea SCM auth: %w", err)
		}
		return nil, nil
	case spec.BitbucketCloud != nil:
		if err := bitbucket_cloud.ApplyHTTPAuth(secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply Bitbucket Cloud SCM auth: %w", err)
		}
		return nil, nil
	case spec.BitbucketDataCenter != nil:
		if err := bitbucket_datacenter.ApplyHTTPAuth(secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply Bitbucket DataCenter SCM auth: %w", err)
		}
		return nil, nil
	case spec.AzureDevOps != nil:
		if err := azuredevops.ApplyHTTPAuth(ctx, scmProvider, secret, req); err != nil {
			return nil, fmt.Errorf("failed to apply Azure DevOps SCM auth: %w", err)
		}
		return nil, nil
	case spec.Fake != nil:
		return nil, nil
	default:
		return nil, errors.New("unknown SCM provider type for scm")
	}
}
