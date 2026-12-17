package gitea

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"code.gitea.io/sdk/gitea"
	corev1 "k8s.io/api/core/v1"
	k8sV1 "k8s.io/api/core/v1"
)

// GetClient creates a Gitea SDK client for https://<domain>, authenticated either with the "token" key of the
// secret or with its "username" and "password" keys. Exactly one of the two methods must be configured.
func GetClient(domain string, secret k8sV1.Secret) (*gitea.Client, error) {
	token := string(secret.Data["token"])
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])

	options := make([]gitea.ClientOption, 0, 1)
	if token != "" {
		options = append(options, gitea.SetToken(token))
	}
	if username != "" && password != "" {
		options = append(options, gitea.SetBasicAuth(username, password))
	}

	switch len(options) {
	case 0:
		return nil, fmt.Errorf("missing token or user/password keys in the secret %q", secret.Name)
	case 1:
	default:
		return nil, fmt.Errorf("too many authentication methods in the secret %q, choose one between token or user/password", secret.Name)
	}

	client, err := gitea.NewClient("https://"+domain, options[0])
	if err != nil {
		return nil, fmt.Errorf("failed to create Gitea client: %w", err)
	}
	return client, nil
}

// ApplyHTTPAuth sets the Authorization header of an arbitrary Gitea API request from the secret.
func ApplyHTTPAuth(secret corev1.Secret, req *http.Request) error {
	if token := string(secret.Data["token"]); token != "" {
		req.Header.Set("Authorization", "token "+token)
		return nil
	}
	username := string(secret.Data["username"])
	password := string(secret.Data["password"])
	if username != "" && password != "" {
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(username+":"+password)))
		return nil
	}
	return errors.New("token or username/password required in secret for Gitea SCM auth")
}
