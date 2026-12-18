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
//	devcluster -full [-dir DIR] [-scm-server PATH] [-scm-token TOKEN] [-scm-port-base 9000] [-webhook-addr 127.0.0.1:3333]
//
// It prints `export KUBECONFIG=...` and runs until interrupted (Ctrl-C or SIGTERM).
//
// With -full it instead starts the environment of the full controller conformance suite: a main API server
// whose controller namespace is `default` (with the shipped ControllerConfiguration there), two remote API
// servers reached through kubeconfig Secrets `default/dev` and `default/staging`, and the test SCM server
// (HTTPS APIs for every SCM provider plus a plain-HTTP admin API to create repositories and inspect pull
// requests and commit statuses). It prints the environment variables a controller needs. No stand-in
// controllers run in this mode.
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
	full := flag.Bool("full", false, "start the full-controller environment (three API servers and the SCM server)")
	scmBin := flag.String("scm-server", "", "SCM server binary for -full (default: scm-server next to this program, then on PATH)")
	scmToken := flag.String("scm-token", "devtoken", "access token every SCM provider accepts (-full)")
	scmPortBase := flag.Int("scm-port-base", 9000, "admin port of the SCM server; providers listen on the next 7 ports (-full)")
	webhookAddr := flag.String("webhook-addr", "127.0.0.1:3333", "PROMOTER_WEBHOOK_RECEIVER_ADDR to print (-full)")
	flag.Parse()
	if *dir == "" {
		d, err := os.MkdirTemp("", "devcluster-")
		if err != nil {
			fail(err)
		}
		*dir = d
	}
	if *full {
		runFull(*dir, *scmBin, *scmToken, *scmPortBase, *webhookAddr)
		return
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
