package forgejo

import (
	"errors"
	"fmt"
	"net/http"

	forgejo "codeberg.org/mvdkleijn/forgejo-sdk/forgejo/v2"
	corev1 "k8s.io/api/core/v1"
	k8sV1 "k8s.io/api/core/v1"
)

const (
	tokenSecretKey    = "token"
	usernameSecretKey = "username"
	passwordSecretKey = "password"
)

// GetClient creates a Forgejo SDK client for https://<domain>, authenticated with either the token or the
// username/password of the secret.
func GetClient(domain string, secret k8sV1.Secret) (*forgejo.Client, error) {
	token := string(secret.Data[tokenSecretKey])
	username := string(secret.Data[usernameSecretKey])
	password := string(secret.Data[passwordSecretKey])

	var options []forgejo.ClientOption
	if token != "" {
		options = append(options, forgejo.SetToken(token))
	}
	if username != "" && password != "" {
		options = append(options, forgejo.SetBasicAuth(username, password))
	}

	switch len(options) {
	case 0:
		return nil, fmt.Errorf("missing token or user/password keys in the secret %q", secret.Name)
	case 1:
	default:
		return nil, fmt.Errorf("too many authentication methods in the secret %q, choose one between token or user/password", secret.Name)
	}

	client, err := forgejo.NewClient("https://"+domain, options[0])
	if err != nil {
		return nil, fmt.Errorf("failed to create Forgejo client: %w", err)
	}
	return client, nil
}

// ApplyHTTPAuth sets the Authorization header of an arbitrary Forgejo API request from the secret.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	if token := string(secret.Data[tokenSecretKey]); token != "" {
		req.Header.Set("Authorization", "token "+token)
		return nil
	}
	username := string(secret.Data[usernameSecretKey])
	password := string(secret.Data[passwordSecretKey])
	if username != "" && password != "" {
		req.SetBasicAuth(username, password)
		return nil
	}
	return errors.New("token or username/password required in secret for Forgejo SCM auth")
}
