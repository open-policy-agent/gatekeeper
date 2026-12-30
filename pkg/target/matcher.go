package target

import (
	"fmt"
	"slices"
	"strings"

	"github.com/open-policy-agent/frameworks/constraint/pkg/core/constraints"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/match"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var _ constraints.Matcher = &Matcher{}

// Matcher implements constraint.Matcher.
type Matcher struct {
	match         *match.Match
	compiledMatch *match.CompiledMatch
	cache         *nsCache
}

func (m *Matcher) Match(review interface{}) (bool, error) {
	if query, ok := review.(*kindScopeQuery); ok {
		query.include(m.match)
		// The scope query visits matchers without evaluating their policies.
		return false, nil
	}
	if m.match == nil && m.compiledMatch == nil {
		// No-op if Match unspecified.
		return true, nil
	}

	gkReq, ok := review.(*gkReview)
	if !ok {
		return false, fmt.Errorf("%w: expect %T, got %T", ErrReviewFormat, &gkReview{}, review)
	}

	objects := gkReq.objects()
	if objects.err != nil {
		return false, objects.err
	}

	return matchAny(m, gkReq.getNamespace(m.cache), gkReq.source, &objects.object, &objects.oldObject)
}

func matchAny(m *Matcher, ns *corev1.Namespace, source types.SourceType, objs ...*reviewObject) (bool, error) {
	nilObj := 0
	for _, obj := range objs {
		if obj.Unstructured == nil || obj.Object == nil {
			nilObj++
			continue
		}

		t := &match.Matchable{
			Object:    obj,
			Namespace: ns,
			Source:    source,
		}
		compiledMatch := m.compiledMatch
		if compiledMatch == nil {
			var err error
			compiledMatch, err = match.Compile(m.match)
			if err != nil {
				return false, fmt.Errorf("%w: %v :%w", ErrMatching, obj.GetName(), err)
			}
		}
		matched, err := compiledMatch.Matches(t)
		if err != nil {
			return false, fmt.Errorf("%w: %v :%w", ErrMatching, obj.GetName(), err)
		}

		if matched {
			return true, nil
		}
	}

	if nilObj == len(objs) {
		return false, fmt.Errorf("%w: neither object nor old object are defined", ErrRequestObject)
	}
	return false, nil
}

func gkReviewToObject(req *gkReview) (*unstructured.Unstructured, *unstructured.Unstructured, *corev1.Namespace, error) {
	objects := req.objects()
	return objects.object.Unstructured, objects.oldObject.Unstructured, req.namespace, objects.err
}

func (req *gkReview) objects() *parsedReviewObjects {
	objects := &req.parsedObjects
	req.parsedObjectsOnce.Do(func() {
		if req.auditReview != nil {
			objects.object.Unstructured = req.auditReview.object
			return
		}
		objects.object.Unstructured, objects.err = unmarshalReviewObject("object", req.Object.Raw)
		if objects.err == nil {
			objects.oldObject.Unstructured, objects.err = unmarshalReviewObject("oldObject", req.OldObject.Raw)
		}
	})
	return objects
}

func unmarshalReviewObject(name string, raw []byte) (*unstructured.Unstructured, error) {
	if raw == nil {
		return nil, nil
	}

	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		return nil, fmt.Errorf("%w: failed to unmarshal gkReview %s %s", ErrRequestObject, name, string(raw))
	}

	return obj, nil
}

func (g *gkReview) getNamespace(cache *nsCache) *corev1.Namespace {
	if g.namespace != nil || g.Namespace == "" {
		return g.namespace
	}

	g.cachedNamespaceOnce.Do(func() {
		if cache != nil {
			g.cachedNamespace = cache.GetNamespace(g.Namespace)
		}
	})
	return g.cachedNamespace
}

// ReviewKey uses the same payloads as Match. The request kind can differ
// from the resource kind, especially for subresources. Ambiguous inputs
// must still reach the matcher for both old-object matching and errors.
func (*K8sValidationTarget) ReviewKey(review any) string {
	g, ok := review.(*gkReview)
	if !ok {
		return ""
	}
	obj, old, _, err := gkReviewToObject(g)
	if err != nil {
		return ""
	}
	if obj == nil {
		obj = old
	}
	if obj == nil {
		return ""
	}
	kind := obj.GroupVersionKind().Kind
	if old != nil && old.GroupVersionKind().Kind != kind {
		return ""
	}
	return kind
}

// MatcherKeys indexes only exact kinds. The matcher still checks the
// group and all other selectors on every candidate.
func (*K8sValidationTarget) MatcherKeys(matcher constraints.Matcher) []string {
	m, ok := matcher.(*Matcher)
	if !ok || m.match == nil {
		return nil
	}
	var keys []string
	for _, selector := range m.match.Kinds {
		if len(selector.Kinds) == 0 || slices.Contains(selector.Kinds, match.Wildcard) {
			return nil
		}
		keys = append(keys, selector.Kinds...)
	}
	return keys
}

// ReviewPartition uses the explicit namespace shared by both objects in
// Match. Namespace objects match their own names. Without an explicit
// namespace, Match may use the cache or each object's declared namespace.
func (*K8sValidationTarget) ReviewPartition(review any, kind string) string {
	g, ok := review.(*gkReview)
	if !ok || g.namespace == nil || kind == "" || kind == "Namespace" {
		return ""
	}
	return g.namespace.Name
}

// MatcherPartitions indexes exact namespaces. A single wildcard makes
// the entire matcher a candidate in every namespace.
func (*K8sValidationTarget) MatcherPartitions(matcher constraints.Matcher) []string {
	m, ok := matcher.(*Matcher)
	if !ok || m.compiledMatch == nil || m.match == nil || len(m.match.Namespaces) == 0 {
		return nil
	}
	names := make([]string, len(m.match.Namespaces))
	for i, n := range m.match.Namespaces {
		if n == "" || strings.Contains(string(n), "*") {
			return nil
		}
		names[i] = string(n)
	}
	return names
}

// MatcherPartition keeps the single-partition interface available to
// clients that cannot index a matcher in several namespaces.
func (h *K8sValidationTarget) MatcherPartition(matcher constraints.Matcher) string {
	if names := h.MatcherPartitions(matcher); len(names) == 1 {
		return names[0]
	}
	return ""
}
