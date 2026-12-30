package transform

import (
	"fmt"
	"strings"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
)

const (
	matchKinds = `
	!params.?spec.?match.?kinds.hasValue() ||
		params.spec.match.kinds.exists(groupskinds,
			(!has(groupskinds.kinds) || size(groupskinds.kinds) == 0 || "*" in groupskinds.kinds || request.kind.kind in groupskinds.kinds) &&
			(!has(groupskinds.apiGroups) || size(groupskinds.apiGroups) == 0 || "*" in groupskinds.apiGroups || request.kind.group in groupskinds.apiGroups)
		)
	`

	// Expression to exclude objects in globally excluded namespaces and namespace objects themselves if they're in the exclusion list from Config resource.
	matchGlobalExcludedNamespacesGlob = `
	[object, oldObject].exists(obj,
		obj != null && (
			// For namespace objects, check if the namespace name itself is in the exclusion list
			(has(obj.kind) && obj.kind == "Namespace" && has(obj.metadata.name)) ? (
				![%s].exists(nsMatcher,
					(!string(nsMatcher).contains("*") ? string(obj.metadata.name) == string(nsMatcher) :
						string(obj.metadata.name).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
				)
			) : (
				// cluster-scoped objects (non-namespace) always match
				!has(obj.metadata.namespace) || obj.metadata.namespace == "" ? true : (
					![%s].exists(nsMatcher,
						(!string(nsMatcher).contains("*") ? string(obj.metadata.namespace) == string(nsMatcher) :
							string(obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
					)
				)
			)
		)
	)
	`
)

// The matchers below test object and, if that does not already match,
// oldObject. Each predicate refers to the object under test as $obj.
const (
	matchNameObject = `$obj != null && (
				(has($obj.metadata.generateName) && $obj.metadata.generateName != "" && params.spec.match.name.endsWith("*") && string($obj.metadata.generateName).matches(r"^\Q" + string(params.spec.match.name).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$")) ||
				(has($obj.metadata.name) && string($obj.metadata.name).matches(r"^\Q" + string(params.spec.match.name).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
			)`

	// Try literal membership before running a CEL comprehension. Limit this
	// extra scan to short selectors so misses on long lists stay inexpensive.
	matchNamespacesObject = `$obj != null && (
				// cluster-scoped objects always match
				!has($obj.metadata.namespace) || $obj.metadata.namespace == "" ? true : (
					(size(params.spec.match.namespaces) <= 8 && string($obj.metadata.namespace) in params.spec.match.namespaces) ||
					params.spec.match.namespaces.exists(nsMatcher,
						(!string(nsMatcher).contains("*") ? string($obj.metadata.namespace) == string(nsMatcher) :
							string($obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
					)
				)
			)`

	// TODO: consider using the `namespaceObject` field provided by ValidatingAdmissionPolicy.
	matchExcludedNamespacesObject = `$obj != null && (
				// cluster-scoped objects always match
				!has($obj.metadata.namespace) || $obj.metadata.namespace == "" ? true : (
					!params.spec.match.excludedNamespaces.exists(nsMatcher,
						(!string(nsMatcher).contains("*") ? string($obj.metadata.namespace) == string(nsMatcher) :
							string($obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
					)
				)
			)`
)

var (
	matchNameGlob               = objectMatcher("name", matchNameObject)
	matchNamespacesGlob         = objectMatcher("namespaces", matchNamespacesObject)
	matchExcludedNamespacesGlob = objectMatcher("excludedNamespaces", matchExcludedNamespacesObject)
)

// objectMatcher matches every request when the Constraint leaves the match
// field unset, and otherwise applies predicate to object and to oldObject.
func objectMatcher(field, predicate string) string {
	return "\n\t!params.?spec.?match.?" + field + ".hasValue() ||\n\t\t" + eitherObject(predicate) + "\n\t"
}

// eitherObject replaces [object, oldObject].exists(obj, ...). CEL disjunction has
// the same short-circuit and error semantics without the list and loop.
func eitherObject(predicate string) string {
	return "(" + strings.ReplaceAll(predicate, "$obj", "object") + ") ||\n\t\t(" + strings.ReplaceAll(predicate, "$obj", "oldObject") + ")"
}

func MatchExcludedNamespacesGlobV1Beta1() admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_excluded_namespaces",
		Expression: matchExcludedNamespacesGlob,
	}
}

func MatchGlobalExcludedNamespacesGlobV1Beta1(excludedNamespaces string) admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_global_excluded_namespaces",
		Expression: fmt.Sprintf(matchGlobalExcludedNamespacesGlob, excludedNamespaces, excludedNamespaces),
	}
}

func MatchExcludedNamespacesGlobCEL() []cel.ExpressionAccessor {
	mc := MatchExcludedNamespacesGlobV1Beta1()
	return []cel.ExpressionAccessor{
		&matchconditions.MatchCondition{
			Name:       mc.Name,
			Expression: mc.Expression,
		},
	}
}

func MatchNamespacesGlobV1Beta1() admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_namespaces",
		Expression: matchNamespacesGlob,
	}
}

func MatchNamespacesGlobCEL() []cel.ExpressionAccessor {
	mc := MatchNamespacesGlobV1Beta1()
	return []cel.ExpressionAccessor{
		&matchconditions.MatchCondition{
			Name:       mc.Name,
			Expression: mc.Expression,
		},
	}
}

func MatchNameGlobV1Beta1() admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_name",
		Expression: matchNameGlob,
	}
}

func MatchNameGlobCEL() []cel.ExpressionAccessor {
	mc := MatchNameGlobV1Beta1()
	return []cel.ExpressionAccessor{
		&matchconditions.MatchCondition{
			Name:       mc.Name,
			Expression: mc.Expression,
		},
	}
}

func MatchKindsV1Beta1() admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_kinds",
		Expression: matchKinds,
	}
}

func MatchKindsCEL() []cel.ExpressionAccessor {
	mc := MatchKindsV1Beta1()
	return []cel.ExpressionAccessor{
		&matchconditions.MatchCondition{
			Name:       mc.Name,
			Expression: mc.Expression,
		},
	}
}

func BindParamsV1Beta1() admissionregistrationv1beta1.Variable {
	return admissionregistrationv1beta1.Variable{
		Name:       schema.ParamsName,
		Expression: "!has(params.spec) ? null : !has(params.spec.parameters) ? null: params.spec.parameters",
	}
}

func BindParamsCEL() cel.NamedExpressionAccessor {
	v := BindParamsV1Beta1()
	return &validating.Variable{
		Name:       v.Name,
		Expression: v.Expression,
	}
}

func BindObjectV1Beta1() admissionregistrationv1beta1.Variable {
	return admissionregistrationv1beta1.Variable{
		Name:       schema.ObjectName,
		Expression: `has(request.operation) && request.operation == "DELETE" && object == null ? oldObject : object`,
	}
}

func AllMatchersV1Beta1() []admissionregistrationv1beta1.MatchCondition {
	return []admissionregistrationv1beta1.MatchCondition{
		MatchExcludedNamespacesGlobV1Beta1(),
		MatchNamespacesGlobV1Beta1(),
		MatchNameGlobV1Beta1(),
		MatchKindsV1Beta1(),
	}
}

func AllVariablesCEL() []cel.NamedExpressionAccessor {
	vars := AllVariablesV1Beta1()
	xform := make([]cel.NamedExpressionAccessor, len(vars))
	for i := range vars {
		xform[i] = &validating.Variable{
			Name:       vars[i].Name,
			Expression: vars[i].Expression,
		}
	}
	return xform
}

func AllVariablesV1Beta1() []admissionregistrationv1beta1.Variable {
	return []admissionregistrationv1beta1.Variable{
		BindObjectV1Beta1(),
		BindParamsV1Beta1(),
	}
}
