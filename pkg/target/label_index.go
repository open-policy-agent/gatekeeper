package target

import (
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/constraints"
	"github.com/open-policy-agent/frameworks/constraint/pkg/handler"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ handler.ReviewAttributeIndexer = &K8sValidationTarget{}

// MatcherAttribute selects one necessary equality. The full matcher still
// checks all requirements on the same object. Selection must be stable
// when the index removes a matcher, regardless of map iteration order.
func (*K8sValidationTarget) MatcherAttribute(matcher constraints.Matcher) (key, value string) {
	m, ok := matcher.(*Matcher)
	if !ok || m.compiledMatch == nil || m.match == nil || m.match.LabelSelector == nil {
		return "", ""
	}
	selector := m.match.LabelSelector
	for k, v := range selector.MatchLabels {
		if key == "" || k < key {
			key, value = k, v
		}
	}
	if key != "" {
		return key, value
	}
	for _, requirement := range selector.MatchExpressions {
		if requirement.Operator == metav1.LabelSelectorOpIn && len(requirement.Values) == 1 {
			return requirement.Key, requirement.Values[0]
		}
	}
	return "", ""
}

// ReviewAttributes exposes the same label maps that Match uses. Discard
// neither side of an update, even when just one object's labels changed.
func (*K8sValidationTarget) ReviewAttributes(review any) (current, previous map[string]string, ok bool) {
	g, ok := review.(*gkReview)
	if !ok {
		return nil, nil, false
	}
	objects := g.objects()
	if objects.err != nil || (objects.object.Unstructured == nil && objects.oldObject.Unstructured == nil) {
		return nil, nil, false
	}
	return objects.object.GetLabels(), objects.oldObject.GetLabels(), true
}
