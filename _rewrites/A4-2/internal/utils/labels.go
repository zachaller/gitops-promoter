package utils

import (
	"strings"

	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

const (
	// maxLabelValueLength is the maximum length of a Kubernetes label value.
	maxLabelValueLength = 63
	// instanceIDLabel is the label holding the controller instance id.
	instanceIDLabel = "promoter.argoproj.io/instance-id"
)

// KubeSafeLabel converts name into a valid Kubernetes label value: runs of characters outside
// [a-zA-Z0-9] become "-", only the last 63 runes are kept, and leading "-" are stripped.
func KubeSafeLabel(name string) string {
	if name == "" {
		return ""
	}
	s := nonAlphanumeric.ReplaceAllString(name, "-")
	s = TruncateStringFromBeginning(s, maxLabelValueLength)
	return strings.TrimLeft(s, "-")
}

// StampInstanceIDLabel sets the controller instance id label on labels when an instance id is configured.
// A nil map is replaced with a new one; the result is never nil.
func StampInstanceIDLabel(labels map[string]string) map[string]string {
	if labels == nil {
		labels = map[string]string{}
	}
	if id := settings.ControllerInstanceID(); id != nil {
		labels[instanceIDLabel] = *id
	}
	return labels
}
