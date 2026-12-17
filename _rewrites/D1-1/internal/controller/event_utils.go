/*
Copyright 2025.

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

package controller

import (
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/argoproj-labs/gitops-promoter/internal/types/constants"
)

// emitCommitStatusPhaseChangedEvent records a CommitStatusPhaseChanged event on obj when the phase
// computed for key on branch differs from previousPhase. A "failure" phase produces a Warning event;
// every other phase produces a Normal event.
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
