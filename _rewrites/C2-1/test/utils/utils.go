/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package utils holds shell helpers used by the e2e suite.
package utils

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/onsi/ginkgo/v2"
)

const (
	prometheusOperatorVersion = "v0.68.0"
	prometheusOperatorURL     = "https://github.com/prometheus-operator/prometheus-operator/" +
		"releases/download/%s/bundle.yaml"

	certmanagerVersion = "v1.5.3"
	certmanagerURLTmpl = "https://github.com/jetstack/cert-manager/releases/download/%s/cert-manager.yaml"
)

func warnError(err error) {
	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "warning: %v\n", err)
}

func prometheusURL() string {
	return fmt.Sprintf(prometheusOperatorURL, prometheusOperatorVersion)
}

func certManagerURL() string {
	return fmt.Sprintf(certmanagerURLTmpl, certmanagerVersion)
}

// InstallPrometheusOperator runs `kubectl create -f <prometheus operator bundle URL>`.
func InstallPrometheusOperator() error {
	cmd := exec.CommandContext(context.Background(), "kubectl", "create", "-f", prometheusURL())
	_, err := Run(cmd)
	return err
}

// Run executes cmd from the project directory and returns its combined output.
func Run(cmd *exec.Cmd) ([]byte, error) {
	dir, _ := GetProjectDir()
	cmd.Dir = dir

	if err := os.Chdir(cmd.Dir); err != nil {
		_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "chdir dir: %s\n", err)
	}

	cmd.Env = append(os.Environ(), "GO111MODULE=on")
	command := strings.Join(cmd.Args, " ")
	_, _ = fmt.Fprintf(ginkgo.GinkgoWriter, "running: %s\n", command)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("%s failed with error: (%w) %s", command, err, string(output))
	}

	return output, nil
}

// UninstallPrometheusOperator runs `kubectl delete -f <bundle URL>`; errors are only logged as warnings.
func UninstallPrometheusOperator() {
	cmd := exec.CommandContext(context.Background(), "kubectl", "delete", "-f", prometheusURL())
	if _, err := Run(cmd); err != nil {
		warnError(err)
	}
}

// UninstallCertManager runs `kubectl delete -f <cert-manager URL>`; errors are only logged as warnings.
func UninstallCertManager() {
	cmd := exec.CommandContext(context.Background(), "kubectl", "delete", "-f", certManagerURL())
	if _, err := Run(cmd); err != nil {
		warnError(err)
	}
}

// InstallCertManager applies the cert-manager manifest and waits for its webhook deployment.
func InstallCertManager() error {
	cmd := exec.CommandContext(context.Background(), "kubectl", "apply", "-f", certManagerURL())
	if _, err := Run(cmd); err != nil {
		return err
	}
	// Wait for cert-manager-webhook to be ready, which can take time if cert-manager
	// was re-installed after uninstalling on a cluster.
	cmd = exec.CommandContext(context.Background(), "kubectl", "wait", "deployment.apps/cert-manager-webhook",
		"--for", "condition=Available",
		"--namespace", "cert-manager",
		"--timeout", "5m",
	)

	_, err := Run(cmd)
	return err
}

// LoadImageToKindClusterWithName runs `kind load docker-image <name> --name <cluster>`.
func LoadImageToKindClusterWithName(name string) error {
	cluster := "kind"
	if v, ok := os.LookupEnv("KIND_CLUSTER"); ok {
		cluster = v
	}
	kindOptions := []string{"load", "docker-image", name, "--name", cluster}
	cmd := exec.CommandContext(context.Background(), "kind", kindOptions...)
	_, err := Run(cmd)
	return err
}

// GetNonEmptyLines splits output on "\n" and drops empty elements.
func GetNonEmptyLines(output string) []string {
	var res []string
	for _, element := range strings.Split(output, "\n") {
		if element != "" {
			res = append(res, element)
		}
	}
	return res
}

// GetProjectDir returns the working directory with "/test/e2e" removed.
func GetProjectDir() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return wd, fmt.Errorf("failed to get current working directory: %w", err)
	}
	wd = strings.ReplaceAll(wd, "/test/e2e", "")
	return wd, nil
}
