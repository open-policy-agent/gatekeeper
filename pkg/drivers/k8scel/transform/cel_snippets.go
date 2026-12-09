package transform

import (
	"fmt"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
)

const (
	matchKinds = `
	!has(params.spec) ? true: (
		!has(params.spec.match) ? true: (
			!has(params.spec.match.kinds) ? true : (
				params.spec.match.kinds.exists(groupskinds,
					(!has(groupskinds.kinds) || size(groupskinds.kinds) == 0 || "*" in groupskinds.kinds || request.kind.kind in groupskinds.kinds) &&
					(!has(groupskinds.apiGroups) || size(groupskinds.apiGroups) == 0 || "*" in groupskinds.apiGroups || request.kind.group in groupskinds.apiGroups)
				)
			)
		)
	)
	`

	matchNameGlob = `
	!has(params.spec) ? true: (
		!has(params.spec.match) ? true: (
			!has(params.spec.match.name) ? true : (
				[object, oldObject].exists(obj,
					obj != null && (
						(has(obj.metadata.generateName) && obj.metadata.generateName != "" && params.spec.match.name.endsWith("*") && string(obj.metadata.generateName).matches(r"^\Q" + string(params.spec.match.name).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$")) ||
						(has(obj.metadata.name) && string(obj.metadata.name).matches(r"^\Q" + string(params.spec.match.name).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
					)
				)
			)
		)
	)
	`

	// TODO: consider using the `namespaceObject` field provided by ValidatingAdmissionPolicy.
	matchNamespacesGlob = `
	!has(params.spec) ? true: (
		!has(params.spec.match) ? true: (
			!has(params.spec.match.namespaces) ? true : (
				[object, oldObject].exists(obj,
					obj != null && (
						// cluster-scoped objects always match
						!has(obj.metadata.namespace) || obj.metadata.namespace == "" ? true : (
							params.spec.match.namespaces.exists(nsMatcher,
								(string(obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
							)
						)
					)
				)
			)
		)
	)
	`

	// TODO: consider using the `namespaceObject` field provided by ValidatingAdmissionPolicy.
	matchExcludedNamespacesGlob = `
	!has(params.spec) ? true: (
		!has(params.spec.match) ? true: (
			!has(params.spec.match.excludedNamespaces) ? true : (
				[object, oldObject].exists(obj,
					obj != null && (
						// cluster-scoped objects always match
						!has(obj.metadata.namespace) || obj.metadata.namespace == "" ? true : (
							!params.spec.match.excludedNamespaces.exists(nsMatcher,
								(string(obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
							)
						)
					)
				)
			)
		)
	)
	`

	// scopeIsNamespaceObject and scopeHasNamespace mirror the webhook's scopeMatch in pkg/mutation/match.
	// A Namespace object is treated as cluster-scoped even though the request carries its name as namespace.
	scopeIsNamespaceObject = `(request.kind.group == "" && request.kind.kind == "Namespace")`
	scopeHasNamespace      = `((has(request.namespace) && request.namespace != "") || [object, oldObject].exists(obj, obj != null && has(obj.metadata) && has(obj.metadata.namespace) && obj.metadata.namespace != ""))`
	scopeNamespaced        = `!` + scopeIsNamespaceObject + ` && ` + scopeHasNamespace
	scopeCluster           = scopeIsNamespaceObject + ` || !` + scopeHasNamespace

	matchScope = `
	!has(params.spec) ? true: (
		!has(params.spec.match) ? true: (
			!has(params.spec.match.scope) ? true : (
				params.spec.match.scope == "Namespaced" ? (` + scopeNamespaced + `) : (
					// "*" and unrecognized values match everything, as in the webhook
					params.spec.match.scope == "Cluster" ? (` + scopeCluster + `) : true
				)
			)
		)
	)
	`

	// Expression to exclude objects in globally excluded namespaces and namespace objects themselves if they're in the exclusion list from Config resource.
	matchGlobalExcludedNamespacesGlob = `
	[object, oldObject].exists(obj,
		obj != null && (
			// For namespace objects, check if the namespace name itself is in the exclusion list
			(has(obj.kind) && obj.kind == "Namespace" && has(obj.metadata.name)) ? (
				![%s].exists(nsMatcher,
					(string(obj.metadata.name).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
				)
			) : (
				// cluster-scoped objects (non-namespace) always match
				!has(obj.metadata.namespace) || obj.metadata.namespace == "" ? true : (
					![%s].exists(nsMatcher,
						(string(obj.metadata.namespace).matches(r"^\Q" + string(nsMatcher).replace(r"\E", r"\E\\E\Q").replace("*", r"\E.*\Q") + r"\E$"))
					)
				)
			)
		)
	)
	`
)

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

func MatchScopeV1Beta1() admissionregistrationv1beta1.MatchCondition {
	return admissionregistrationv1beta1.MatchCondition{
		Name:       "gatekeeper_internal_match_scope",
		Expression: matchScope,
	}
}

func MatchScopeCEL() []cel.ExpressionAccessor {
	mc := MatchScopeV1Beta1()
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
		MatchScopeV1Beta1(),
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
