package utils

import (
	"fmt"
	"strings"
	"unicode"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

const (
	// labelPrefix is the domain prefix used by promoter labels.
	labelPrefix = "promoter.argoproj.io/"
	// environmentLabel holds the (sanitized) environment branch of a gate CommitStatus.
	environmentLabel = "promoter.argoproj.io/environment"
	// commitStatusKeyLabel holds the commit status key of a gate CommitStatus.
	commitStatusKeyLabel = "promoter.argoproj.io/commit-status"
)

// gateKind returns the Kind of a gate parent object, resolving it through the scheme when the object's
// TypeMeta is empty. It panics when the kind cannot be resolved.
func gateKind(parent client.Object) string {
	if kind := parent.GetObjectKind().GroupVersionKind().Kind; kind != "" {
		return kind
	}
	gvk, err := apiutil.GVKForObject(parent, GetScheme())
	if err != nil {
		panic(fmt.Sprintf("failed to resolve GroupVersionKind for %T: %v", parent, err))
	}
	if gvk.Kind == "" {
		panic(fmt.Sprintf("failed to resolve Kind for %T", parent))
	}
	return gvk.Kind
}

// gateKindStem returns the kebab-case stem of a gate parent's Kind with the "CommitStatus" suffix removed,
// e.g. "ArgoCDCommitStatus" -> "argo-cd".
func gateKindStem(parent client.Object) string {
	return pascalToKebab(strings.TrimSuffix(gateKind(parent), "CommitStatus"))
}

// pascalToKebab converts a PascalCase identifier to kebab-case, keeping acronyms together.
func pascalToKebab(s string) string {
	runes := []rune(s)
	var b strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 {
				prevLower := unicode.IsLower(runes[i-1])
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if prevLower || nextLower {
					b.WriteRune('-')
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CommitStatusGateLabelKeyForParent returns the label key that links gate CommitStatuses to their parent,
// e.g. "promoter.argoproj.io/argo-cd-commit-status".
func CommitStatusGateLabelKeyForParent(parent client.Object) string {
	return labelPrefix + gateKindStem(parent) + "-commit-status"
}

// CommitStatusStandardLabels returns the standard labels of a gate CommitStatus.
func CommitStatusStandardLabels(parent client.Object, branch, commitStatusKey string) map[string]string {
	return StampInstanceIDLabel(map[string]string{
		CommitStatusGateLabelKeyForParent(parent): KubeSafeLabel(parent.GetName()),
		environmentLabel:     KubeSafeLabel(branch),
		commitStatusKeyLabel: commitStatusKey,
	})
}
