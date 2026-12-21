package transform

import (
	"reflect"
	"slices"
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/webhookconfig/webhookconfigcache"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	admissionv1 "k8s.io/api/admission/v1"
	v1 "k8s.io/api/admissionregistration/v1"
	v1beta1 "k8s.io/api/admissionregistration/v1beta1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
	"k8s.io/utils/ptr"
)

const (
	podKind        = "Pod"
	configMapKind  = "ConfigMap"
	customGroup    = "example.org"
	apiGroupsField = "apiGroups"
	kindsField     = "kinds"
)

func TestConstraintResourceFilter(t *testing.T) {
	core := []string{""}
	all := []string{"*"}
	for _, tc := range []struct {
		name      string
		kinds     kindMatcher
		groups    []string
		resources []string
	}{
		{"core", kindMatcher{{Groups: core, Kinds: []string{"Service", podKind}}, {Groups: core, Kinds: []string{podKind}}}, core, []string{string(corev1.ResourcePods), string(corev1.ResourceServices)}},
		{"additional core resources", kindMatcher{{Groups: core, Kinds: []string{"Endpoints", "Event", "LimitRange", "Namespace", "Node", "PersistentVolume", "PodTemplate", "ServiceAccount"}}}, core, []string{"endpoints", "events", "limitranges", "namespaces", "nodes", "persistentvolumes", "podtemplates", "serviceaccounts"}},
		{"unmapped kind", kindMatcher{{Groups: core, Kinds: []string{podKind, "FutureKind"}}}, core, all},
		{"wildcard kind", kindMatcher{{Groups: core, Kinds: all}}, core, all},
		{"missing kind", kindMatcher{{Groups: core}}, core, all},
		{"custom Pod", kindMatcher{{Groups: []string{customGroup}, Kinds: []string{podKind}}}, []string{customGroup}, all},
		{"multiple groups", kindMatcher{{Groups: []string{appsv1.GroupName, ""}, Kinds: []string{podKind}}}, []string{"", appsv1.GroupName}, all},
		{"wildcard group", kindMatcher{{Groups: core, Kinds: []string{podKind}}, {Groups: all}}, nil, nil},
		{"missing group", kindMatcher{{Kinds: []string{podKind}}}, nil, nil},
		{"invalid group", kindMatcher{{Groups: []string{"invalid group"}}}, nil, nil},
		{"empty list", kindMatcher{}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries, err := tc.kinds.ToUnstructured()
			if err != nil {
				t.Fatal(err)
			}
			constraint := UnstructuredWithValue(entries, "spec", "match", kindsField)
			groups, resources := constraintResourceFilter(constraint)
			if !slices.Equal(groups, tc.groups) || !slices.Equal(resources, tc.resources) {
				t.Errorf("filter = %v/%v, want %v/%v", groups, resources, tc.groups, tc.resources)
			}
		})
	}
}

func TestInlineResourceRuleFallback(t *testing.T) {
	constraint := UnstructuredWithValue([]any{map[string]any{apiGroupsField: []any{""}, kindsField: []any{podKind}}}, "spec", "match", kindsField)
	for _, tc := range []struct {
		name   string
		change func(*v1beta1.MatchResources)
	}{
		{"default match policy", func(m *v1beta1.MatchResources) { m.MatchPolicy = nil }},
		{"equivalent", func(m *v1beta1.MatchResources) { m.MatchPolicy = ptr.To(v1beta1.Equivalent) }},
		{"custom groups", func(m *v1beta1.MatchResources) { m.ResourceRules[0].APIGroups = []string{appsv1.GroupName} }},
		{"custom resources", func(m *v1beta1.MatchResources) {
			m.ResourceRules[0].Resources = []string{string(corev1.ResourceServices)}
		}},
		{"all subresources", func(m *v1beta1.MatchResources) { m.ResourceRules[0].Resources = []string{"*/*"} }},
		{"multiple rules", func(m *v1beta1.MatchResources) { m.ResourceRules = append(m.ResourceRules, m.ResourceRules[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := buildDefaultMatchConstraints()
			match.MatchPolicy = ptr.To(v1beta1.Exact)
			tc.change(match)
			original := match.DeepCopy()
			specializeResourceRules(match, constraint)
			if !reflect.DeepEqual(original, match) {
				t.Errorf("unexpected change to custom rules: %#v", match)
			}
		})
	}
}

func TestInlineResourceRuleMatching(t *testing.T) {
	template := newInlineTestTemplate(&schema.Source{Validations: []schema.Validation{
		{Expression: "object.metadata.name != 'parity'", Message: "reserved name"},
		{Expression: "'team' in object.metadata.labels", Message: "missing label"},
	}})
	webhook := &webhookconfigcache.WebhookMatchingConfig{
		MatchPolicy: ptr.To(v1.Exact),
		Rules: []v1.RuleWithOperations{{
			Operations: []v1.OperationType{v1.Create, v1.Update},
			Rule: v1.Rule{
				APIGroups: []string{"*"}, APIVersions: []string{"v1"}, Scope: ptr.To(v1.NamespacedScope),
				Resources: []string{"pods/eviction", "*", "*/scale", "services/status"},
			},
		}},
	}
	original := webhook.Rules[0].DeepCopy()
	for _, tc := range []struct {
		kindGroup, kind, requestKind         string
		resourceGroup, resource, subresource string
		wantRule, wantKind                   bool
	}{
		{"", configMapKind, configMapKind, "", string(corev1.ResourceConfigMaps), "", true, true},
		{"", configMapKind, podKind, "", string(corev1.ResourcePods), "", false, false},
		{"", configMapKind, "Service", "", string(corev1.ResourceServices), "status", true, false},
		{"", configMapKind, configMapKind, "", string(corev1.ResourceConfigMaps), "status", false, true},
		{"policy", "Eviction", "Eviction", "", string(corev1.ResourcePods), "eviction", true, true},
		{"autoscaling", "Scale", "Scale", appsv1.GroupName, "statefulsets", "scale", true, true},
		{customGroup, "Person", "Person", customGroup, "people", "", true, true},
	} {
		t.Run(tc.kind+"/"+tc.resource+"/"+tc.subresource, func(t *testing.T) {
			kinds := []any{map[string]any{apiGroupsField: []any{tc.kindGroup}, kindsField: []any{tc.kind}}}
			constraint := newTestConstraint("deny", nil, nil, UnstructuredWithValue(kinds, "spec", "match", kindsField))
			policy, err := ConstraintToPolicyDefinitionWithWebhookConfig(template, constraint, webhook, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*original, webhook.Rules[0]) {
				t.Fatal("changed the cached webhook rule")
			}
			if len(policy.Spec.MatchConditions) != 1 || policy.Spec.MatchConditions[0].Name != MatchKindsV1Beta1().Name {
				t.Fatal("lost the CEL kind guard")
			}
			request := &admissionv1.AdmissionRequest{
				Operation: admissionv1.Update, Namespace: "ns",
				Resource:    metav1.GroupVersionResource{Group: tc.resourceGroup, Version: "v1", Resource: tc.resource},
				SubResource: tc.subresource,
				Kind:        metav1.GroupVersionKind{Group: tc.kindGroup, Version: "v1", Kind: tc.requestKind},
			}
			attr, err := NewWrapper(request)
			if err != nil {
				t.Fatal(err)
			}
			matched := false
			for _, rule := range policy.Spec.MatchConstraints.ResourceRules {
				if !slices.Equal(rule.Operations, original.Operations) || !slices.Equal(rule.APIVersions, original.APIVersions) || !reflect.DeepEqual(rule.Scope, original.Scope) {
					t.Fatalf("lost operation, version or scope in %#v", rule)
				}
				matcher := rules.Matcher{Rule: rule.RuleWithOperations, Attr: attr}
				matched = matched || matcher.Matches()
			}
			if matched != tc.wantRule {
				t.Errorf("native match = %v, want %v", matched, tc.wantRule)
			}
			checkSpecializedMatch(t, MatchKindsV1Beta1(), constraint, request, tc.wantKind, false)
			if tc.resource == string(corev1.ResourceConfigMaps) && tc.subresource == "" {
				if len(policy.Spec.Validations) != 2 || policy.Spec.Validations[0].Message != "reserved name" || policy.Spec.Validations[1].Message != "missing label" {
					t.Fatalf("lost grouped validations: %v", policy.Spec.Validations)
				}
				for _, validation := range policy.Spec.Validations {
					if evaluateInlinePolicyExpression(t, policy, validation.Expression, constraint) {
						t.Errorf("expected violation %q", validation.Message)
					}
				}
			}
		})
	}
}
