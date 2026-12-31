package transform

import (
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"

	apiconstraints "github.com/open-policy-agent/frameworks/constraint/pkg/apis/constraints"
	templatesv1beta1 "github.com/open-policy-agent/frameworks/constraint/pkg/apis/templates/v1beta1"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/webhookconfig/webhookconfigcache"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
)

var SyncVAPScope = flag.Bool("sync-vap-enforcement-scope", true, "(beta) Synchronize ValidatingAdmissionPolicy enforcement scope with Gatekeeper's admission validation scope. When enabled, VAP resources inherit match criteria, conditions, and namespace exclusions from Gatekeeper's webhook configuration and Config resource. This ensures consistent policy enforcement between Gatekeeper and VAP but triggers constraint template reconciliation on scope changes in Config resource or webhook configuration. This flag is deprecated and will be removed in Gatekeeper v3.24.")

const (
	vapEvaluationAuditAnnotationKey             = "evaluation"
	vapEvaluationAuditAnnotationValueExpression = "params == null ? '' : 'true'"
)

func vapAuditAnnotations(enabled, includeSuccess bool) []admissionregistrationv1beta1.AuditAnnotation {
	if !enabled || !includeSuccess {
		return nil
	}
	return []admissionregistrationv1beta1.AuditAnnotation{
		{
			Key: vapEvaluationAuditAnnotationKey,
			// Kubernetes joins distinct values from matching bindings without a total size limit.
			// A constant value is deduplicated by the API server and remains bounded.
			ValueExpression: vapEvaluationAuditAnnotationValueExpression,
		},
	}
}

func TemplateToPolicyDefinition(template *templates.ConstraintTemplate) (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error) {
	return TemplateToPolicyDefinitionWithWebhookConfig(template, nil, nil, nil)
}

// quoteNamespaces wraps each namespace string in quotes for proper CEL syntax.
func quoteNamespaces(namespaces []string) []string {
	quoted := make([]string, len(namespaces))
	for i, ns := range namespaces {
		quoted[i] = fmt.Sprintf(`"%s"`, ns)
	}
	return quoted
}

// buildMatchConditions constructs the complete list of match conditions for the VAP policy.
func buildMatchConditions(source *schema.Source, excludedNamespaces []string) ([]admissionregistrationv1beta1.MatchCondition, error) {
	// Start with template-defined match conditions
	matchConditions, err := source.GetV1Beta1MatchConditions()
	if err != nil {
		return nil, err
	}

	// Add standard matchers
	matchConditions = append(matchConditions, AllMatchersV1Beta1()...)

	// Add excluded namespaces condition if specified
	if len(excludedNamespaces) > 0 {
		quotedNamespaces := quoteNamespaces(excludedNamespaces)
		matchConditions = append(matchConditions,
			MatchGlobalExcludedNamespacesGlobV1Beta1(strings.Join(quotedNamespaces, ",")))
	}

	return matchConditions, nil
}

// buildVariables constructs the complete list of variables for the VAP policy.
func buildVariables(source *schema.Source) ([]admissionregistrationv1beta1.Variable, error) {
	variables := AllVariablesV1Beta1()
	userVariables, err := source.GetV1Beta1Variables()
	if err != nil {
		return nil, err
	}

	return append(variables, userVariables...), nil
}

// convertWebhookRulesToResourceRules converts webhook rules to VAP resource rules.
func convertWebhookRulesToResourceRules(rules []admissionregistrationv1beta1.RuleWithOperations, ctOps []admissionregistrationv1beta1.OperationType) ([]admissionregistrationv1beta1.NamedRuleWithOperations, error) {
	var errs []error
	resourceRules := make([]admissionregistrationv1beta1.NamedRuleWithOperations, 0, len(rules))

	allOps := []admissionregistrationv1beta1.OperationType{
		admissionregistrationv1beta1.Create,
		admissionregistrationv1beta1.Update,
		admissionregistrationv1beta1.Delete,
		admissionregistrationv1beta1.Connect,
	}

	ctOperations := expandWildcardOperations(ctOps, allOps)
	ctOpsSet := sets.New(ctOperations...)

	for _, rule := range rules {
		var operations []admissionregistrationv1beta1.OperationType

		if ctOps == nil {
			operations = make([]admissionregistrationv1beta1.OperationType, len(rule.Operations))
			copy(operations, rule.Operations)
		} else {
			ruleOps := expandWildcardOperations(rule.Operations, allOps)
			ruleOpsSet := sets.New(ruleOps...)

			intersection := ruleOpsSet.Intersection(ctOpsSet)
			if intersection.Len() == 0 {
				return nil, ErrOperationNoMatch
			}
			if !intersection.Equal(ctOpsSet) {
				errs = append(errs, ErrOperationMismatch)
			}
			// Emit in canonical allOps order for deterministic output.
			for _, op := range allOps {
				if intersection.Has(op) {
					operations = append(operations, op)
				}
			}
		}

		resourceRules = append(resourceRules, admissionregistrationv1beta1.NamedRuleWithOperations{
			RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
				Operations: operations,
				Rule: admissionregistrationv1beta1.Rule{
					APIGroups:   rule.APIGroups,
					APIVersions: rule.APIVersions,
					Resources:   rule.Resources,
					Scope:       rule.Scope,
				},
			},
		})
	}

	return resourceRules, errors.Join(errs...)
}

func expandWildcardOperations(ops []admissionregistrationv1beta1.OperationType, allOps []admissionregistrationv1beta1.OperationType) []admissionregistrationv1beta1.OperationType {
	for _, op := range ops {
		if op == admissionregistrationv1beta1.OperationAll {
			return allOps
		}
	}
	return ops
}

// buildMatchConstraintsFromWebhookConfig creates MatchResources from webhook configuration.
func buildMatchConstraintsFromWebhookConfig(webhookConfig *webhookconfigcache.WebhookMatchingConfig, resourceRules []admissionregistrationv1beta1.NamedRuleWithOperations) *admissionregistrationv1beta1.MatchResources {
	return &admissionregistrationv1beta1.MatchResources{
		NamespaceSelector: webhookConfig.NamespaceSelector,
		ObjectSelector:    webhookConfig.ObjectSelector,
		ResourceRules:     resourceRules,
		MatchPolicy:       (*admissionregistrationv1beta1.MatchPolicyType)(webhookConfig.MatchPolicy),
	}
}

// buildDefaultMatchConstraints creates default MatchResources when no webhook config is provided.
func buildDefaultMatchConstraints() *admissionregistrationv1beta1.MatchResources {
	return &admissionregistrationv1beta1.MatchResources{
		ResourceRules: []admissionregistrationv1beta1.NamedRuleWithOperations{
			{
				RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
					Operations: []admissionregistrationv1beta1.OperationType{
						admissionregistrationv1beta1.Create,
						admissionregistrationv1beta1.Update,
					},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"*"},
						APIVersions: []string{"*"},
						Resources:   []string{"*"},
						Scope:       ptr.To(admissionregistrationv1beta1.AllScopes),
					},
				},
			},
		},
	}
}

// appendWebhookMatchConditions adds webhook-specific match conditions to the policy.
func appendWebhookMatchConditions(matchConditions []admissionregistrationv1beta1.MatchCondition, webhookConfig *webhookconfigcache.WebhookMatchingConfig) []admissionregistrationv1beta1.MatchCondition {
	if webhookConfig == nil || len(webhookConfig.MatchConditions) == 0 {
		return matchConditions
	}

	for _, webhookCondition := range webhookConfig.MatchConditions {
		matchConditions = append(matchConditions, admissionregistrationv1beta1.MatchCondition{
			Name:       webhookCondition.Name,
			Expression: webhookCondition.Expression,
		})
	}

	return matchConditions
}

// TemplateToPolicyDefinitionWithWebhookConfig retains its final argument for API compatibility.
// Namespace exemptions are inherited from webhookConfig instead.
func TemplateToPolicyDefinitionWithWebhookConfig(template *templates.ConstraintTemplate, webhookConfig *webhookconfigcache.WebhookMatchingConfig, excludedNamespaces []string, _ []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error) {
	// Extract CEL source from template
	source, err := schema.GetSourceFromTemplate(template)
	if err != nil {
		return nil, err
	}

	// Build match conditions (includes template conditions + namespace exclusions)
	matchConditions, err := buildMatchConditions(source, excludedNamespaces)
	if err != nil {
		return nil, err
	}

	// Build validations from template
	validations, err := source.GetV1Beta1Validatons()
	if err != nil {
		return nil, err
	}

	// Build variables (includes standard + template-specific variables)
	variables, err := buildVariables(source)
	if err != nil {
		return nil, err
	}

	// Get failure policy from template
	failurePolicy, err := source.GetV1Beta1FailurePolicy()
	if err != nil {
		return nil, err
	}

	// Build match constraints based on webhook config availability
	var matchConstraints *admissionregistrationv1beta1.MatchResources
	var errs []error
	if webhookConfig != nil {
		ctOps, err := getTemplateOperations(template)
		if err != nil {
			errs = append(errs, fmt.Errorf("template operations error: %w", err))
		}
		resourceRules, err := convertWebhookRulesToResourceRules(webhookConfig.Rules, ctOps)
		if err != nil {
			if errors.Is(err, ErrOperationNoMatch) {
				return nil, err
			}
			errs = append(errs, err)
		}
		matchConstraints = buildMatchConstraintsFromWebhookConfig(webhookConfig, resourceRules)
		matchConditions = appendWebhookMatchConditions(matchConditions, webhookConfig)
	} else {
		matchConstraints = buildDefaultMatchConstraints()
	}

	// Construct the final ValidatingAdmissionPolicy
	policy := &admissionregistrationv1beta1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("gatekeeper-%s", template.GetName()),
		},
		Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicySpec{
			ParamKind: &admissionregistrationv1beta1.ParamKind{
				APIVersion: fmt.Sprintf("%s/%s", apiconstraints.Group, templatesv1beta1.SchemeGroupVersion.Version),
				Kind:       template.Spec.CRD.Spec.Names.Kind,
			},
			MatchConstraints: matchConstraints,
			MatchConditions:  matchConditions,
			Validations:      validations,
			FailurePolicy:    failurePolicy,
			AuditAnnotations: vapAuditAnnotations(util.GetEmitAdmissionAuditAnnotations(), util.GetAdmissionAuditAnnotationsIncludeSuccess()),
			Variables:        variables,
		},
	}

	return policy, errors.Join(errs...)
}

// ConstraintToPolicyDefinitionWithWebhookConfig creates a VAP with one Constraint's parameters inlined.
// Its final argument is ignored and retained for API compatibility.
func ConstraintToPolicyDefinitionWithWebhookConfig(template *templates.ConstraintTemplate, constraint *unstructured.Unstructured, webhookConfig *webhookconfigcache.WebhookMatchingConfig, excludedNamespaces []string, _ []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error) {
	source, err := schema.GetSourceFromTemplate(template)
	if err != nil {
		return nil, err
	}
	if err := validateNoDirectParameterReferences(source); err != nil {
		return nil, err
	}

	policy, transformErr := TemplateToPolicyDefinitionWithWebhookConfig(template, webhookConfig, excludedNamespaces, nil)
	if policy == nil {
		return nil, transformErr
	}
	policy.Name = GetConstraintVAPName(constraint.GetKind(), constraint.GetName())
	policy.Spec.ParamKind = nil
	for index := range policy.Spec.AuditAnnotations {
		if policy.Spec.AuditAnnotations[index].Key == vapEvaluationAuditAnnotationKey {
			policy.Spec.AuditAnnotations[index].ValueExpression = "'true'"
		}
	}
	policy.Spec.MatchConditions, err = specializeMatchConditions(policy.Spec.MatchConditions, constraint)
	if err != nil {
		return nil, err
	}
	parameters, err := constraintParametersExpression(constraint)
	if err != nil {
		return nil, err
	}
	for index := range policy.Spec.Variables {
		if policy.Spec.Variables[index].Name == schema.ParamsName {
			policy.Spec.Variables[index].Expression = parameters
			return policy, transformErr
		}
	}
	return nil, errors.New("generated ValidatingAdmissionPolicy is missing the reserved params variable")
}

func getTemplateOperations(template *templates.ConstraintTemplate) ([]admissionregistrationv1.OperationType, error) {
	if len(template.Spec.Targets) != 1 {
		return nil, schema.ErrOneTargetAllowed
	}
	return template.Spec.Targets[0].Operations, nil
}

// ConstraintToBinding converts a Constraint to a ValidatingAdmissionPolicyBinding.
// Accepts a list of enforcement actions to apply to the binding.
// If the enforcement action is not recognized, returns an error.
func ConstraintToBinding(constraint *unstructured.Unstructured, actions []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error) {
	return constraintToBinding(constraint, actions, GetTemplateVAPName(constraint.GetKind()), true, util.GetEmitAdmissionAuditAnnotations())
}

// ConstraintToInlinedBinding creates a VAPBinding for a per-Constraint VAP without a parameter reference.
func ConstraintToInlinedBinding(constraint *unstructured.Unstructured, actions []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error) {
	return constraintToBinding(constraint, actions, GetConstraintVAPName(constraint.GetKind(), constraint.GetName()), false, util.GetEmitAdmissionAuditAnnotations())
}

func constraintToBinding(constraint *unstructured.Unstructured, actions []string, policyName string, includeParamRef, emitAdmissionAuditAnnotations bool) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error) {
	if len(actions) == 0 {
		return nil, fmt.Errorf("%w: enforcement actions must be provided", ErrBadEnforcementAction)
	}
	var enforcementActions []admissionregistrationv1beta1.ValidationAction

	for _, action := range actions {
		switch action {
		case string(util.Deny):
			enforcementActions = append(enforcementActions, admissionregistrationv1beta1.Deny)
		case string(util.Warn):
			enforcementActions = append(enforcementActions, admissionregistrationv1beta1.Warn)
		case string(util.Dryrun):
			enforcementActions = append(enforcementActions, admissionregistrationv1beta1.Audit)
		default:
			return nil, fmt.Errorf("%w: unrecognized enforcement action %s, must be `warn`, `deny` or `dryrun`", ErrBadEnforcementAction, action)
		}
	}
	if emitAdmissionAuditAnnotations && !slices.Contains(enforcementActions, admissionregistrationv1beta1.Audit) {
		enforcementActions = append(enforcementActions, admissionregistrationv1beta1.Audit)
	}

	binding := &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: GetVAPBindingName(constraint.GetKind(), constraint.GetName()),
		},
		Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        policyName,
			MatchResources:    &admissionregistrationv1beta1.MatchResources{},
			ValidationActions: enforcementActions,
		},
	}
	if includeParamRef {
		binding.Spec.ParamRef = &admissionregistrationv1beta1.ParamRef{
			Name:                    constraint.GetName(),
			ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
		}
	}
	objectSelectorMap, found, err := unstructured.NestedMap(constraint.Object, "spec", "match", "labelSelector")
	if err != nil {
		return nil, err
	}
	var objectSelector *metav1.LabelSelector
	if found {
		objectSelector = &metav1.LabelSelector{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(objectSelectorMap, objectSelector); err != nil {
			return nil, err
		}
		binding.Spec.MatchResources.ObjectSelector = objectSelector
	}

	namespaceSelectorMap, found, err := unstructured.NestedMap(constraint.Object, "spec", "match", "namespaceSelector")
	if err != nil {
		return nil, err
	}
	var namespaceSelector *metav1.LabelSelector
	if found {
		namespaceSelector = &metav1.LabelSelector{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(namespaceSelectorMap, namespaceSelector); err != nil {
			return nil, err
		}
		binding.Spec.MatchResources.NamespaceSelector = namespaceSelector
	}

	resourceRules, err := matchToResourceRules(constraint)
	if err != nil {
		return nil, err
	}
	binding.Spec.MatchResources.ResourceRules = resourceRules
	return binding, nil
}

// matchToResourceRules translates spec.match.scope and the API groups of spec.match.kinds
// into binding resource rules, so the API server skips requests the constraint can never
// match before it evaluates any match condition or validation of the policy. Both filters
// live on the binding instead of in match conditions so they do not consume one of the
// policy's limited match condition slots.
//
// The rules are a superset of Gatekeeper's match: kind names are not translated, because
// that would need a REST mapping from kinds to resources. The policy's match conditions
// still check the exact kinds, so the result is unchanged and only fewer requests reach
// CEL evaluation.
//
// The binding's resource rules are intersected with the policy's match constraints, so
// versions, resources and operations are wildcards. "*/*" matches all resources and
// subresources; the API server rejects it combined with other entries.
// A constraint without a scope or group filter returns no rules, which leaves the binding
// unconstrained, matching the webhook behavior.
func matchToResourceRules(constraint *unstructured.Unstructured) ([]admissionregistrationv1beta1.NamedRuleWithOperations, error) {
	scope, err := matchScope(constraint)
	if err != nil {
		return nil, err
	}
	groups, err := matchAPIGroups(constraint)
	if err != nil {
		return nil, err
	}
	if scope == nil && groups == nil {
		return nil, nil
	}
	if scope == nil {
		scope = ptr.To(admissionregistrationv1beta1.AllScopes)
	}
	if groups == nil {
		groups = []string{"*"}
	}

	return []admissionregistrationv1beta1.NamedRuleWithOperations{
		{
			RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
				Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
				Rule: admissionregistrationv1beta1.Rule{
					APIGroups:   groups,
					APIVersions: []string{"*"},
					Resources:   []string{"*/*"},
					Scope:       scope,
				},
			},
		},
	}, nil
}

// matchScope returns the rule scope for spec.match.scope, mirroring scopeMatch in
// pkg/mutation/match. A missing, null, "*" or unrecognized scope string returns nil, which
// matches every scope. A non-string value is rejected, as the webhook cannot decode it
// into the string-typed scope either.
func matchScope(constraint *unstructured.Unstructured) (*admissionregistrationv1beta1.ScopeType, error) {
	value, found, err := unstructured.NestedFieldNoCopy(constraint.Object, "spec", "match", "scope")
	if err != nil || !found || value == nil {
		return nil, err
	}
	scope, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("%w: spec.match.scope must be a string, got %T", ErrBadMatchScope, value)
	}

	switch scope {
	case string(admissionregistrationv1beta1.NamespacedScope):
		return ptr.To(admissionregistrationv1beta1.NamespacedScope), nil
	case string(admissionregistrationv1beta1.ClusterScope):
		return ptr.To(admissionregistrationv1beta1.ClusterScope), nil
	default:
		return nil, nil
	}
}

// matchAPIGroups returns the sorted union of the API groups in spec.match.kinds, mirroring
// kindsMatch in pkg/mutation/match. It returns nil when the constraint matches every
// group: no or empty kinds, or any entry whose apiGroups is missing, null, empty or
// contains "*". The core group is kept as "". A value of the wrong type is rejected, as
// the webhook cannot decode it either.
func matchAPIGroups(constraint *unstructured.Unstructured) ([]string, error) {
	value, found, err := unstructured.NestedFieldNoCopy(constraint.Object, "spec", "match", "kinds")
	if err != nil || !found || value == nil {
		return nil, err
	}
	entries, ok := value.([]interface{})
	if !ok {
		return nil, fmt.Errorf("%w: spec.match.kinds must be a list, got %T", ErrBadMatchKinds, value)
	}

	// Keep validating after a wildcard entry, so a malformed later entry is still rejected.
	allGroups := len(entries) == 0
	groups := sets.New[string]()
	for i, entry := range entries {
		kinds, ok := entry.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("%w: spec.match.kinds[%d] must be an object, got %T", ErrBadMatchKinds, i, entry)
		}
		rawGroups, ok := kinds["apiGroups"]
		if !ok || rawGroups == nil {
			allGroups = true
			continue
		}
		apiGroups, ok := rawGroups.([]interface{})
		if !ok {
			return nil, fmt.Errorf("%w: spec.match.kinds[%d].apiGroups must be a list, got %T", ErrBadMatchKinds, i, rawGroups)
		}
		if len(apiGroups) == 0 {
			allGroups = true
		}
		for _, rawGroup := range apiGroups {
			group, ok := rawGroup.(string)
			if !ok {
				return nil, fmt.Errorf("%w: spec.match.kinds[%d].apiGroups must contain strings, got %T", ErrBadMatchKinds, i, rawGroup)
			}
			if group == "*" {
				allGroups = true
			}
			groups.Insert(group)
		}
	}
	if allGroups {
		return nil, nil
	}
	return sets.List(groups), nil
}

func GetVAPBindingName(kind, constraintName string) string {
	return generatedVAPObjectName(fmt.Sprintf("gatekeeper-%s-%s", strings.ToLower(kind), constraintName))
}

// GetTemplateVAPName returns the shared VAP name for a Constraint kind.
func GetTemplateVAPName(kind string) string {
	return fmt.Sprintf("gatekeeper-%s", strings.ToLower(kind))
}

// GetConstraintVAPName returns the bounded name of a per-Constraint VAP.
func GetConstraintVAPName(kind, constraintName string) string {
	return generatedVAPObjectName(fmt.Sprintf("gatekeeper-%s-%s-vap", strings.ToLower(kind), constraintName))
}

func generatedVAPObjectName(name string) string {
	if len(name) <= validation.DNS1123SubdomainMaxLength {
		return name
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(name)))[:8]
	truncated := name[:validation.DNS1123SubdomainMaxLength-len(hash)-1]
	truncated = strings.TrimRight(truncated, "-.")
	return truncated + "-" + hash
}

// LegacyVAPBindingName returns the old-format VAPB name that did not include
// the constraint Kind. Used during migration to clean up old VAPBs.
//
// TODO(v3.25.0): Remove this function once users have had two releases to
// upgrade (introduced in v3.23.0).
func LegacyVAPBindingName(constraintName string) string {
	return fmt.Sprintf("gatekeeper-%s", constraintName)
}
