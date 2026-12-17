package controller

import (
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// emitCommitStatusPhaseChangedEvent records a CommitStatusPhaseChanged event on obj when the phase
// computed for the given key and environment branch differs from the previously recorded phase.
// Failure phases are recorded as Warning events, all others as Normal events.
func emitCommitStatusPhaseChangedEvent(recorder events.EventRecorder, obj client.Object, key, branch, previousPhase, phase string) {
	if previousPhase == phase {
		return
	}
	if previousPhase == "" {
		previousPhase = constants.CommitStatusNoPreviousPhase
	}

	eventType := "Normal"
	if phase == "failure" {
		eventType = "Warning"
	}

	recorder.Eventf(obj, nil, eventType, constants.CommitStatusPhaseChangedReason, "EvaluatingCommitStatus",
		constants.CommitStatusPhaseChangedMessage, key, branch, previousPhase, phase)
}
