// Command devcluster starts a throw-away Kubernetes API server for developing a controller against the
// conformance specs. It installs the CRDs, creates the controller namespace `promoter-system` and the
// ControllerConfiguration `promoter-controller-configuration`, and writes a kubeconfig whose current
// context uses that namespace. It also runs a stand-in for the CommitStatus controller: every CommitStatus
// gets a Ready=True condition (Ready=False with reason TestNotReady when spec.sha is
// badbadbadbadbadbadbadbadbadbadbadbadbad0), so parents that inherit readiness see realistic children.
//
// Usage:
//
//	devcluster [-dir DIR] [-requeue 5s] [-instance-id ID]
//
// It prints `export KUBECONFIG=...` and runs until interrupted (Ctrl-C or SIGTERM).
// Environment: CONFORMANCE_CRD_DIR (CRD YAML directory), CONFORMANCE_CONTROLLER_CONFIG (ControllerConfiguration
// YAML), KUBEBUILDER_ASSETS (directory with etcd and kube-apiserver).
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/conformance/harness"
)

func main() {
	dir := flag.String("dir", "", "directory for the kubeconfig (default: a new temporary directory)")
	requeue := flag.Duration("requeue", 5*time.Second, "spec.timedCommitStatus.workQueue.requeueDuration in the ControllerConfiguration")
	instanceID := flag.String("instance-id", "", "spec.instanceID in the ControllerConfiguration (default: unset)")
	flag.Parse()
	if *dir == "" {
		d, err := os.MkdirTemp("", "devcluster-")
		if err != nil {
			fail(err)
		}
		*dir = d
	}
	env, err := harness.Start(*dir, func(cc *promoterv1alpha1.ControllerConfiguration) {
		cc.Spec.TimedCommitStatus.WorkQueue.RequeueDuration = metav1.Duration{Duration: *requeue}
		if *instanceID != "" {
			cc.Spec.InstanceID = instanceID
		}
	})
	if err != nil {
		fail(err)
	}
	fmt.Printf("export KUBECONFIG=%s\n", env.Kubeconfig)
	fmt.Println("# API server is up. Press Ctrl-C (or send SIGTERM) to stop it.")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	env.Stop()
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "devcluster:", err)
	os.Exit(1)
}
