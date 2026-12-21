package target

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/open-policy-agent/frameworks/constraint/pkg/core/constraints"
	"github.com/open-policy-agent/frameworks/constraint/pkg/handler"
)

var _ handler.ReviewCandidateFilter = &K8sValidationTarget{}

// CandidateKey supplements the namespace name already supplied by
// ReviewPartition. Use actual labels, since synthetic namespaces may
// have no UID or resource version. Quote keys and values independently
// so even non-standard labels cannot produce ambiguous keys.
func (*K8sValidationTarget) CandidateKey(review any) string {
	g, ok := review.(*gkReview)
	if !ok || g.namespace == nil {
		return ""
	}
	labels := g.namespace.Labels
	if len(labels) > 128 {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		if b.Len()+len(k)+len(labels[k]) > 4096 {
			return ""
		}
		b.WriteString(strconv.Quote(k))
		b.WriteString(strconv.Quote(labels[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// MayMatch runs only after ReviewPartition has established an explicit
// namespace shared by both objects, and excluded Namespace reviews.
func (*K8sValidationTarget) MayMatch(matcher constraints.Matcher, review any) bool {
	m, ok := matcher.(*Matcher)
	if !ok || m.compiledMatch == nil {
		return true
	}
	g, ok := review.(*gkReview)
	return !ok || g.namespace == nil || m.compiledMatch.MatchesNamespace(g.namespace)
}
