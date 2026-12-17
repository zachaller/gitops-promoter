package utils

import (
	"strings"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// maxLabelValueLength is the maximum length of a Kubernetes label value.
const maxLabelValueLength = 63

// KubeSafeLabel converts name into a valid Kubernetes label value: runs of non-alphanumeric characters become a
// single dash (case kept), only the last 63 runes are kept and leading/trailing dashes are stripped.
func KubeSafeLabel(name string) string {
	if name == "" {
		return ""
	}
	s := nonAlphanumericRun.ReplaceAllString(name, "-")
	s = TruncateStringFromBeginning(s, maxLabelValueLength)
	return strings.Trim(s, "-")
}

// StampInstanceIDLabel sets the controller instance-id label on labels when an instance ID is configured.
// A nil map is replaced by a new one; the (possibly same) map is returned and is never nil.
func StampInstanceIDLabel(labels map[string]string) map[string]string {
	if labels == nil {
		labels = map[string]string{}
	}
	if id := settings.ControllerInstanceID(); id != nil {
		labels[promoterv1alpha1.InstanceIDLabel] = *id
	}
	return labels
}
