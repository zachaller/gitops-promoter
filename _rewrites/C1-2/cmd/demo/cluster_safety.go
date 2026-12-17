package demo

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fatih/color"
	"k8s.io/client-go/tools/clientcmd"
)

// allowRemoteEnvVar, when set to exactly "true", lets the demo run against a non-local cluster.
const allowRemoteEnvVar = "GITOPS_PROMOTER_DEMO_ALLOW_REMOTE"

// localClusterPatterns are case-insensitive substrings identifying a local dev cluster.
var localClusterPatterns = []string{
	"kind-", "minikube", "docker-desktop", "docker-for-desktop", "rancher-desktop",
	"k3d-", "colima", "localhost", "127.0.0.1",
}

type clusterInfo struct {
	context string
	isLocal bool
}

// detectCluster inspects the current kubeconfig context and decides whether it points at a local cluster.
func detectCluster() (*clusterInfo, error) {
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{})

	rawConfig, err := clientConfig.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load kubeconfig: %w", err)
	}

	currentContext := rawConfig.CurrentContext
	if currentContext == "" {
		return nil, errors.New("no current context set")
	}

	info := &clusterInfo{
		context: currentContext,
		isLocal: matchesLocalPattern(currentContext),
	}

	if !info.isLocal {
		if ctx, ok := rawConfig.Contexts[currentContext]; ok && ctx != nil {
			if cluster, ok := rawConfig.Clusters[ctx.Cluster]; ok && cluster != nil {
				info.isLocal = matchesLocalPattern(cluster.Server)
			}
		}
	}

	return info, nil
}

// matchesLocalPattern reports whether s contains any of localClusterPatterns, ignoring case.
func matchesLocalPattern(s string) bool {
	lower := strings.ToLower(s)
	for _, pattern := range localClusterPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// validateClusterSafety refuses to continue against a non-local cluster unless explicitly allowed.
func validateClusterSafety() error {
	info, err := detectCluster()
	if err != nil {
		return fmt.Errorf("failed to check cluster: %w", err)
	}

	if info.isLocal {
		_, _ = color.New(color.FgGreen).Printf("✓ Local cluster detected: %s\n", info.context)
		return nil
	}

	return handleNonLocalCluster(info.context)
}

// handleNonLocalCluster warns about a non-local cluster and returns an error unless the override is set.
func handleNonLocalCluster(context string) error {
	red := color.New(color.FgRed)
	_, _ = red.Println()
	_, _ = red.Printf("⚠ WARNING: the current kubeconfig context %q does not look like a local cluster.\n", context)
	_, _ = red.Println("The demo installs Argo CD and GitOps Promoter and creates Secrets in the cluster.")
	_, _ = red.Printf("It is meant for local clusters only. To run it anyway, set %s=true.\n", allowRemoteEnvVar)
	_, _ = red.Println()

	if os.Getenv(allowRemoteEnvVar) != "true" {
		return errors.New("refusing to run on non-local cluster")
	}

	_, _ = color.New(color.FgYellow).Printf("%s=true is set; continuing on non-local cluster %q.\n", allowRemoteEnvVar, context)
	return nil
}
