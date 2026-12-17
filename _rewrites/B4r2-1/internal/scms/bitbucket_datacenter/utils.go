package bitbucket_datacenter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"

	v1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// clientTimeout bounds each request to the Bitbucket DataCenter API.
const clientTimeout = 30 * time.Second

// Client is an HTTP client for the Bitbucket DataCenter/Server REST API.
type Client struct {
	httpClient *http.Client
	baseURL    string // "https://" + domain, no trailing slash
	authHeader string // full Authorization header value
}

// authHeaderFromSecret returns the Authorization header value for the secret: a bearer token when one is set,
// else basic auth from username and password. ok is false when neither is configured.
func authHeaderFromSecret(secret corev1.Secret) (string, bool) {
	if token := string(secret.Data["token"]); token != "" {
		return "Bearer " + token, true
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username != "" && password != "" {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password)), true
	}
	return "", false
}

// missingCredentialsError is returned when a secret has neither a token nor a username and password.
func missingCredentialsError(secretName string) error {
	return fmt.Errorf("secret %q must contain either 'token' or both 'username' and 'password'", secretName)
}

// GetClient creates a Bitbucket DataCenter client for the domain, authenticated with the secret.
func GetClient(domain string, secret corev1.Secret) (*Client, error) {
	authHeader, ok := authHeaderFromSecret(secret)
	if !ok {
		return nil, missingCredentialsError(secret.Name)
	}
	return &Client{
		baseURL:    "https://" + domain,
		httpClient: &http.Client{Timeout: clientTimeout},
		authHeader: authHeader,
	}, nil
}

// do sends one request and returns the status code and the full response body. Non-2xx statuses are not errors.
func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", c.authHeader)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return resp.StatusCode, respBody, nil
}

// ApplyHTTPAuth applies Bitbucket DataCenter authentication to the HTTP request: a bearer token, or basic auth.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	authHeader, ok := authHeaderFromSecret(secret)
	if !ok {
		return errors.New("token or username/password required in secret for Bitbucket DataCenter SCM auth")
	}
	req.Header.Set("Authorization", authHeader)
	return nil
}

// phaseToBuildState maps a commit status phase to a Bitbucket build state.
func phaseToBuildState(phase v1alpha1.CommitStatusPhase) string {
	switch phase {
	case v1alpha1.CommitPhaseSuccess:
		return "SUCCESSFUL"
	case v1alpha1.CommitPhasePending:
		return "INPROGRESS"
	default:
		return "FAILED"
	}
}

// statusForMetrics returns the status code to record, 500 when no response was received.
func statusForMetrics(status int) int {
	if status == 0 {
		return http.StatusInternalServerError
	}
	return status
}
