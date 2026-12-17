---
specmd: 1
id: internal.utils.httpauth
title: HTTP request authentication from Kubernetes secrets and SCM providers
package: github.com/argoproj-labs/gitops-promoter/internal/utils/httpauth
dir: internal/utils/httpauth
implements:
  - internal/utils/httpauth/httpauth.go
generated: []
tests:
  - internal/utils/httpauth/httpauth_test.go
  - internal/utils/httpauth/suite_test.go
test_cmd: go test ./internal/utils/httpauth/
depends_on:
  - api.v1alpha1
  - internal.utils
  - internal.scms.github
  - internal.scms.gitlab
  - internal.scms.gitea
  - internal.scms.forgejo
  - internal.scms.azuredevops
  - internal.scms.bitbucket_cloud
  - internal.scms.bitbucket_datacenter
---

## Purpose

Helpers that authenticate outgoing HTTP requests made by the WebRequestCommitStatus controller
([[internal.controller--webrequestcommitstatus]]) and [[internal.webrequest]]: Basic, Bearer,
OAuth2 client-credentials, mutual TLS, and "use the SCM provider's credentials", where the request
is authenticated the same way the SCM provider's own API client would do it. Secrets use fixed key
names.

## API

```go
package httpauth

import (
	"context"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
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

func ApplyBasicAuth(ctx context.Context, secret *corev1.Secret, req *http.Request) error                                   // B2
func ApplyBearerAuth(ctx context.Context, secret *corev1.Secret, req *http.Request) error                                  // B3
func ApplyOAuth2Auth(ctx context.Context, secret *corev1.Secret, config *OAuth2Config, req *http.Request) error             // B4
func BuildTLSClient(ctx context.Context, secret *corev1.Secret, timeout time.Duration) (*http.Client, error)                // B5
func GetSecretValue(secret *corev1.Secret, key string) (string, error)                                                     // B1

// ApplySCMAuth authenticates req with the given SCM provider's credentials (B6). For GitHub it
// returns a client to use instead of mutating req; otherwise it mutates req and returns (nil, nil).
func ApplySCMAuth(ctx context.Context, scmProvider promoterv1alpha1.GenericScmProvider, secret corev1.Secret, req *http.Request, gitRepo *promoterv1alpha1.GitRepository) (*http.Client, error)
```

## Behavior

- **B1** `GetSecretValue(secret, key)`: when `secret.Data` has the key (even with an empty value) return
  `string(value)`; otherwise error `key "<key>" not found in secret "<secret.Name>"`. `StringData` is not read.
- **B2** `ApplyBasicAuth`: read `username` (error → `failed to get username from secret: <err>`) then
  `password` (error → `failed to get password from secret: <err>`); set header
  `Authorization: Basic <base64.StdEncoding(username + ":" + password)>` (replacing any existing value).
- **B3** `ApplyBearerAuth`: read `token` (error → `failed to get token from secret: <err>`); set
  `Authorization: Bearer <token>`.
- **B4** `ApplyOAuth2Auth`:
  1. `config == nil` → error `OAuth2 config is required` (checked before reading the secret).
  2. read `clientID` (error → `failed to get client ID from secret: <err>`), then `clientSecret`
     (error → `failed to get client secret from secret: <err>`).
  3. obtain a token with `golang.org/x/oauth2/clientcredentials.Config{ClientID, ClientSecret,
     TokenURL: config.TokenURL, Scopes: config.Scopes}.TokenSource(ctx).Token()` (a POST to TokenURL);
     error → `failed to obtain OAuth2 access token: <err>`.
  4. set `Authorization: Bearer <token.AccessToken>`.
- **B5** `BuildTLSClient(secret, timeout)`:
  1. read `tls.crt` (error → `failed to get certificate from secret: <err>`) and `tls.key`
     (error → `failed to get private key from secret: <err>`);
  2. `tls.X509KeyPair(cert, key)` (error → `failed to load client certificate: <err>`);
  3. build `&tls.Config{Certificates: []tls.Certificate{cert}}` and then call
     `utils.ApplyProcessTLSConfig(cfg)` so the process-wide TLS policy (min version, cipher suites,
     curve preferences set via `utils.SetProcessTLSSettings`) is applied;
  4. if `secret.Data["ca.crt"]` exists and is non-empty: a new `x509.CertPool` with those PEM certs
     becomes `RootCAs`; if no certificate can be parsed → error `failed to parse CA certificate`.
     Without `ca.crt`, RootCAs stays nil (system roots);
  5. return `&http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: cfg}}` — the
     transport MUST be a `*http.Transport` whose `TLSClientConfig` is that config.
- **B6** `ApplySCMAuth`: `spec := scmProvider.GetSpec()`; the first non-nil provider field, checked in
  this order, decides:
  | spec field | action | returns |
  |---|---|---|
  | `GitHub` | `github.ApplyHTTPAuth(ctx, scmProvider, secret, gitRepo)` → transport | `&http.Client{Transport: transport}`, nil; error → `failed to build GitHub auth transport: <err>` |
  | `GitLab` | `gitlab.ApplyHTTPAuth(secret, req)` | nil, nil; error → `failed to apply GitLab SCM auth: <err>` |
  | `Forgejo` | `forgejo.ApplyHTTPAuth(secret, req)` | nil, nil; error → `failed to apply Forgejo SCM auth: <err>` |
  | `Gitea` | `gitea.ApplyHTTPAuth(secret, req)` | nil, nil; error → `failed to apply Gitea SCM auth: <err>` |
  | `BitbucketCloud` | `bitbucket_cloud.ApplyHTTPAuth(secret, req)` | nil, nil; error → `failed to apply Bitbucket Cloud SCM auth: <err>` |
  | `BitbucketDataCenter` | `bitbucket_datacenter.ApplyHTTPAuth(secret, req)` | nil, nil; error → `failed to apply Bitbucket DataCenter SCM auth: <err>` |
  | `AzureDevOps` | `azuredevops.ApplyHTTPAuth(ctx, scmProvider, secret, req)` | nil, nil; error → `failed to apply Azure DevOps SCM auth: <err>` |
  | `Fake` | nothing (no header set) | nil, nil |
  | none | — | nil, error `unknown SCM provider type for scm` |
  On every error path the first return value is nil. The provider-specific header formats are owned
  by those packages; as observed through this function: GitLab `Private-Token: <token>` (no
  Authorization); Forgejo/Gitea `Authorization: token <token>` when `token` is set, else Basic
  `username:password`, else an error; Bitbucket Cloud `Authorization: Bearer <token>`; Azure DevOps
  (PAT) `Authorization: Basic base64(":" + token)`.

## Errors

- **E1** Error strings in B1–B6 are normative in substance; tests match by substring:
  `key "missing" not found` plus the secret name, `username`, `password`, `token`,
  `OAuth2 config is required`, `client ID`, `certificate`, `private key`, `Forgejo`, `Gitea`,
  `unknown SCM provider`. All wrapped errors use `%w`.

## Literals

| Key | Value |
|---|---|
| Basic | `Authorization: Basic <b64(user:pass)>` |
| Bearer / OAuth2 | `Authorization: Bearer <token>` |
| secret keys | `username`, `password`, `token`, `clientID`, `clientSecret`, `tls.crt`, `tls.key`, `ca.crt` |

## Side Effects

- **X1** `ApplyOAuth2Auth` performs an HTTP POST to `config.TokenURL`; nothing else performs I/O except
  the GitHub/Azure DevOps delegates (token exchange).

## Examples

- **EX1** Secret `{username: user, password: pass}` → `Authorization: Basic dXNlcjpwYXNz`.
- **EX2** OAuth2 token server answering `{"access_token":"oauth2-access-token","token_type":"Bearer","expires_in":3600}`
  → `Authorization: Bearer oauth2-access-token`.
- **EX3** With process TLS settings `MinVersion: "VersionTLS13"`, `CurvePreferences: [X25519]`,
  `BuildTLSClient(..., 10s)` → client.Timeout 10s, transport TLS MinVersion `tls.VersionTLS13`,
  CurvePreferences `[tls.X25519]`.

## Freedom

- Log messages (V(4) info logs) and whether a logger is used.
- Whether OAuth2 tokens are cached across calls (the original creates a new token source per call).
- Structure of the provider switch, as long as the precedence order of B6 holds.
