package utils

import (
	"strings"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// labelValueMaxLength is the maximum length of a Kubernetes label value.
const labelValueMaxLength = 63

// KubeSafeLabel converts name into a valid label value: runs of characters outside [a-zA-Z0-9] become a
// single '-', the last 63 runes are kept and leading '-' characters are stripped. Case is preserved.
func KubeSafeLabel(name string) string {
	if name == "" {
		return ""
	}
	s := nonAlphanumericRun.ReplaceAllString(name, "-")
	s = TruncateStringFromBeginning(s, labelValueMaxLength)
	return strings.TrimLeft(s, "-")
}

// StampInstanceIDLabel sets the controller instance-id label on labels when an instance id is configured.
// A nil map is replaced by a new empty map; the result is never nil.
func StampInstanceIDLabel(labels map[string]string) map[string]string {
	if labels == nil {
		labels = map[string]string{}
	}
	if id := settings.ControllerInstanceID(); id != nil {
		labels[promoterv1alpha1.InstanceIDLabel] = *id
	}
	return labels
}
