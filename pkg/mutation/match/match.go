package match

import (
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/wildcard"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ErrMatch = errors.New("failed to run Match criteria")

// Wildcard represents matching any Group, Version, or Kind.
// Only for use in Match, not ApplyTo.
const Wildcard = "*"

// Matchable represent an object to be matched along with its metadata.
// +kubebuilder:object:generate=false
type Matchable struct {
	Object    client.Object
	Namespace *corev1.Namespace
	Source    types.SourceType
}

// CompiledMatch holds immutable match criteria with parsed selectors for repeated matching.
// +kubebuilder:object:generate=false
type CompiledMatch struct {
	match                *Match
	labelSelector        labels.Selector
	namespaceSelector    labels.Selector
	hasLabelSelector     bool
	hasNamespaceSelector bool
}

// Compile parses selector criteria once so a match can be reused on hot paths.
func Compile(match *Match) (*CompiledMatch, error) {
	return compileMatch(match, true)
}

func compileMatch(match *Match, snapshot bool) (*CompiledMatch, error) {
	if match == nil {
		match = &Match{}
	}
	if snapshot {
		match = match.DeepCopy()
	}

	compiled := &CompiledMatch{match: match}
	if match.LabelSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(match.LabelSelector)
		if err != nil {
			return nil, err
		}
		compiled.labelSelector = selector
		compiled.hasLabelSelector = true
	}
	if match.NamespaceSelector != nil {
		selector, err := metav1.LabelSelectorAsSelector(match.NamespaceSelector)
		if err != nil {
			return nil, err
		}
		compiled.namespaceSelector = selector
		compiled.hasNamespaceSelector = true
	}

	return compiled, nil
}

// Matches verifies if the given object belonging to the given namespace
// matches Match. Only returns true if all parts of the Match succeed.
func Matches(match *Match, target *Matchable) (bool, error) {
	if err := validateTarget(target); err != nil {
		return false, err
	}
	compiled, err := compileMatch(match, false)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrMatch, err)
	}
	return compiled.Matches(target)
}

func validateTarget(target *Matchable) error {
	if target == nil || reflect.ValueOf(target.Object).IsNil() {
		// Simply checking if obj == nil is insufficient here.
		// obj can be an interface pointer to nil, such as client.Object(nil), which
		// is not equal to just "nil".
		return fmt.Errorf("%w: obj must be non-nil", ErrMatch)
	}
	return nil
}

func (m *CompiledMatch) Matches(target *Matchable) (bool, error) {
	if err := validateTarget(target); err != nil {
		return false, err
	}

	// We fail the match if any of these returns false.
	topLevelMatchers := []compiledMatchFunc{
		compiledKindsMatch,
		compiledScopeMatch,
		compiledNamespacesMatch,
		compiledExcludedNamespacesMatch,
		compiledLabelSelectorMatch,
		compiledNamespaceSelectorMatch,
		compiledNamesMatch,
		compiledSourceMatch,
	}

	for _, fn := range topLevelMatchers {
		matches, err := fn(m, target)
		if err != nil {
			return false, fmt.Errorf("%w: %w", ErrMatch, err)
		}

		if !matches {
			// One of the matchers didn't match, so we can exit early.
			return false, nil
		}
	}

	return true, nil
}

// compiledMatchFunc defines the matching logic of a Top Level Matcher. A TLM receives
// compiled match criteria, an object, and the namespace of the object and decides if
// there is a reason why the object does not match. If the TLM associated with the
// matching function is not defined by the user, the compiledMatchFunc should return true.
type (
	compiledMatchFunc func(match *CompiledMatch, target *Matchable) (bool, error)
)

func compiledKindsMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return kindsMatch(match.match, target)
}

func compiledScopeMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return scopeMatch(match.match, target)
}

func compiledNamespacesMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return namespacesMatch(match.match, target)
}

func compiledExcludedNamespacesMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return excludedNamespacesMatch(match.match, target)
}

func compiledNamesMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return namesMatch(match.match, target)
}

func compiledSourceMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	return sourceMatch(match.match, target)
}

func compiledNamespaceSelectorMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	obj := target.Object
	ns := target.Namespace

	if !match.hasNamespaceSelector {
		return true, nil
	}

	isNamespace := IsNamespace(obj)
	if !isNamespace && ns == nil && obj.GetNamespace() == "" {
		// Match all non-Namespace cluster-scoped objects.
		return true, nil
	}

	if isNamespace {
		return match.namespaceSelector.Matches(labels.Set(obj.GetLabels())), nil
	}

	if ns == nil {
		return false, fmt.Errorf("namespace selector for namespace-scoped object but missing Namespace")
	}

	return match.namespaceSelector.Matches(labels.Set(ns.Labels)), nil
}

func compiledLabelSelectorMatch(match *CompiledMatch, target *Matchable) (bool, error) {
	obj := target.Object

	if !match.hasLabelSelector {
		return true, nil
	}

	return match.labelSelector.Matches(labels.Set(obj.GetLabels())), nil
}

func excludedNamespacesMatch(match *Match, target *Matchable) (bool, error) {
	obj := target.Object
	ns := target.Namespace

	// If we don't have a namespace, we can't disqualify the match
	var namespace string

	switch {
	case len(match.ExcludedNamespaces) == 0:
		return true, nil
	case IsNamespace(obj):
		namespace = obj.GetName()
	case ns != nil:
		namespace = ns.Name
	case obj.GetNamespace() != "":
		// Fall back to the Namespace the Object declares in case it isn't specified,
		// such as for the gator CLI.
		namespace = obj.GetNamespace()
	default:
		// obj is cluster-scoped and not a Namespace.
		return true, nil
	}

	return !matchesNamespaceName(match.ExcludedNamespaces, namespace), nil
}

func namespacesMatch(match *Match, target *Matchable) (bool, error) {
	obj := target.Object
	ns := target.Namespace

	// If we don't have a namespace, we can't disqualify the match
	var namespace string

	switch {
	case len(match.Namespaces) == 0:
		return true, nil
	case IsNamespace(obj):
		namespace = obj.GetName()
	case ns != nil:
		namespace = ns.Name
	case obj.GetNamespace() != "":
		// Fall back to the Namespace the Object declares in case it isn't specified,
		// such as for the gator CLI.
		namespace = obj.GetNamespace()
	default:
		return true, nil
	}

	return matchesNamespaceName(match.Namespaces, namespace), nil
}

func matchesNamespaceName(patterns []wildcard.Wildcard, name string) bool {
	for _, pattern := range patterns {
		if pattern.Matches(name) {
			return true
		}
	}
	return false
}

// MatchesNamespace checks only namespace criteria for a non-Namespace
// object whose explicit namespace is known. All other criteria must still
// be evaluated by Matches.
func (m *CompiledMatch) MatchesNamespace(ns *corev1.Namespace) bool {
	return (len(m.match.Namespaces) == 0 || matchesNamespaceName(m.match.Namespaces, ns.Name)) &&
		!matchesNamespaceName(m.match.ExcludedNamespaces, ns.Name) &&
		(!m.hasNamespaceSelector || m.namespaceSelector.Matches(labels.Set(ns.Labels)))
}

func kindsMatch(match *Match, target *Matchable) (bool, error) {
	return KindsMatch(match.Kinds, target.Object.GetObjectKind().GroupVersionKind()), nil
}

// KindsMatch checks just the group and kind criteria. An empty list matches all.
func KindsMatch(kinds []Kinds, gvk schema.GroupVersionKind) bool {
	if len(kinds) == 0 {
		return true
	}

	for _, kk := range kinds {
		kindMatches := len(kk.Kinds) == 0 || contains(kk.Kinds, Wildcard) || contains(kk.Kinds, gvk.Kind)
		if !kindMatches {
			continue
		}

		groupMatches := len(kk.APIGroups) == 0 || contains(kk.APIGroups, Wildcard) || contains(kk.APIGroups, gvk.Group)
		if groupMatches {
			return true
		}
	}

	return false
}

func namesMatch(match *Match, target *Matchable) (bool, error) {
	// A blank string could be undefined or an intentional blank string by the user.  Either way,
	// we will assume this means "any name".  This goes with the undefined == match everything
	// pattern that we've already got going in the Match.
	if match.Name == "" {
		return true, nil
	}

	return match.Name.Matches(target.Object.GetName()) || match.Name.MatchesGenerateName(target.Object.GetGenerateName()), nil
}

func scopeMatch(match *Match, target *Matchable) (bool, error) {
	hasNamespace := target.Object.GetNamespace() != "" || target.Namespace != nil
	isNamespace := IsNamespace(target.Object)

	switch match.Scope {
	case apiextensionsv1.ClusterScoped:
		return isNamespace || !hasNamespace, nil
	case apiextensionsv1.NamespaceScoped:
		return !isNamespace && hasNamespace, nil
	default:
		// This includes invalid scopes, such as typos like "cluster" or "Namespace".
		return true, nil
	}
}

func sourceMatch(match *Match, target *Matchable) (bool, error) {
	mSrc := types.SourceType(match.Source)
	tSrc := target.Source

	// An empty 'source' field will default to 'All'
	if mSrc == "" {
		mSrc = types.SourceTypeDefault
	} else if !types.IsValidSource(mSrc) {
		return false, fmt.Errorf("invalid source field %q", mSrc)
	}

	if tSrc == "" && mSrc != types.SourceTypeAll {
		return false, fmt.Errorf("source field not specified for resource %s", target.Object.GetName())
	}

	if mSrc == types.SourceTypeAll {
		return true, nil
	}

	if !types.IsValidSource(tSrc) {
		return false, fmt.Errorf("invalid source field %q", tSrc)
	}

	return mSrc == tSrc, nil
}

func IsNamespace(obj client.Object) bool {
	return obj.GetObjectKind().GroupVersionKind().Kind == "Namespace" &&
		obj.GetObjectKind().GroupVersionKind().Group == ""
}

// contains returns true is element is in set.
func contains(set []string, element string) bool {
	for _, s := range set {
		if s == element {
			return true
		}
	}
	return false
}

// KindNames returns a conservative set of candidate names across all groups.
// An absent or wildcard selector matches every kind and returns nil.
func KindNames(selectors []Kinds) []string {
	var names []string
	for _, selector := range selectors {
		if len(selector.Kinds) == 0 || slices.Contains(selector.Kinds, Wildcard) {
			return nil
		}
		names = append(names, selector.Kinds...)
	}
	return names
}
