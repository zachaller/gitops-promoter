package demo

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	argoCDSecretTypeLabel = "argocd.argoproj.io/secret-type"
	repoWriteSecretName   = "repo-write-promoter"
	repoReadSecretName    = "repo-read-promoter"
)

// CreateRepoSecrets creates (or updates) the Argo CD repository read and write Secrets for the demo repository.
func CreateRepoSecrets(ctx context.Context, k8sClient kubernetes.Interface, credentials *Credentials, username, repoName string) error {
	repoURL := fmt.Sprintf("https://github.com/%s/%s", username, repoName)

	writeData := map[string]string{
		"githubAppPrivateKey": credentials.PrivateKey,
		"githubAppID":         credentials.AppID,
		"type":                "git",
		"url":                 repoURL,
	}
	writeLabels := map[string]string{argoCDSecretTypeLabel: "repository-write"}
	if err := CreateOrUpdateSecret(ctx, k8sClient, argoCDNamespace, repoWriteSecretName, writeData, writeLabels); err != nil {
		return fmt.Errorf("failed to create repo write secret: %w", err)
	}

	readData := map[string]string{
		"password": credentials.Token,
		"username": username,
		"type":     "git",
		"url":      repoURL,
	}
	readLabels := map[string]string{argoCDSecretTypeLabel: "repository"}
	if err := CreateOrUpdateSecret(ctx, k8sClient, argoCDNamespace, repoReadSecretName, readData, readLabels); err != nil {
		return fmt.Errorf("failed to create repo read secret: %w", err)
	}

	return nil
}

// CreateOrUpdateSecret creates an Opaque Secret with the given string data and labels, or updates it if it exists.
func CreateOrUpdateSecret(ctx context.Context, clientset kubernetes.Interface, namespace, name string, data map[string]string, labels map[string]string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
		},
		Type:       corev1.SecretTypeOpaque,
		StringData: data,
	}

	existing, err := clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if _, err := clientset.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("failed to create secret: %w", err)
		}
		setupLog.Info("created secret", "namespace", namespace, "name", name)
		return nil
	}

	secret.ResourceVersion = existing.ResourceVersion
	if _, err := clientset.CoreV1().Secrets(namespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("failed to update secret: %w", err)
	}
	setupLog.Info("updated secret", "namespace", namespace, "name", name)
	return nil
}

// CreateNamespace creates namespace, treating AlreadyExists as success.
func CreateNamespace(ctx context.Context, clientset kubernetes.Interface, namespace string) error {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}
	if _, err := clientset.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create namespace %s: %w", namespace, err)
	}
	return nil
}

// getKubeConfig returns the in-cluster config when available, else the config from $KUBECONFIG or ~/.kube/config.
func getKubeConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		if home, err := os.UserHomeDir(); err == nil {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("failed to build config: %w", err)
	}
	return cfg, nil
}

// createK8sClient builds a Kubernetes clientset from getKubeConfig.
func createK8sClient() (kubernetes.Interface, error) {
	cfg, err := getKubeConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get kube config: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create clientset: %w", err)
	}
	return clientset, nil
}
