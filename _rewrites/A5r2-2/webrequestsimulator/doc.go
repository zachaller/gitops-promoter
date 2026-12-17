// Package webrequestsimulator simulates a single WebRequestCommitStatus
// reconcile without making a real HTTP call. Supply a WebRequestCommitStatus
// (spec and optionally status), a PromotionStrategy, and Input.HTTPResponses
// (each entry: Branch for routing in environments context, plus Response with
// StatusCode/Body/Headers; promotionstrategy uses only index 0); the simulator returns the rendered HTTP request,
// the rendered CommitStatus resources, and the Status the controller would have written.
//
// Value types (Input, Result, etc.) live in subpackage simulatortypes.
// Because Result.Status mirrors WebRequestCommitStatus.Status exactly, it can
// be fed back into a subsequent Simulate() call via Input.WebRequestCommitStatus.Status
// to simulate a follow-up reconcile with the accumulated trigger/response/success outputs.
//
// Implementation lives under internal/simulate and is not importable outside the
// webrequestsimulator directory tree.
package webrequestsimulator
