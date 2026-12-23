package transform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/frameworks/constraint/pkg/apis/constraints"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/webhookconfig/webhookconfigcache"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	rschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/webhook"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	namespacematcher "k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/namespace"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/apiserver/pkg/cel/environment"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
)

func TestTemplateToPolicyDefinition(t *testing.T) {
	tests := []struct {
		name        string
		kind        string
		source      *schema.Source
		expectedErr error
		expected    *admissionregistrationv1beta1.ValidatingAdmissionPolicy
	}{
		{
			name: "Valid Template",
			kind: "SomePolicy",
			source: &schema.Source{
				FailurePolicy: ptr.To[string]("Fail"),
				MatchConditions: []schema.MatchCondition{
					{
						Name:       "must_match_something",
						Expression: "true == true",
					},
				},
				Variables: []schema.Variable{
					{
						Name:       "my_variable",
						Expression: "true",
					},
				},
				Validations: []schema.Validation{
					{
						Expression:        "1 == 1",
						Message:           "some fallback message",
						MessageExpression: `"some CEL string"`,
					},
				},
			},
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-somepolicy",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicySpec{
					ParamKind: &admissionregistrationv1beta1.ParamKind{
						APIVersion: "constraints.gatekeeper.sh/v1beta1",
						Kind:       "SomePolicy",
					},
					MatchConstraints: &admissionregistrationv1beta1.MatchResources{
						ResourceRules: []admissionregistrationv1beta1.NamedRuleWithOperations{
							{
								RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
									Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
									Rule: admissionregistrationv1beta1.Rule{
										APIGroups:   []string{"*"},
										APIVersions: []string{"*"},
										Resources:   []string{"*"},
										Scope:       ptr.To(admissionregistrationv1beta1.AllScopes),
									},
								},
							},
						},
					},
					MatchConditions: []admissionregistrationv1beta1.MatchCondition{
						{
							Name:       "must_match_something",
							Expression: "true == true",
						},
						{
							Name:       "gatekeeper_internal_match_excluded_namespaces",
							Expression: matchExcludedNamespacesGlob,
						},
						{
							Name:       "gatekeeper_internal_match_namespaces",
							Expression: matchNamespacesGlob,
						},
						{
							Name:       "gatekeeper_internal_match_name",
							Expression: matchNameGlob,
						},
						{
							Name:       "gatekeeper_internal_match_kinds",
							Expression: matchKinds,
						},
					},
					Validations: []admissionregistrationv1beta1.Validation{
						{
							Expression:        "1 == 1",
							Message:           "some fallback message",
							MessageExpression: `"some CEL string"`,
						},
					},
					FailurePolicy: ptr.To[admissionregistrationv1beta1.FailurePolicyType](admissionregistrationv1beta1.Fail),
					Variables: []admissionregistrationv1beta1.Variable{
						{
							Name:       schema.ObjectName,
							Expression: `has(request.operation) && request.operation == "DELETE" && object == null ? oldObject : object`,
						},
						{
							Name:       schema.ParamsName,
							Expression: "!has(params.spec) ? null : !has(params.spec.parameters) ? null: params.spec.parameters",
						},
						{
							Name:       "my_variable",
							Expression: "true",
						},
					},
				},
			},
		},
		{
			name: "Invalid Match Condition",
			kind: "SomePolicy",
			source: &schema.Source{
				FailurePolicy: ptr.To[string]("Fail"),
				MatchConditions: []schema.MatchCondition{
					{
						Name:       "gatekeeper_internal_match_something",
						Expression: "true == true",
					},
				},
				Variables: []schema.Variable{
					{
						Name:       "my_variable",
						Expression: "true",
					},
				},
				Validations: []schema.Validation{
					{
						Expression:        "1 == 1",
						Message:           "some fallback message",
						MessageExpression: `"some CEL string"`,
					},
				},
			},
			expectedErr: schema.ErrBadMatchCondition,
		},
		{
			name: "Invalid Variable",
			kind: "SomePolicy",
			source: &schema.Source{
				FailurePolicy: ptr.To[string]("Fail"),
				MatchConditions: []schema.MatchCondition{
					{
						Name:       "match_something",
						Expression: "true == true",
					},
				},
				Variables: []schema.Variable{
					{
						Name:       "gatekeeper_internal_my_variable",
						Expression: "true",
					},
				},
				Validations: []schema.Validation{
					{
						Expression:        "1 == 1",
						Message:           "some fallback message",
						MessageExpression: `"some CEL string"`,
					},
				},
			},
			expectedErr: schema.ErrBadVariable,
		},
		{
			name: "No Clobbering Params",
			kind: "SomePolicy",
			source: &schema.Source{
				FailurePolicy: ptr.To[string]("Fail"),
				MatchConditions: []schema.MatchCondition{
					{
						Name:       "match_something",
						Expression: "true == true",
					},
				},
				Variables: []schema.Variable{
					{
						Name:       "params",
						Expression: "true",
					},
				},
				Validations: []schema.Validation{
					{
						Expression:        "1 == 1",
						Message:           "some fallback message",
						MessageExpression: `"some CEL string"`,
					},
				},
			},
			expectedErr: schema.ErrBadVariable,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawSrc := test.source.MustToUnstructured()

			template := &templates.ConstraintTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: strings.ToLower(test.kind),
				},
				Spec: templates.ConstraintTemplateSpec{
					CRD: templates.CRD{
						Spec: templates.CRDSpec{
							Names: templates.Names{
								Kind: test.kind,
							},
						},
					},
					Targets: []templates.Target{
						{
							Code: []templates.Code{
								{
									Engine: schema.Name,
									Source: &templates.Anything{
										Value: rawSrc,
									},
								},
							},
						},
					},
				},
			}

			obj, err := TemplateToPolicyDefinition(template)
			if !errors.Is(err, test.expectedErr) {
				t.Errorf("unexpected error. got %v; wanted %v", err, test.expectedErr)
			}
			if !reflect.DeepEqual(obj, test.expected) {
				t.Errorf("got %+v\n\nwant %+v", *obj, *test.expected)
			}
		})
	}
}

func TestTemplateToPolicyDefinitionFailurePolicy(t *testing.T) {
	original := schema.GetDefaultFailurePolicyForK8sNativeValidation()
	t.Cleanup(func() {
		if err := schema.SetDefaultFailurePolicyForK8sNativeValidation(original); err != nil {
			t.Errorf("restoring default K8sNativeValidation failure policy: %v", err)
		}
	})

	tests := []struct {
		name                 string
		defaultFailurePolicy string
		sourceFailurePolicy  *string
		want                 admissionregistrationv1beta1.FailurePolicyType
	}{
		{
			name:                 "omitted policy uses Fail default",
			defaultFailurePolicy: string(admissionregistrationv1.Fail),
			want:                 admissionregistrationv1beta1.Fail,
		},
		{
			name:                 "omitted policy uses Ignore default",
			defaultFailurePolicy: string(admissionregistrationv1.Ignore),
			want:                 admissionregistrationv1beta1.Ignore,
		},
		{
			name:                 "explicit Fail overrides Ignore default",
			defaultFailurePolicy: string(admissionregistrationv1.Ignore),
			sourceFailurePolicy:  ptr.To(string(admissionregistrationv1.Fail)),
			want:                 admissionregistrationv1beta1.Fail,
		},
		{
			name:                 "explicit Ignore overrides Fail default",
			defaultFailurePolicy: string(admissionregistrationv1.Fail),
			sourceFailurePolicy:  ptr.To(string(admissionregistrationv1.Ignore)),
			want:                 admissionregistrationv1beta1.Ignore,
		},
	}

	webhookConfig := &webhookconfigcache.WebhookMatchingConfig{
		Rules: []admissionregistrationv1.RuleWithOperations{
			{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
				Rule: admissionregistrationv1.Rule{
					APIGroups:   []string{"*"},
					APIVersions: []string{"*"},
					Resources:   []string{"*"},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := schema.SetDefaultFailurePolicyForK8sNativeValidation(test.defaultFailurePolicy); err != nil {
				t.Fatalf("setting default K8sNativeValidation failure policy: %v", err)
			}

			source := &schema.Source{
				FailurePolicy: test.sourceFailurePolicy,
				Validations: []schema.Validation{
					{
						Expression: "true",
						Message:    "always passes",
					},
				},
			}
			rawSrc := source.MustToUnstructured()
			template := &templates.ConstraintTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "somepolicy"},
				Spec: templates.ConstraintTemplateSpec{
					CRD: templates.CRD{
						Spec: templates.CRDSpec{
							Names: templates.Names{
								Kind: "SomePolicy",
							},
						},
					},
					Targets: []templates.Target{
						{
							Code: []templates.Code{
								{
									Engine: schema.Name,
									Source: &templates.Anything{
										Value: rawSrc,
									},
								},
							},
						},
					},
				},
			}

			constructors := []struct {
				name string
				call func() (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error)
			}{
				{
					name: "default match configuration",
					call: func() (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error) {
						return TemplateToPolicyDefinition(template)
					},
				},
				{
					name: "synced webhook configuration",
					call: func() (*admissionregistrationv1beta1.ValidatingAdmissionPolicy, error) {
						return TemplateToPolicyDefinitionWithWebhookConfig(template, webhookConfig, nil, nil)
					},
				},
			}

			for _, constructor := range constructors {
				t.Run(constructor.name, func(t *testing.T) {
					policy, err := constructor.call()
					if err != nil {
						t.Fatalf("constructing policy returned an unexpected error: %v", err)
					}
					if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != test.want {
						t.Fatalf("FailurePolicy = %v, want %s", policy.Spec.FailurePolicy, test.want)
					}
				})
			}
		})
	}
}

func TestTemplateToPolicyDefinitionWithWebhookConfig(t *testing.T) {
	baseSource := &schema.Source{
		FailurePolicy: ptr.To[string]("Fail"),
		MatchConditions: []schema.MatchCondition{
			{
				Name:       "template_condition",
				Expression: "true",
			},
		},
		Variables: []schema.Variable{
			{
				Name:       "my_var",
				Expression: "true",
			},
		},
		Validations: []schema.Validation{
			{
				Expression:        "variables.my_var == true",
				Message:           "validation failed",
				MessageExpression: `"validation message"`,
			},
		},
	}

	tests := []struct {
		name                     string
		kind                     string
		source                   *schema.Source
		webhookConfig            *webhookconfigcache.WebhookMatchingConfig
		excludedNamespaces       []string
		exemptedNamespaces       []string
		expectedMatchConditions  int
		expectedResourceRules    int
		hasNamespaceSelector     bool
		hasObjectSelector        bool
		hasWebhookMatchCondition bool
		hasExcludedCondition     bool
		hasExemptedCondition     bool
		expectedErr              error
	}{
		{
			name:                    "with nil webhook config",
			kind:                    "TestPolicy",
			source:                  baseSource,
			webhookConfig:           nil,
			excludedNamespaces:      nil,
			exemptedNamespaces:      nil,
			expectedMatchConditions: 5, // 1 template + 4 standard matchers
			expectedResourceRules:   1, // default wildcard rule
			hasNamespaceSelector:    false,
			hasObjectSelector:       false,
		},
		{
			name:   "with webhook config and rules",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"apps"},
							APIVersions: []string{"v1"},
							Resources:   []string{"deployments"},
						},
					},
				},
			},
			excludedNamespaces:      nil,
			exemptedNamespaces:      nil,
			expectedMatchConditions: 5,
			expectedResourceRules:   1,
			hasNamespaceSelector:    false,
			hasObjectSelector:       false,
		},
		{
			name:   "with webhook config including selectors",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"env": "prod"},
				},
				ObjectSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": "web"},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				},
			},
			excludedNamespaces:      nil,
			exemptedNamespaces:      nil,
			expectedMatchConditions: 5,
			expectedResourceRules:   1,
			hasNamespaceSelector:    true,
			hasObjectSelector:       true,
		},
		{
			name:   "with webhook config and match conditions",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "webhook_user_check",
						Expression: "request.userInfo.username != 'system:admin'",
					},
				},
			},
			excludedNamespaces:       nil,
			exemptedNamespaces:       nil,
			expectedMatchConditions:  6, // 1 template + 4 standard + 1 webhook
			expectedResourceRules:    1,
			hasWebhookMatchCondition: true,
		},
		{
			name:                    "with excluded namespaces",
			kind:                    "TestPolicy",
			source:                  baseSource,
			webhookConfig:           nil,
			excludedNamespaces:      []string{"kube-system", "kube-public"},
			exemptedNamespaces:      nil,
			expectedMatchConditions: 6, // 1 template + 4 standard + 1 excluded
			expectedResourceRules:   1,
			hasExcludedCondition:    true,
		},
		{
			name:                    "with exempted namespaces",
			kind:                    "TestPolicy",
			source:                  baseSource,
			webhookConfig:           nil,
			excludedNamespaces:      nil,
			exemptedNamespaces:      []string{"gatekeeper-system"},
			expectedMatchConditions: 5, // 1 template + 4 standard
			expectedResourceRules:   1,
			hasExemptedCondition:    false,
		},
		{
			name:                    "with both excluded and exempted namespaces",
			kind:                    "TestPolicy",
			source:                  baseSource,
			webhookConfig:           nil,
			excludedNamespaces:      []string{"kube-system"},
			exemptedNamespaces:      []string{"gatekeeper-system"},
			expectedMatchConditions: 6, // 1 template + 4 standard + 1 excluded
			expectedResourceRules:   1,
			hasExcludedCondition:    true,
			hasExemptedCondition:    false,
		},
		{
			name:   "with webhook config and namespace exclusions",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"monitor": "true"},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{
							admissionregistrationv1.Create,
							admissionregistrationv1.Update,
							admissionregistrationv1.Delete,
						},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"*"},
							APIVersions: []string{"*"},
							Resources:   []string{"*"},
						},
					},
				},
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{
						Name:       "check_namespace",
						Expression: "object.metadata.namespace != 'default'",
					},
				},
			},
			excludedNamespaces:       []string{"kube-system", "kube-public"},
			exemptedNamespaces:       []string{"gatekeeper-system", "monitoring"},
			expectedMatchConditions:  7, // 1 template + 4 standard + 1 webhook + 1 excluded
			expectedResourceRules:    1,
			hasNamespaceSelector:     true,
			hasWebhookMatchCondition: true,
			hasExcludedCondition:     true,
			hasExemptedCondition:     false,
		},
		{
			name:   "with multiple webhook rules",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"apps"},
							APIVersions: []string{"v1"},
							Resources:   []string{"deployments"},
						},
					},
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"services"},
						},
					},
				},
			},
			excludedNamespaces:      nil,
			exemptedNamespaces:      nil,
			expectedMatchConditions: 5,
			expectedResourceRules:   2,
		},
		{
			name:   "with webhook config and match policy",
			kind:   "TestPolicy",
			source: baseSource,
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				MatchPolicy: (*admissionregistrationv1.MatchPolicyType)(ptr.To(string(admissionregistrationv1.Equivalent))),
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				},
			},
			excludedNamespaces:      nil,
			exemptedNamespaces:      nil,
			expectedMatchConditions: 5,
			expectedResourceRules:   1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rawSrc := test.source.MustToUnstructured()

			template := &templates.ConstraintTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name: strings.ToLower(test.kind),
				},
				Spec: templates.ConstraintTemplateSpec{
					CRD: templates.CRD{
						Spec: templates.CRDSpec{
							Names: templates.Names{
								Kind: test.kind,
							},
						},
					},
					Targets: []templates.Target{
						{
							Code: []templates.Code{
								{
									Engine: schema.Name,
									Source: &templates.Anything{
										Value: rawSrc,
									},
								},
							},
						},
					},
				},
			}

			policy, err := TemplateToPolicyDefinitionWithWebhookConfig(
				template,
				test.webhookConfig,
				test.excludedNamespaces,
				test.exemptedNamespaces,
			)

			if !errors.Is(err, test.expectedErr) {
				t.Errorf("unexpected error. got %v; wanted %v", err, test.expectedErr)
				return
			}

			if test.expectedErr != nil {
				return // Expected an error, no need to check further
			}

			if policy == nil {
				t.Fatal("expected non-nil policy")
				return
			}

			// Verify match conditions count
			if len(policy.Spec.MatchConditions) != test.expectedMatchConditions {
				t.Errorf("expected %d match conditions, got %d", test.expectedMatchConditions, len(policy.Spec.MatchConditions))
			}

			// Verify resource rules count
			if len(policy.Spec.MatchConstraints.ResourceRules) != test.expectedResourceRules {
				t.Errorf("expected %d resource rules, got %d", test.expectedResourceRules, len(policy.Spec.MatchConstraints.ResourceRules))
			}

			// Verify namespace selector
			if test.hasNamespaceSelector {
				if policy.Spec.MatchConstraints.NamespaceSelector == nil {
					t.Error("expected namespace selector but got nil")
				}
			}

			// Verify object selector
			if test.hasObjectSelector {
				if policy.Spec.MatchConstraints.ObjectSelector == nil {
					t.Error("expected object selector but got nil")
				}
			}

			// Verify webhook match condition exists
			if test.hasWebhookMatchCondition {
				found := false
				for _, cond := range policy.Spec.MatchConditions {
					if strings.Contains(cond.Name, "webhook") || strings.Contains(cond.Name, "check") {
						found = true
						break
					}
				}
				if !found {
					t.Error("expected webhook match condition but not found")
				}
			}

			// Verify excluded namespaces condition
			if test.hasExcludedCondition {
				found := false
				for _, cond := range policy.Spec.MatchConditions {
					if strings.Contains(cond.Name, "global_excluded") {
						found = true
						break
					}
				}
				if !found {
					t.Error("expected excluded namespaces condition but not found")
				}
			}

			foundExempted := false
			for _, condition := range policy.Spec.MatchConditions {
				if condition.Name == "gatekeeper_internal_match_global_exempted_namespaces" {
					foundExempted = true
				}
			}
			if foundExempted != test.hasExemptedCondition {
				t.Errorf("exempted namespaces condition present = %v, want %v", foundExempted, test.hasExemptedCondition)
			}

			// Verify policy name format
			expectedName := fmt.Sprintf("gatekeeper-%s", strings.ToLower(test.kind))
			if policy.Name != expectedName {
				t.Errorf("expected policy name %q, got %q", expectedName, policy.Name)
			}

			// Verify ParamKind is set correctly
			if policy.Spec.ParamKind == nil {
				t.Fatal("expected non-nil ParamKind")
			}
			if policy.Spec.ParamKind.Kind != test.kind {
				t.Errorf("expected ParamKind.Kind %q, got %q", test.kind, policy.Spec.ParamKind.Kind)
			}

			// Verify standard variables are present
			foundObject := false
			foundParams := false
			for _, v := range policy.Spec.Variables {
				if v.Name == schema.ObjectName {
					foundObject = true
				}
				if v.Name == schema.ParamsName {
					foundParams = true
				}
			}
			if !foundObject {
				t.Error("expected object variable but not found")
			}
			if !foundParams {
				t.Error("expected params variable but not found")
			}
		})
	}
}

func TestVAPNamespaceExemptionMatching(t *testing.T) {
	const ignoreLabel = "admission.gatekeeper.sh/ignore"
	ignoreSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: ignoreLabel, Operator: metav1.LabelSelectorOpDoesNotExist},
		},
	}
	customSelector := ignoreSelector.DeepCopy()
	customSelector.MatchLabels = map[string]string{"environment": "production"}
	source := &schema.Source{
		FailurePolicy: ptr.To("Fail"),
		Validations:   []schema.Validation{{Expression: "false", Message: "test denial"}},
	}
	template := &templates.ConstraintTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "testnamespaceexemption"},
		Spec: templates.ConstraintTemplateSpec{
			CRD: templates.CRD{Spec: templates.CRDSpec{Names: templates.Names{Kind: "TestNamespaceExemption"}}},
			Targets: []templates.Target{{
				Code: []templates.Code{{Engine: schema.Name, Source: &templates.Anything{Value: source.MustToUnstructured()}}},
			}},
		},
	}
	tests := []struct {
		name            string
		kind            string
		resource        string
		namespaceLabels map[string]string
		objectLabels    map[string]string
		selector        *metav1.LabelSelector
		excluded        []string
		wantMatch       bool
	}{
		{name: "unlabeled namespace remains in scope", kind: "ConfigMap", resource: "configmaps", wantMatch: true},
		{name: "labeled namespace is exempt", kind: "ConfigMap", resource: "configmaps", namespaceLabels: map[string]string{ignoreLabel: ""}},
		{name: "ignore label value does not matter", kind: "ConfigMap", resource: "configmaps", namespaceLabels: map[string]string{ignoreLabel: "false"}},
		{name: "resource label cannot exempt its namespace", kind: "ConfigMap", resource: "configmaps", objectLabels: map[string]string{ignoreLabel: ""}, wantMatch: true},
		{name: "unlabeled Namespace remains in scope", kind: "Namespace", resource: "namespaces", wantMatch: true},
		{name: "labeled Namespace is exempt", kind: "Namespace", resource: "namespaces", namespaceLabels: map[string]string{ignoreLabel: ""}},
		{name: "cluster scoped resource remains in scope", kind: "Node", resource: "nodes", objectLabels: map[string]string{ignoreLabel: ""}, wantMatch: true},
		{name: "custom selector matches", kind: "ConfigMap", resource: "configmaps", selector: customSelector, namespaceLabels: map[string]string{"environment": "production"}, wantMatch: true},
		{name: "custom selector excludes", kind: "ConfigMap", resource: "configmaps", selector: customSelector, namespaceLabels: map[string]string{"environment": "development"}},
		{name: "empty selector enforces labeled namespace", kind: "ConfigMap", resource: "configmaps", selector: &metav1.LabelSelector{}, namespaceLabels: map[string]string{ignoreLabel: ""}, wantMatch: true},
		{name: "Config exclusion remains effective", kind: "ConfigMap", resource: "configmaps", excluded: []string{"team-*"}},
	}
	for _, test := range tests {
		for _, operation := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete} {
			t.Run(fmt.Sprintf("%s/%s", test.name, operation), func(t *testing.T) {
				selector := test.selector
				if selector == nil {
					selector = ignoreSelector
				}
				config := &webhookconfigcache.WebhookMatchingConfig{
					NamespaceSelector: selector,
					Rules: []admissionregistrationv1.RuleWithOperations{{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
						Rule:       admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}},
					}},
				}
				policy, err := TemplateToPolicyDefinitionWithWebhookConfig(template, config, test.excluded, []string{"team-payments", "team-*", "*-payments"})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(policy.Spec.MatchConstraints.NamespaceSelector, selector) {
					t.Fatal("generated policy changed the webhook namespace selector")
				}
				namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team-payments", Labels: test.namespaceLabels}}
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				if err := indexer.Add(namespace); err != nil {
					t.Fatal(err)
				}
				predicate := &namespacematcher.Matcher{NamespaceLister: corelisters.NewNamespaceLister(indexer)}
				accessor := webhook.NewValidatingWebhookAccessor("test", "test", &admissionregistrationv1.ValidatingWebhook{
					NamespaceSelector: policy.Spec.MatchConstraints.NamespaceSelector,
				})
				object := &unstructured.Unstructured{}
				object.SetGroupVersionKind(rschema.GroupVersionKind{Version: "v1", Kind: test.kind})
				object.SetName("test-object")
				object.SetLabels(test.objectLabels)
				requestNamespace := namespace.Name
				switch test.kind {
				case "Namespace":
					object.SetName(namespace.Name)
					object.SetLabels(test.namespaceLabels)
				case "Node":
					requestNamespace = ""
				default:
					object.SetNamespace(namespace.Name)
				}
				encoded, err := json.Marshal(object.Object)
				if err != nil {
					t.Fatal(err)
				}
				request := &admissionv1.AdmissionRequest{
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: test.kind},
					Resource:  metav1.GroupVersionResource{Version: "v1", Resource: test.resource},
					Name:      object.GetName(),
					Namespace: requestNamespace,
					Operation: operation,
				}
				if operation != admissionv1.Delete {
					request.Object = runtime.RawExtension{Raw: encoded}
				}
				if operation != admissionv1.Create {
					request.OldObject = runtime.RawExtension{Raw: encoded}
				}
				attributes, err := RequestToVersionedAttributes(request)
				if err != nil {
					t.Fatal(err)
				}
				matchesNamespace, statusErr := predicate.MatchNamespaceSelector(accessor, attributes)
				if statusErr != nil {
					t.Fatal(statusErr)
				}
				expressions := make([]cel.ExpressionAccessor, 0, len(policy.Spec.MatchConditions))
				for _, condition := range policy.Spec.MatchConditions {
					expressions = append(expressions, &matchconditions.MatchCondition{Name: condition.Name, Expression: condition.Expression})
				}
				compiler, err := cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
				if err != nil {
					t.Fatal(err)
				}
				evaluator := compiler.CompileCondition(expressions, cel.OptionalVariableDeclarations{HasParams: true}, environment.StoredExpressions)
				if compilationErrors := evaluator.CompilationErrors(); len(compilationErrors) != 0 {
					t.Fatalf("compiling match conditions: %v", compilationErrors)
				}
				matcher := matchconditions.NewMatcher(evaluator, ptr.To(admissionregistrationv1.Fail), "policy", "validate", policy.Name)
				constraint := &unstructured.Unstructured{Object: map[string]interface{}{}}
				result := matcher.Match(context.Background(), attributes, constraint, nil)
				if result.Error != nil {
					t.Fatal(result.Error)
				}
				if got := matchesNamespace && result.Matches; got != test.wantMatch {
					t.Errorf("policy matches = %v, want %v", got, test.wantMatch)
				}
			})
		}
	}
}

func TestConvertWebhookRulesToResourceRules(t *testing.T) {
	tests := []struct {
		name             string
		rules            []admissionregistrationv1beta1.RuleWithOperations
		ctOps            []admissionregistrationv1beta1.OperationType
		expectedCount    int
		expectError      bool
		validateFirst    bool
		expectedError    error
		expectedOpsCount int
	}{
		{
			name:             "empty rules",
			rules:            []admissionregistrationv1beta1.RuleWithOperations{},
			ctOps:            nil,
			expectedCount:    0,
			expectError:      false,
			validateFirst:    false,
			expectedOpsCount: 0,
		},
		{
			name: "single rule with nil ctOps",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            nil,
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedOpsCount: 1,
		},
		{
			name: "single rule with matching ctOps",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create},
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedOpsCount: 1,
		},
		{
			name: "single rule with no operation match",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Update},
			expectedCount:    0,
			expectError:      true,
			validateFirst:    true,
			expectedError:    ErrOperationNoMatch,
			expectedOpsCount: 0,
		},
		{
			name: "multiple rules with ctOps",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{""},
						APIVersions: []string{"v1"},
						Resources:   []string{"pods"},
					},
				},
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Delete, admissionregistrationv1beta1.Create},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create},
			expectedCount:    2,
			expectError:      false,
			validateFirst:    true,
			expectedError:    ErrOperationMismatch,
			expectedOpsCount: 1,
		},
		{
			name: "webhook rule with wildcard operation and specific ctOps",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedOpsCount: 2,
		},
		{
			name: "specific webhook rule with wildcard ctOps",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedError:    ErrOperationMismatch,
			expectedOpsCount: 2,
		},
		{
			name: "both webhook and ctOps with wildcard",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedOpsCount: 4,
		},
		{
			name: "wildcard webhook with no matching specific ctOps should work",
			rules: []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			},
			ctOps:            []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Connect},
			expectedCount:    1,
			expectError:      false,
			validateFirst:    true,
			expectedOpsCount: 1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result, err := convertWebhookRulesToResourceRules(test.rules, test.ctOps)

			// Check error expectation
			if test.expectError && err == nil {
				t.Error("expected error but got none")
			}
			if !test.expectError && err != nil {
				// Check if it's just a mismatch warning (which still returns results)
				if !errors.Is(err, ErrOperationMismatch) {
					t.Errorf("unexpected error: %v", err)
				}
			}

			// Check for specific expected error
			if test.expectedError != nil && err != nil {
				if !errors.Is(err, test.expectedError) {
					t.Errorf("expected %v but got: %v", test.expectedError, err)
				}
			}

			if len(result) != test.expectedCount {
				t.Errorf("expected %d resource rules, got %d", test.expectedCount, len(result))
			}

			if test.validateFirst && len(result) > 0 {
				if test.ctOps == nil {
					if len(result[0].Operations) != len(test.rules[0].Operations) {
						t.Errorf("expected %d operations, got %d", len(test.rules[0].Operations), len(result[0].Operations))
					}
				} else if !test.expectError {
					if len(result[0].Operations) != test.expectedOpsCount {
						t.Errorf("expected %d operations, got %d", test.expectedOpsCount, len(result[0].Operations))
					}
				}

				// Verify APIGroups, APIVersions, Resources are preserved
				if !reflect.DeepEqual(result[0].APIGroups, test.rules[0].APIGroups) {
					t.Errorf("APIGroups mismatch: got %v, want %v", result[0].APIGroups, test.rules[0].APIGroups)
				}
				if !reflect.DeepEqual(result[0].APIVersions, test.rules[0].APIVersions) {
					t.Errorf("APIVersions mismatch: got %v, want %v", result[0].APIVersions, test.rules[0].APIVersions)
				}
				if !reflect.DeepEqual(result[0].Resources, test.rules[0].Resources) {
					t.Errorf("Resources mismatch: got %v, want %v", result[0].Resources, test.rules[0].Resources)
				}
			}
		})
	}
}

// TestConvertWebhookRulesToResourceRulesOperationOrder asserts operations are
// emitted in canonical order (CREATE, UPDATE, DELETE, CONNECT).
func TestConvertWebhookRulesToResourceRulesOperationOrder(t *testing.T) {
	tests := []struct {
		name     string
		ruleOps  []admissionregistrationv1beta1.OperationType
		ctOps    []admissionregistrationv1beta1.OperationType
		expected []admissionregistrationv1beta1.OperationType
	}{
		{
			name:     "intersection preserves canonical order",
			ruleOps:  []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Delete, admissionregistrationv1beta1.Update, admissionregistrationv1beta1.Create},
			ctOps:    []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Update, admissionregistrationv1beta1.Create},
			expected: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
		},
		{
			name:     "wildcard rule intersected with all ops is canonical",
			ruleOps:  []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			ctOps:    []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			expected: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update, admissionregistrationv1beta1.Delete, admissionregistrationv1beta1.Connect},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rules := []admissionregistrationv1beta1.RuleWithOperations{
				{
					Operations: test.ruleOps,
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   []string{"apps"},
						APIVersions: []string{"v1"},
						Resources:   []string{"deployments"},
					},
				},
			}

			// Repeat: set iteration order varies between calls.
			for i := 0; i < 20; i++ {
				result, err := convertWebhookRulesToResourceRules(rules, test.ctOps)
				if err != nil && !errors.Is(err, ErrOperationMismatch) {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(result) != 1 {
					t.Fatalf("expected 1 resource rule, got %d", len(result))
				}
				if !reflect.DeepEqual(result[0].Operations, test.expected) {
					t.Fatalf("operations = %v, want %v", result[0].Operations, test.expected)
				}
			}
		})
	}
}

func TestExpandWildcardOperations(t *testing.T) {
	allOps := []admissionregistrationv1beta1.OperationType{
		admissionregistrationv1beta1.Create,
		admissionregistrationv1beta1.Update,
		admissionregistrationv1beta1.Delete,
		admissionregistrationv1beta1.Connect,
	}

	tests := []struct {
		name     string
		ops      []admissionregistrationv1beta1.OperationType
		expected []admissionregistrationv1beta1.OperationType
	}{
		{
			name:     "wildcard operation expands to all",
			ops:      []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			expected: allOps,
		},
		{
			name:     "specific operations remain unchanged",
			ops:      []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
			expected: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.Update},
		},
		{
			name:     "empty operations remain empty",
			ops:      []admissionregistrationv1beta1.OperationType{},
			expected: []admissionregistrationv1beta1.OperationType{},
		},
		{
			name:     "wildcard with other operations expands to all",
			ops:      []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.Create, admissionregistrationv1beta1.OperationAll},
			expected: allOps,
		},
		{
			name:     "nil operations remain nil",
			ops:      nil,
			expected: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := expandWildcardOperations(test.ops, allOps)
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("expected %v, got %v", test.expected, result)
			}
		})
	}
}

func TestBuildMatchConstraintsFromWebhookConfig(t *testing.T) {
	tests := []struct {
		name                 string
		webhookConfig        *webhookconfigcache.WebhookMatchingConfig
		expectedRules        int
		hasNamespaceSelector bool
		hasObjectSelector    bool
		hasMatchPolicy       bool
	}{
		{
			name: "basic webhook config",
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"pods"},
						},
					},
				},
			},
			expectedRules:        1,
			hasNamespaceSelector: false,
			hasObjectSelector:    false,
			hasMatchPolicy:       false,
		},
		{
			name: "webhook config with selectors",
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"env": "prod"},
				},
				ObjectSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": "web"},
				},
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{"apps"},
							APIVersions: []string{"v1"},
							Resources:   []string{"deployments"},
						},
					},
				},
			},
			expectedRules:        1,
			hasNamespaceSelector: true,
			hasObjectSelector:    true,
			hasMatchPolicy:       false,
		},
		{
			name: "webhook config with match policy",
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				MatchPolicy: (*admissionregistrationv1.MatchPolicyType)(ptr.To(string(admissionregistrationv1.Exact))),
				Rules: []admissionregistrationv1.RuleWithOperations{
					{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"configmaps"},
						},
					},
				},
			},
			expectedRules:        1,
			hasNamespaceSelector: false,
			hasObjectSelector:    false,
			hasMatchPolicy:       true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Convert v1 rules to v1beta1 rules
			v1beta1Rules := make([]admissionregistrationv1beta1.RuleWithOperations, len(test.webhookConfig.Rules))
			for i, rule := range test.webhookConfig.Rules {
				v1beta1Ops := make([]admissionregistrationv1beta1.OperationType, len(rule.Operations))
				copy(v1beta1Ops, rule.Operations)
				v1beta1Rules[i] = admissionregistrationv1beta1.RuleWithOperations{
					Operations: v1beta1Ops,
					Rule: admissionregistrationv1beta1.Rule{
						APIGroups:   rule.APIGroups,
						APIVersions: rule.APIVersions,
						Resources:   rule.Resources,
						Scope:       rule.Scope,
					},
				}
			}

			// Convert webhook rules to resource rules first
			resourceRules, err := convertWebhookRulesToResourceRules(v1beta1Rules, nil)
			if err != nil {
				t.Errorf("unexpected error converting rules: %v", err)
			}
			result := buildMatchConstraintsFromWebhookConfig(test.webhookConfig, resourceRules)

			if result == nil {
				t.Fatal("expected non-nil match constraints")
				return
			}

			if len(result.ResourceRules) != test.expectedRules {
				t.Errorf("expected %d resource rules, got %d", test.expectedRules, len(result.ResourceRules))
			}

			if test.hasNamespaceSelector && result.NamespaceSelector == nil {
				t.Error("expected namespace selector but got nil")
			}

			if test.hasObjectSelector && result.ObjectSelector == nil {
				t.Error("expected object selector but got nil")
			}

			if test.hasMatchPolicy && result.MatchPolicy == nil {
				t.Error("expected match policy but got nil")
			}
		})
	}
}

func newTestConstraint(enforcementAction string, namespaceSelector, labelSelector *metav1.LabelSelector, constraint *unstructured.Unstructured) *unstructured.Unstructured {
	constraint.SetGroupVersionKind(rschema.GroupVersionKind{Group: constraints.Group, Version: "v1beta1", Kind: "FooTemplate"})
	constraint.SetName("foo-name")
	if namespaceSelector != nil {
		nss, err := runtime.DefaultUnstructuredConverter.ToUnstructured(namespaceSelector)
		if err != nil {
			panic(fmt.Errorf("%w: could not convert namespace selector", err))
		}
		if err := unstructured.SetNestedMap(constraint.Object, nss, "spec", "match", "namespaceSelector"); err != nil {
			panic(fmt.Errorf("%w: could not set namespace selector", err))
		}
	}
	if labelSelector != nil {
		ls, err := runtime.DefaultUnstructuredConverter.ToUnstructured(labelSelector)
		if err != nil {
			panic(fmt.Errorf("%w: could not convert label selector", err))
		}
		if err := unstructured.SetNestedMap(constraint.Object, ls, "spec", "match", "labelSelector"); err != nil {
			panic(fmt.Errorf("%w: could not set label selector", err))
		}
	}
	if enforcementAction != "" {
		if err := unstructured.SetNestedField(constraint.Object, enforcementAction, "spec", "enforcementAction"); err != nil {
			panic(fmt.Errorf("%w: could not set enforcement action", err))
		}
	}
	return constraint
}

func TestConstraintToBinding(t *testing.T) {
	tests := []struct {
		name                 string
		constraint           *unstructured.Unstructured
		enforcementActions   []string
		emitAuditAnnotations bool
		expectedErr          error
		expected             *admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding
	}{
		{
			name:               "empty constraint",
			constraint:         newTestConstraint("", nil, nil, &unstructured.Unstructured{}),
			enforcementActions: []string{"deny"},
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny},
				},
			},
		},
		{
			name:               "with object selector",
			constraint:         newTestConstraint("", nil, &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}}, &unstructured.Unstructured{}),
			enforcementActions: []string{"deny"},
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources: &admissionregistrationv1beta1.MatchResources{
						ObjectSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}},
					},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny},
				},
			},
		},
		{
			name:               "with namespace selector",
			enforcementActions: []string{"deny"},
			constraint:         newTestConstraint("", &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}}, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources: &admissionregistrationv1beta1.MatchResources{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}},
					},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny},
				},
			},
		},
		{
			name:               "with both selectors",
			enforcementActions: []string{"deny"},
			constraint:         newTestConstraint("", &metav1.LabelSelector{MatchLabels: map[string]string{"matchNS": "yes"}}, &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}}, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources: &admissionregistrationv1beta1.MatchResources{
						ObjectSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"match": "yes"}},
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"matchNS": "yes"}},
					},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny},
				},
			},
		},
		{
			name:               "with explicit deny",
			enforcementActions: []string{"deny"},
			constraint:         newTestConstraint("deny", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny},
				},
			},
		},
		{
			name:               "with warn",
			enforcementActions: []string{"warn"},
			constraint:         newTestConstraint("warn", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Warn},
				},
			},
		},
		{
			name:               "with dryrun",
			enforcementActions: []string{"dryrun"},
			constraint:         newTestConstraint("dryrun", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Audit},
				},
			},
		},
		{
			name:                 "audit annotations add Audit to deny",
			enforcementActions:   []string{"deny"},
			emitAuditAnnotations: true,
			constraint:           newTestConstraint("deny", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Deny, admissionregistrationv1beta1.Audit},
				},
			},
		},
		{
			name:                 "audit annotations add Audit to warn",
			enforcementActions:   []string{"warn"},
			emitAuditAnnotations: true,
			constraint:           newTestConstraint("warn", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Warn, admissionregistrationv1beta1.Audit},
				},
			},
		},
		{
			name:                 "audit annotations do not duplicate dryrun Audit",
			enforcementActions:   []string{"dryrun"},
			emitAuditAnnotations: true,
			constraint:           newTestConstraint("dryrun", nil, nil, &unstructured.Unstructured{}),
			expected: &admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: "gatekeeper-footemplate-foo-name",
				},
				Spec: admissionregistrationv1beta1.ValidatingAdmissionPolicyBindingSpec{
					PolicyName: "gatekeeper-footemplate",
					ParamRef: &admissionregistrationv1beta1.ParamRef{
						Name:                    "foo-name",
						ParameterNotFoundAction: ptr.To[admissionregistrationv1beta1.ParameterNotFoundActionType](admissionregistrationv1beta1.AllowAction),
					},
					MatchResources:    &admissionregistrationv1beta1.MatchResources{},
					ValidationActions: []admissionregistrationv1beta1.ValidationAction{admissionregistrationv1beta1.Audit},
				},
			},
		},
		{
			name:               "unrecognized enforcement action",
			enforcementActions: []string{"magicunicorns"},
			constraint:         newTestConstraint("magicunicorns", nil, nil, &unstructured.Unstructured{}),
			expected:           nil,
			expectedErr:        ErrBadEnforcementAction,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			binding, err := constraintToBinding(test.constraint, test.enforcementActions, GetTemplateVAPName(test.constraint.GetKind()), true, test.emitAuditAnnotations)
			if !errors.Is(err, test.expectedErr) {
				t.Errorf("unexpected error. got %v; wanted %v", err, test.expectedErr)
			}
			if !reflect.DeepEqual(binding, test.expected) {
				t.Errorf("got %+v\n\nwant %+v", *binding, *test.expected)
			}
		})
	}
}

func TestVAPAuditAnnotations(t *testing.T) {
	for _, mode := range []struct {
		enabled        bool
		includeSuccess bool
	}{{false, false}, {false, true}, {true, false}} {
		if got := vapAuditAnnotations(mode.enabled, mode.includeSuccess); got != nil {
			t.Fatalf("expected no VAP evaluation marker for mode %+v, got %#v", mode, got)
		}
	}

	want := []admissionregistrationv1beta1.AuditAnnotation{
		{
			Key:             vapEvaluationAuditAnnotationKey,
			ValueExpression: vapEvaluationAuditAnnotationValueExpression,
		},
	}
	if got := vapAuditAnnotations(true, true); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestQuoteNamespaces(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		expected   []string
	}{
		{
			name:       "empty list",
			namespaces: []string{},
			expected:   []string{},
		},
		{
			name:       "single namespace",
			namespaces: []string{"kube-system"},
			expected:   []string{`"kube-system"`},
		},
		{
			name:       "multiple namespaces",
			namespaces: []string{"kube-system", "default", "gatekeeper-system"},
			expected:   []string{`"kube-system"`, `"default"`, `"gatekeeper-system"`},
		},
		{
			name:       "namespace with special characters",
			namespaces: []string{"my-ns-123", "test_namespace"},
			expected:   []string{`"my-ns-123"`, `"test_namespace"`},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := quoteNamespaces(test.namespaces)
			if !reflect.DeepEqual(result, test.expected) {
				t.Errorf("got %v, want %v", result, test.expected)
			}
		})
	}
}

func TestBuildMatchConditions(t *testing.T) {
	tests := []struct {
		name                string
		source              *schema.Source
		excludedNamespaces  []string
		expectedConditions  int
		expectedErr         error
		checkExcludedExists bool
	}{
		{
			name: "basic conditions with no exclusions",
			source: &schema.Source{
				MatchConditions: []schema.MatchCondition{
					{Name: "test_condition", Expression: "true"},
				},
			},
			excludedNamespaces:  nil,
			expectedConditions:  5, // 1 from source + 4 standard matchers
			checkExcludedExists: false,
		},
		{
			name: "with excluded namespaces",
			source: &schema.Source{
				MatchConditions: []schema.MatchCondition{
					{Name: "test_condition", Expression: "true"},
				},
			},
			excludedNamespaces:  []string{"kube-system", "default"},
			expectedConditions:  6, // 1 from source + 4 standard + 1 excluded
			checkExcludedExists: true,
		},
		{
			name: "standard conditions only",
			source: &schema.Source{
				MatchConditions: []schema.MatchCondition{},
			},
			excludedNamespaces:  nil,
			expectedConditions:  4, // 4 standard
			checkExcludedExists: false,
		},
		{
			name: "with template conditions and excluded namespaces",
			source: &schema.Source{
				MatchConditions: []schema.MatchCondition{
					{Name: "test1", Expression: "true"},
					{Name: "test2", Expression: "false"},
				},
			},
			excludedNamespaces:  []string{"kube-system"},
			expectedConditions:  7, // 2 from source + 4 standard + 1 excluded
			checkExcludedExists: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			conditions, err := buildMatchConditions(test.source, test.excludedNamespaces)

			if !errors.Is(err, test.expectedErr) {
				t.Errorf("unexpected error. got %v; wanted %v", err, test.expectedErr)
			}

			if len(conditions) != test.expectedConditions {
				t.Errorf("got %d conditions, want %d", len(conditions), test.expectedConditions)
			}

			// Check for excluded namespaces condition
			foundExcluded := false
			for _, cond := range conditions {
				if strings.Contains(cond.Name, "excluded") {
					foundExcluded = true
					break
				}
			}
			if test.checkExcludedExists && !foundExcluded {
				t.Error("expected excluded namespaces condition but not found")
			}

			for _, cond := range conditions {
				if strings.Contains(cond.Name, "exempted") {
					t.Errorf("unexpected exempted namespaces condition %q", cond.Name)
				}
			}
		})
	}
}

func TestBuildVariables(t *testing.T) {
	tests := []struct {
		name              string
		source            *schema.Source
		expectedMinCount  int
		expectedErr       error
		checkUserVariable bool
	}{
		{
			name: "no user variables",
			source: &schema.Source{
				Variables: []schema.Variable{},
			},
			expectedMinCount:  2, // object and params
			checkUserVariable: false,
		},
		{
			name: "with user variables",
			source: &schema.Source{
				Variables: []schema.Variable{
					{Name: "my_var", Expression: "true"},
					{Name: "another_var", Expression: "false"},
				},
			},
			expectedMinCount:  4, // 2 standard + 2 user
			checkUserVariable: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			variables, err := buildVariables(test.source)

			if !errors.Is(err, test.expectedErr) {
				t.Errorf("unexpected error. got %v; wanted %v", err, test.expectedErr)
			}

			if len(variables) < test.expectedMinCount {
				t.Errorf("got %d variables, want at least %d", len(variables), test.expectedMinCount)
			}

			// Verify standard variables exist
			foundObject := false
			foundParams := false
			for _, v := range variables {
				if v.Name == schema.ObjectName {
					foundObject = true
				}
				if v.Name == schema.ParamsName {
					foundParams = true
				}
			}

			if !foundObject {
				t.Error("expected object variable but not found")
			}
			if !foundParams {
				t.Error("expected params variable but not found")
			}

			// Check for user variables if expected
			if test.checkUserVariable {
				foundUserVar := false
				for _, v := range variables {
					if v.Name == "my_var" {
						foundUserVar = true
						break
					}
				}
				if !foundUserVar {
					t.Error("expected user variable 'my_var' but not found")
				}
			}
		})
	}
}

func TestBuildDefaultMatchConstraints(t *testing.T) {
	constraints := buildDefaultMatchConstraints()

	if constraints == nil {
		t.Fatal("expected non-nil match constraints")
		return
	}

	if len(constraints.ResourceRules) != 1 {
		t.Errorf("expected 1 resource rule, got %d", len(constraints.ResourceRules))
	}

	rule := constraints.ResourceRules[0]
	if len(rule.Operations) != 2 {
		t.Errorf("expected 2 operations, got %d", len(rule.Operations))
	}

	hasCreate := false
	hasUpdate := false
	for _, op := range rule.Operations {
		if op == admissionregistrationv1beta1.Create {
			hasCreate = true
		}
		if op == admissionregistrationv1beta1.Update {
			hasUpdate = true
		}
	}

	if !hasCreate {
		t.Error("expected Create operation")
	}
	if !hasUpdate {
		t.Error("expected Update operation")
	}

	// Check wildcard resources
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "*" {
		t.Errorf("expected wildcard APIGroups, got %v", rule.APIGroups)
	}
	if len(rule.APIVersions) != 1 || rule.APIVersions[0] != "*" {
		t.Errorf("expected wildcard APIVersions, got %v", rule.APIVersions)
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "*" {
		t.Errorf("expected wildcard Resources, got %v", rule.Resources)
	}
	if rule.Scope == nil || *rule.Scope != admissionregistrationv1beta1.AllScopes {
		t.Errorf("expected all scopes, got %v", rule.Scope)
	}
}

func TestAppendWebhookMatchConditions(t *testing.T) {
	tests := []struct {
		name               string
		initialConditions  []admissionregistrationv1beta1.MatchCondition
		webhookConfig      *webhookconfigcache.WebhookMatchingConfig
		expectedCount      int
		checkWebhookExists bool
	}{
		{
			name: "nil webhook config",
			initialConditions: []admissionregistrationv1beta1.MatchCondition{
				{Name: "test1", Expression: "true"},
			},
			webhookConfig:      nil,
			expectedCount:      1,
			checkWebhookExists: false,
		},
		{
			name: "webhook config with no match conditions",
			initialConditions: []admissionregistrationv1beta1.MatchCondition{
				{Name: "test1", Expression: "true"},
			},
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				MatchConditions: []admissionregistrationv1.MatchCondition{},
			},
			expectedCount:      1,
			checkWebhookExists: false,
		},
		{
			name: "webhook config with match conditions",
			initialConditions: []admissionregistrationv1beta1.MatchCondition{
				{Name: "test1", Expression: "true"},
			},
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{Name: "webhook_condition", Expression: "request.userInfo.username != 'admin'"},
				},
			},
			expectedCount:      2,
			checkWebhookExists: true,
		},
		{
			name:              "empty initial conditions with webhook conditions",
			initialConditions: []admissionregistrationv1beta1.MatchCondition{},
			webhookConfig: &webhookconfigcache.WebhookMatchingConfig{
				MatchConditions: []admissionregistrationv1.MatchCondition{
					{Name: "webhook1", Expression: "true"},
					{Name: "webhook2", Expression: "false"},
				},
			},
			expectedCount:      2,
			checkWebhookExists: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := appendWebhookMatchConditions(test.initialConditions, test.webhookConfig)

			if len(result) != test.expectedCount {
				t.Errorf("expected %d conditions, got %d", test.expectedCount, len(result))
			}

			if test.checkWebhookExists {
				foundWebhook := false
				for _, cond := range result {
					if strings.Contains(cond.Name, "webhook") {
						foundWebhook = true
						break
					}
				}
				if !foundWebhook {
					t.Error("expected webhook condition but not found")
				}
			}
		})
	}
}

func TestConstraintToBindingScope(t *testing.T) {
	type target struct {
		name        string
		group       string
		version     string
		kind        string
		resource    string
		subresource string
		namespace   string
	}
	configMap := target{name: "configmap", version: "v1", kind: "ConfigMap", resource: "configmaps", namespace: "somens"}
	podStatus := target{name: "pod_status", version: "v1", kind: "Pod", resource: "pods", subresource: "status", namespace: "somens"}
	deployment := target{name: "deployment", group: "apps", version: "v1", kind: "Deployment", resource: "deployments", namespace: "somens"}
	clusterRole := target{name: "clusterrole", group: "rbac.authorization.k8s.io", version: "v1", kind: "ClusterRole", resource: "clusterroles"}
	clusterCustom := target{name: "cluster_custom", group: "example.com", version: "v1alpha1", kind: "XThing", resource: "xthings"}
	// The API server sets the request namespace to the name of a Namespace object.
	namespaceObject := target{name: "namespace", version: "v1", kind: "Namespace", resource: "namespaces", namespace: "somens"}
	// A namespaced custom resource that happens to be called Namespace is not a core Namespace.
	customNamespace := target{name: "custom_namespace", group: "example.com", version: "v1", kind: "Namespace", resource: "namespaces", namespace: "somens"}
	targets := []target{configMap, podStatus, deployment, clusterRole, clusterCustom, namespaceObject, customNamespace}

	all := map[string]bool{}
	for _, tgt := range targets {
		all[tgt.name] = true
	}
	namespacedOnly := map[string]bool{configMap.name: true, podStatus.name: true, deployment.name: true, customNamespace.name: true}
	clusterOnly := map[string]bool{clusterRole.name: true, clusterCustom.name: true, namespaceObject.name: true}

	tests := []struct {
		name      string
		scope     interface{}
		setScope  bool
		wantScope *admissionregistrationv1beta1.ScopeType
		wantErr   error
		matches   map[string]bool
	}{
		{name: "no scope", matches: all},
		{name: "null scope", scope: nil, setScope: true, matches: all},
		{name: "wildcard", scope: "*", setScope: true, matches: all},
		{name: "unknown scope", scope: "namespaced", setScope: true, matches: all},
		{name: "non-string scope", scope: int64(1), setScope: true, wantErr: ErrBadMatchScope},
		{name: "Namespaced", scope: "Namespaced", setScope: true, wantScope: ptr.To(admissionregistrationv1beta1.NamespacedScope), matches: namespacedOnly},
		{name: "Cluster", scope: "Cluster", setScope: true, wantScope: ptr.To(admissionregistrationv1beta1.ClusterScope), matches: clusterOnly},
	}

	bindingFuncs := map[string]func(*unstructured.Unstructured, []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error){
		"template":   ConstraintToBinding,
		"constraint": ConstraintToInlinedBinding,
	}
	operations := []admission.Operation{admission.Create, admission.Update, admission.Delete, admission.Connect}

	// --sync-vap-enforcement-scope controls inheritance from the webhook and Config,
	// not the constraint's own scope, so the binding must not depend on it.
	originalSync := *SyncVAPScope
	t.Cleanup(func() { *SyncVAPScope = originalSync })

	for _, syncScope := range []bool{true, false} {
		for _, test := range tests {
			for mode, toBinding := range bindingFuncs {
				t.Run(fmt.Sprintf("sync=%t/%s/%s", syncScope, mode, test.name), func(t *testing.T) {
					*SyncVAPScope = syncScope
					constraint := newTestConstraint("", nil, nil, &unstructured.Unstructured{})
					if test.setScope {
						if err := unstructured.SetNestedField(constraint.Object, test.scope, "spec", "match", "scope"); err != nil {
							t.Fatal(err)
						}
					}
					binding, err := toBinding(constraint, []string{"deny"})
					if !errors.Is(err, test.wantErr) {
						t.Fatalf("got error %v, want %v", err, test.wantErr)
					}
					if test.wantErr != nil {
						return
					}

					rules := binding.Spec.MatchResources.ResourceRules
					if test.wantScope == nil {
						if len(rules) != 0 {
							t.Fatalf("expected no resource rules, got %+v", rules)
						}
					} else if want := scopedResourceRules(*test.wantScope); !reflect.DeepEqual(rules, want) {
						// Only the scope may narrow the binding; everything else must stay a wildcard.
						t.Fatalf("got resource rules %+v, want %+v", rules, want)
					}

					for _, tgt := range targets {
						for _, operation := range operations {
							attributes := admission.NewAttributesRecord(nil, nil,
								rschema.GroupVersionKind{Group: tgt.group, Version: tgt.version, Kind: tgt.kind}, tgt.namespace, "somename",
								rschema.GroupVersionResource{Group: tgt.group, Version: tgt.version, Resource: tgt.resource}, tgt.subresource,
								operation, nil, false, nil)
							if got := bindingRulesMatch(rules, attributes); got != test.matches[tgt.name] {
								t.Errorf("%s/%s: binding matches = %v, want %v", tgt.name, operation, got, test.matches[tgt.name])
							}
						}
					}
				})
			}
		}
	}
}

func TestConstraintToBindingMatchGroups(t *testing.T) {
	type target struct {
		name      string
		group     string
		kind      string
		resource  string
		namespace string
	}
	configMap := target{name: "configmap", kind: "ConfigMap", resource: "configmaps", namespace: "somens"}
	deployment := target{name: "deployment", group: "apps", kind: "Deployment", resource: "deployments", namespace: "somens"}
	clusterRole := target{name: "clusterrole", group: "rbac.authorization.k8s.io", kind: "ClusterRole", resource: "clusterroles"}
	claim := target{name: "claim", group: "s3.example.com", kind: "Bucket", resource: "buckets", namespace: "somens"}
	targets := []target{configMap, deployment, clusterRole, claim}
	all := map[string]bool{configMap.name: true, deployment.name: true, clusterRole.name: true, claim.name: true}

	kinds := func(groups ...interface{}) map[string]interface{} {
		return map[string]interface{}{"apiGroups": groups, "kinds": []interface{}{"*"}}
	}
	tests := []struct {
		name       string
		kinds      interface{}
		setKinds   bool
		scope      string
		wantGroups []string
		wantScope  admissionregistrationv1beta1.ScopeType
		wantErr    error
		matches    map[string]bool
	}{
		{name: "no kinds", matches: all},
		{name: "null kinds", setKinds: true, matches: all},
		{name: "empty kinds", kinds: []interface{}{}, setKinds: true, matches: all},
		{name: "single group", kinds: []interface{}{kinds("apps")}, setKinds: true, wantGroups: []string{"apps"}, matches: map[string]bool{deployment.name: true}},
		{name: "core group", kinds: []interface{}{kinds("")}, setKinds: true, wantGroups: []string{""}, matches: map[string]bool{configMap.name: true}},
		{
			name: "union is sorted and deduplicated", setKinds: true,
			kinds:      []interface{}{kinds("s3.example.com", "apps"), kinds("apps", "")},
			wantGroups: []string{"", "apps", "s3.example.com"},
			matches:    map[string]bool{configMap.name: true, deployment.name: true, claim.name: true},
		},
		{name: "wildcard group", kinds: []interface{}{kinds("apps"), kinds("*")}, setKinds: true, matches: all},
		{name: "missing apiGroups", kinds: []interface{}{kinds("apps"), map[string]interface{}{"kinds": []interface{}{"Pod"}}}, setKinds: true, matches: all},
		{name: "null apiGroups", kinds: []interface{}{map[string]interface{}{"apiGroups": nil}}, setKinds: true, matches: all},
		{name: "empty apiGroups", kinds: []interface{}{kinds()}, setKinds: true, matches: all},
		{
			name: "groups with Namespaced scope", setKinds: true, scope: "Namespaced",
			kinds:      []interface{}{kinds("apps", "rbac.authorization.k8s.io")},
			wantGroups: []string{"apps", "rbac.authorization.k8s.io"}, wantScope: admissionregistrationv1beta1.NamespacedScope,
			matches: map[string]bool{deployment.name: true},
		},
		{name: "kinds not a list", kinds: "apps", setKinds: true, wantErr: ErrBadMatchKinds},
		{name: "entry not an object", kinds: []interface{}{"apps"}, setKinds: true, wantErr: ErrBadMatchKinds},
		{name: "apiGroups not a list", kinds: []interface{}{map[string]interface{}{"apiGroups": "apps"}}, setKinds: true, wantErr: ErrBadMatchKinds},
		{name: "group not a string", kinds: []interface{}{kinds(int64(1))}, setKinds: true, wantErr: ErrBadMatchKinds},
		{name: "malformed entry after wildcard", kinds: []interface{}{kinds("*"), "apps"}, setKinds: true, wantErr: ErrBadMatchKinds},
	}

	bindingFuncs := map[string]func(*unstructured.Unstructured, []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error){
		"template":   ConstraintToBinding,
		"constraint": ConstraintToInlinedBinding,
	}
	for _, test := range tests {
		for mode, toBinding := range bindingFuncs {
			t.Run(fmt.Sprintf("%s/%s", mode, test.name), func(t *testing.T) {
				constraint := newTestConstraint("", nil, nil, &unstructured.Unstructured{})
				if test.setKinds {
					if err := unstructured.SetNestedField(constraint.Object, test.kinds, "spec", "match", "kinds"); err != nil {
						t.Fatal(err)
					}
				}
				if test.scope != "" {
					if err := unstructured.SetNestedField(constraint.Object, test.scope, "spec", "match", "scope"); err != nil {
						t.Fatal(err)
					}
				}
				binding, err := toBinding(constraint, []string{"deny"})
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("got error %v, want %v", err, test.wantErr)
				}
				if test.wantErr != nil {
					return
				}

				rules := binding.Spec.MatchResources.ResourceRules
				if test.wantGroups == nil {
					if len(rules) != 0 {
						t.Fatalf("expected no resource rules, got %+v", rules)
					}
				} else {
					scope := test.wantScope
					if scope == "" {
						scope = admissionregistrationv1beta1.AllScopes
					}
					want := scopedResourceRules(scope)
					want[0].Rule.APIGroups = test.wantGroups
					if !reflect.DeepEqual(rules, want) {
						t.Fatalf("got resource rules %+v, want %+v", rules, want)
					}
				}

				for _, tgt := range targets {
					attributes := admission.NewAttributesRecord(nil, nil,
						rschema.GroupVersionKind{Group: tgt.group, Version: "v1", Kind: tgt.kind}, tgt.namespace, "somename",
						rschema.GroupVersionResource{Group: tgt.group, Version: "v1", Resource: tgt.resource}, "",
						admission.Create, nil, false, nil)
					if got := bindingRulesMatch(rules, attributes); got != test.matches[tgt.name] {
						t.Errorf("%s: binding matches = %v, want %v", tgt.name, got, test.matches[tgt.name])
					}
				}
			})
		}
	}
}

// scopedResourceRules is the binding rule expected for a Namespaced or Cluster scope.
func scopedResourceRules(scope admissionregistrationv1beta1.ScopeType) []admissionregistrationv1beta1.NamedRuleWithOperations {
	return []admissionregistrationv1beta1.NamedRuleWithOperations{{
		RuleWithOperations: admissionregistrationv1beta1.RuleWithOperations{
			Operations: []admissionregistrationv1beta1.OperationType{admissionregistrationv1beta1.OperationAll},
			Rule: admissionregistrationv1beta1.Rule{
				APIGroups:   []string{"*"},
				APIVersions: []string{"*"},
				Resources:   []string{"*/*"},
				Scope:       ptr.To(scope),
			},
		},
	}}
}

// Scope rules are added to the binding's MatchResources, so they must not replace the
// label selectors copied from the constraint.
func TestConstraintToBindingScopeKeepsSelectors(t *testing.T) {
	namespaceSelector := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "a"}}
	objectSelector := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "b"}}
	for mode, toBinding := range map[string]func(*unstructured.Unstructured, []string) (*admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding, error){
		"template":   ConstraintToBinding,
		"constraint": ConstraintToInlinedBinding,
	} {
		t.Run(mode, func(t *testing.T) {
			constraint := newTestConstraint("", namespaceSelector, objectSelector, &unstructured.Unstructured{})
			if err := unstructured.SetNestedField(constraint.Object, "Namespaced", "spec", "match", "scope"); err != nil {
				t.Fatal(err)
			}
			binding, err := toBinding(constraint, []string{"deny"})
			if err != nil {
				t.Fatal(err)
			}
			want := &admissionregistrationv1beta1.MatchResources{
				NamespaceSelector: namespaceSelector,
				ObjectSelector:    objectSelector,
				ResourceRules:     scopedResourceRules(admissionregistrationv1beta1.NamespacedScope),
			}
			if !reflect.DeepEqual(binding.Spec.MatchResources, want) {
				t.Fatalf("got match resources %+v, want %+v", binding.Spec.MatchResources, want)
			}
		})
	}
}

// The API server requires a request to match both the policy's match constraints and
// the binding's resource rules, so the wildcard operations on the binding must not
// widen a policy limited to CREATE.
func TestScopedBindingIntersectsPolicyOperations(t *testing.T) {
	template := newInlineTestTemplate(&schema.Source{
		FailurePolicy: ptr.To("Fail"),
		Validations:   []schema.Validation{{Expression: "true"}},
	})
	template.Spec.Targets[0].Operations = []admissionregistrationv1.OperationType{admissionregistrationv1.Create}
	config := &webhookconfigcache.WebhookMatchingConfig{
		Rules: []admissionregistrationv1.RuleWithOperations{{
			Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.OperationAll},
			Rule:       admissionregistrationv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}},
		}},
	}
	constraint := newTestConstraint("", nil, nil, &unstructured.Unstructured{})
	if err := unstructured.SetNestedField(constraint.Object, "Namespaced", "spec", "match", "scope"); err != nil {
		t.Fatal(err)
	}

	templatePolicy, err := TemplateToPolicyDefinitionWithWebhookConfig(template, config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	constraintPolicy, err := ConstraintToPolicyDefinitionWithWebhookConfig(template, constraint, config, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	templateBinding, err := ConstraintToBinding(constraint, []string{"deny"})
	if err != nil {
		t.Fatal(err)
	}
	constraintBinding, err := ConstraintToInlinedBinding(constraint, []string{"deny"})
	if err != nil {
		t.Fatal(err)
	}

	configMap := rschema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	clusterRole := rschema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	tests := []struct {
		name      string
		resource  rschema.GroupVersionResource
		namespace string
		operation admission.Operation
		want      bool
	}{
		{name: "namespaced CREATE", resource: configMap, namespace: "somens", operation: admission.Create, want: true},
		{name: "namespaced UPDATE excluded by policy", resource: configMap, namespace: "somens", operation: admission.Update},
		{name: "cluster-scoped CREATE excluded by binding", resource: clusterRole, operation: admission.Create},
	}
	for mode, pair := range map[string]struct {
		policy  *admissionregistrationv1beta1.ValidatingAdmissionPolicy
		binding *admissionregistrationv1beta1.ValidatingAdmissionPolicyBinding
	}{
		"template":   {templatePolicy, templateBinding},
		"constraint": {constraintPolicy, constraintBinding},
	} {
		for _, test := range tests {
			t.Run(fmt.Sprintf("%s/%s", mode, test.name), func(t *testing.T) {
				attributes := admission.NewAttributesRecord(nil, nil,
					rschema.GroupVersionKind{Group: test.resource.Group, Version: test.resource.Version, Kind: "Thing"}, test.namespace, "somename",
					test.resource, "", test.operation, nil, false, nil)
				got := bindingRulesMatch(pair.policy.Spec.MatchConstraints.ResourceRules, attributes) &&
					bindingRulesMatch(pair.binding.Spec.MatchResources.ResourceRules, attributes)
				if got != test.want {
					t.Errorf("policy and binding match = %v, want %v", got, test.want)
				}
			})
		}
	}
}

// bindingRulesMatch mirrors how the API server evaluates a binding's resource rules:
// empty rules match everything, otherwise any matching rule selects the request.
func bindingRulesMatch(namedRules []admissionregistrationv1beta1.NamedRuleWithOperations, attributes admission.Attributes) bool {
	if len(namedRules) == 0 {
		return true
	}
	for i := range namedRules {
		// v1beta1 Rule and RuleWithOperations are aliases of the v1 types.
		matcher := rules.Matcher{Rule: namedRules[i].RuleWithOperations, Attr: attributes}
		if matcher.Matches() {
			return true
		}
	}
	return false
}

// Kubernetes allows at most 64 match conditions per ValidatingAdmissionPolicy. Scope
// matching lives on the binding, so it must not consume a match condition slot.
func TestScopeDoesNotConsumeMatchConditions(t *testing.T) {
	const (
		maxMatchConditions = 64
		// Before scope support, 60 user conditions plus the 4 standard matchers filled a
		// policy exactly. Pinned on purpose: deriving it from AllMatchersV1Beta1() would
		// hide a matcher that consumes a slot again.
		numUserConditions = 60
	)
	userConditions := make([]schema.MatchCondition, 0, numUserConditions)
	for i := 0; i < numUserConditions; i++ {
		// Distinct expressions so a swapped or rewritten condition is detected.
		userConditions = append(userConditions, schema.MatchCondition{Name: fmt.Sprintf("user-%d", i), Expression: fmt.Sprintf("%d >= 0", i)})
	}
	template := newInlineTestTemplate(&schema.Source{
		FailurePolicy:   ptr.To("Fail"),
		MatchConditions: userConditions,
		Validations:     []schema.Validation{{Expression: "true"}},
	})
	// checkConditions asserts that every user condition survives unchanged and that the
	// policy stays within the API server's limit.
	checkConditions := func(t *testing.T, mode string, conditions []admissionregistrationv1beta1.MatchCondition) {
		t.Helper()
		if len(conditions) > maxMatchConditions {
			t.Errorf("%s: got %d match conditions, want at most %d", mode, len(conditions), maxMatchConditions)
		}
		for _, user := range userConditions {
			want := admissionregistrationv1beta1.MatchCondition{Name: user.Name, Expression: user.Expression}
			if !slices.Contains(conditions, want) {
				t.Errorf("%s: user match condition %+v was dropped or changed", mode, want)
			}
		}
	}

	policy, err := TemplateToPolicyDefinition(template)
	if err != nil {
		t.Fatal(err)
	}
	checkConditions(t, "template mode", policy.Spec.MatchConditions)

	// Populate every translated match field so per-constraint specialization keeps all
	// standard matchers and the policy is full, as in template mode.
	newConstraint := func(scope string) *unstructured.Unstructured {
		constraint := newTestConstraint("", nil, nil, &unstructured.Unstructured{})
		match := map[string]interface{}{
			"kinds":              []interface{}{map[string]interface{}{"apiGroups": []interface{}{""}, "kinds": []interface{}{"ConfigMap"}}},
			"namespaces":         []interface{}{"somens"},
			"excludedNamespaces": []interface{}{"otherns"},
			"name":               "somename",
		}
		if scope != "" {
			match["scope"] = scope
		}
		if err := unstructured.SetNestedMap(constraint.Object, match, "spec", "match"); err != nil {
			t.Fatal(err)
		}
		return constraint
	}
	baseline, err := ConstraintToPolicyDefinitionWithWebhookConfig(template, newConstraint(""), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkConditions(t, "constraint mode baseline", baseline.Spec.MatchConditions)

	for _, scope := range []string{"Namespaced", "Cluster", "*"} {
		t.Run(scope, func(t *testing.T) {
			policy, err := ConstraintToPolicyDefinitionWithWebhookConfig(template, newConstraint(scope), nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			checkConditions(t, "constraint mode", policy.Spec.MatchConditions)
			if !reflect.DeepEqual(policy.Spec.MatchConditions, baseline.Spec.MatchConditions) {
				t.Errorf("constraint mode: scope changed the match conditions\ngot  %+v\nwant %+v", policy.Spec.MatchConditions, baseline.Spec.MatchConditions)
			}
		})
	}
}
