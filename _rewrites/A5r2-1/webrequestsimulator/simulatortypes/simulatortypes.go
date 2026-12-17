// Package simulatortypes holds the value types for webrequestsimulator.Simulate.
package simulatortypes

import (
	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
)

// Input is the single argument to Simulate.
//
// WebRequestCommitStatus drives spec behavior AND previous-reconcile state.
// For environments context, Status.Environments[*] supplies previous
// TriggerOutput/ResponseOutput/SuccessOutput/Phase/LastRequestTime per branch.
// For promotionstrategy context, Status.PromotionStrategyContext supplies the same.
// Status is optional — when empty the simulator treats the run as the first reconcile.
//
// HTTPResponses supplies stand-in HTTP responses when the trigger fires (or under
// polling when a request runs). Context=environments: Branch must match the
// PromotionStrategy environment branch; the first matching entry wins when Branch
// values duplicate. Context=promotionstrategy: only HTTPResponses[0] is used; its
// Branch is ignored; extra elements are ignored. An empty slice is valid when no HTTP
// request runs this reconcile; otherwise a matching mock is required or Simulate
// returns an error.
type Input struct {
	WebRequestCommitStatus *promoterv1alpha1.WebRequestCommitStatus
	PromotionStrategy      *promoterv1alpha1.PromotionStrategy
	NamespaceMetadata      NamespaceMetadata
	HTTPResponses          []HTTPResponse
}

// NamespaceMetadata holds the labels and annotations of the WebRequestCommitStatus's
// namespace, passed to templates as {{ .NamespaceMetadata.Labels }} /
// {{ .NamespaceMetadata.Annotations }} and to expressions as NamespaceMetadata.
type NamespaceMetadata struct {
	Labels      map[string]string
	Annotations map[string]string
}

// Response is the stand-in HTTP payload fed to success/response expressions in place of
// a real network call. Body may be a pre-parsed map/slice/primitive or a raw string
// (string bodies are JSON-decoded when possible, as the controller does).
type Response struct {
	Body       any
	Headers    map[string][]string
	StatusCode int
}

// HTTPResponse pairs routing metadata (Branch) with a stand-in Response for one mock entry.
type HTTPResponse struct {
	Response Response
	Branch   string
}

// Result mirrors what the controller produces for a single reconcile.
//
// Status matches exactly what the controller would write to
// WebRequestCommitStatus.Status (Environments populated for Context=="environments",
// PromotionStrategyContext for Context=="promotionstrategy"); it can be fed back as
// Input.WebRequestCommitStatus.Status for the next call.
//
// RenderedRequests and CommitStatuses capture what the controller does NOT persist to
// the WRCS status: the raw HTTP requests and the CommitStatus resources it would upsert
// (one per applicable environment in both contexts; ObjectMeta Name/Namespace/Labels
// and Spec populated, OwnerReferences and Status empty).
type Result struct {
	Status           promoterv1alpha1.WebRequestCommitStatusStatus
	RenderedRequests []RenderedRequest
	CommitStatuses   []*promoterv1alpha1.CommitStatus
}

// RenderedRequest is an HTTP request the controller would have made this reconcile.
// Context=="environments": one per environment whose trigger fired (0..N), Branch = env branch.
// Context=="promotionstrategy": 0 or 1, Branch empty.
type RenderedRequest struct {
	Branch  string
	Method  string
	URL     string
	Headers map[string]string
	Body    string
}
