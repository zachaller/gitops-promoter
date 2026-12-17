package utils

import (
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	promoterv1alpha1 "github.com/argoproj-labs/gitops-promoter/api/v1alpha1"
	"github.com/argoproj-labs/gitops-promoter/internal/settings"
)

// KubeSafeLabel converts name into a valid Kubernetes label value: runs of non-alphanumeric characters become
// '-', only the last 63 characters are kept and leading and trailing '-' are removed.
func KubeSafeLabel(name string) string {
	if name == "" {
		return ""
	}
	s := nonAlphanumericRun.ReplaceAllString(name, "-")
	s = TruncateStringFromBeginning(s, validation.LabelValueMaxLength)
	return strings.Trim(s, "-")
}

// StampInstanceIDLabel sets the controller instance-id label on labels when an instance ID is configured. It
// never returns nil; a nil map is replaced by a new one.
func StampInstanceIDLabel(labels map[string]string) map[string]string {
	if labels == nil {
		labels = map[string]string{}
	}
	if id := settings.ControllerInstanceID(); id != nil {
		labels[promoterv1alpha1.InstanceIDLabel] = *id
	}
	return labels
}
