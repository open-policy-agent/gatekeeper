package k8scel

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	celSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// testReview implements the ARGetter interface for testing.
type testReview struct {
	request *admissionv1.AdmissionRequest
}

func (t *testReview) GetAdmissionRequest() *admissionv1.AdmissionRequest {
	return t.request
}

// TestMapToNamespace tests the conversion from map[string]interface{} to *corev1.Namespace.
func TestMapToNamespace(t *testing.T) {
	tests := []struct {
		name      string
		input     map[string]interface{}
		wantName  string
		wantLabel string
		wantErr   bool
	}{
		{
			name:    "nil input (cluster-scoped resource)",
			input:   nil,
			wantErr: false,
		},
		{
			name: "valid namespace with labels",
			input: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Namespace",
				"metadata": map[string]interface{}{
					"name": "test-namespace",
					"labels": map[string]interface{}{
						"environment": "production",
					},
				},
			},
			wantName:  "test-namespace",
			wantLabel: "production",
			wantErr:   false,
		},
		{
			name: "namespace without labels",
			input: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Namespace",
				"metadata": map[string]interface{}{
					"name": "simple-namespace",
				},
			},
			wantName: "simple-namespace",
			wantErr:  false,
		},
		{
			name: "invalid input causes marshal error",
			input: map[string]interface{}{
				"metadata": map[string]interface{}{
					// channels cannot be marshaled to JSON
					"invalid": make(chan int),
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns, err := mapToNamespace(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("mapToNamespace() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			// If we expected an error, we're done checking
			if tt.wantErr {
				return
			}
			if tt.input == nil {
				if ns != nil {
					t.Errorf("mapToNamespace(nil) = %v, want nil", ns)
				}
				return
			}
			if ns == nil {
				t.Errorf("mapToNamespace() returned nil for non-nil input")
				return
			}
			if ns.Name != tt.wantName {
				t.Errorf("mapToNamespace().Name = %v, want %v", ns.Name, tt.wantName)
			}
			if tt.wantLabel != "" {
				if ns.Labels["environment"] != tt.wantLabel {
					t.Errorf("mapToNamespace().Labels[environment] = %v, want %v", ns.Labels["environment"], tt.wantLabel)
				}
			}
		})
	}
}

// TestDriverQueryWithNamespace tests that the CEL driver correctly handles namespace
// passed via ReviewCfg.Namespace for namespaceObject access in CEL expressions.
// Note: This is a basic test that verifies the namespace conversion and passing works.
// Full CEL namespaceObject integration is tested through E2E tests with real VAP.
func TestDriverQueryWithNamespace(t *testing.T) {
	// This test verifies that:
	// 1. mapToNamespace correctly converts namespace map to *corev1.Namespace
	// 2. The namespace is passed to the Query function without errors
	// Full CEL namespaceObject expression testing requires the full Kubernetes
	// CEL validation stack which is better tested via E2E tests.

	ctx := context.Background()

	driver, err := New()
	if err != nil {
		t.Fatalf("Failed to create driver: %v", err)
	}

	// Create a simple constraint template
	ct := makeSimpleTemplate()
	if err := driver.AddTemplate(ctx, ct); err != nil {
		t.Fatalf("Failed to add template: %v", err)
	}

	// Create a constraint
	constraint := makeSimpleConstraint("test-constraint")

	// Create a test pod
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "test-namespace",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "test", Image: "test:latest"},
			},
		},
	}

	podRaw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		t.Fatalf("Failed to convert pod: %v", err)
	}

	// Create admission request
	req := &testReview{
		request: &admissionv1.AdmissionRequest{
			Kind: metav1.GroupVersionKind{
				Group:   "",
				Version: "v1",
				Kind:    "Pod",
			},
			Resource: metav1.GroupVersionResource{
				Group:    "",
				Version:  "v1",
				Resource: "pods",
			},
			Name:      "test-pod",
			Namespace: "test-namespace",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: mustMarshal(t, podRaw)},
		},
	}

	tests := []struct {
		name      string
		namespace map[string]interface{}
	}{
		{
			name:      "cluster-scoped resource (no namespace)",
			namespace: nil,
		},
		{
			name: "namespaced resource with namespace labels",
			namespace: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "Namespace",
				"metadata": map[string]interface{}{
					"name": "test-namespace",
					"labels": map[string]interface{}{
						"environment": "production",
					},
				},
			},
		},
		{
			name: "invalid namespace data (should log error but not fail)",
			namespace: map[string]interface{}{
				"metadata": map[string]interface{}{
					"invalid": make(chan int),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var opts []reviews.ReviewOpt
			if tt.namespace != nil {
				opts = append(opts, reviews.Namespace(tt.namespace))
			}

			// Verify Query doesn't error when namespace is passed
			_, err := driver.Query(ctx, "SimpleCheck", []*unstructured.Unstructured{constraint}, req, opts...)
			if err != nil {
				t.Fatalf("Query failed: %v", err)
			}
		})
	}
}

func templateWithSource(t *testing.T, source *celSchema.Source) *templates.ConstraintTemplate {
	t.Helper()
	value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(source)
	if err != nil {
		t.Fatal(err)
	}
	ct := makeSimpleTemplate()
	ct.Spec.Targets[0].Code[0].Source.Value = value
	return ct
}

func TestDriverIsQueryCacheable(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ct := makeSimpleTemplate()
	kind := ct.Spec.CRD.Spec.Names.Kind
	if d.IsQueryCacheable(target.Name, kind) {
		t.Error("missing validator must not be cacheable")
	}
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if !d.IsQueryCacheable(target.Name, kind) {
		t.Error("Fail should allow caching a pass")
	}
	stats, err := New(GatherStats())
	if err != nil {
		t.Fatal(err)
	}
	if err := stats.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if stats.IsQueryCacheable(target.Name, kind) {
		t.Error("statistics require fresh evaluation")
	}
	ignore := "Ignore"
	ct = templateWithSource(t, &celSchema.Source{
		FailurePolicy: &ignore,
		Validations:   []celSchema.Validation{{Expression: "true"}},
	})
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if d.IsQueryCacheable(target.Name, kind) {
		t.Error("updating the template to Ignore must disable caching")
	}
}

func TestDriverSkipsCacheForComprehensions(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	// The first key of a Go map can change even if the object is unchanged.
	const firstKey = "object.metadata.labels.map(k, k)[0]"
	const check = firstKey + " == 'a'"
	fail := "Fail"
	for name, source := range map[string]*celSchema.Source{
		"validation": {Validations: []celSchema.Validation{{Expression: check}}},
		"nested":     {Validations: []celSchema.Validation{{Expression: "object.spec.items.all(object, object.keys.all(k, true))"}}},
		"indirect":   {Validations: []celSchema.Validation{{Expression: "object.spec['items'].all(k, true)"}}},
		"variable": {
			Variables:   []celSchema.Variable{{Name: "key", Expression: firstKey}},
			Validations: []celSchema.Validation{{Expression: "variables.key == 'a'"}},
		},
		"match": {
			MatchConditions: []celSchema.MatchCondition{{Name: "first-key", Expression: check}},
			Validations:     []celSchema.Validation{{Expression: "object == null"}},
		},
		"message": {Validations: []celSchema.Validation{{Expression: "object != null", MessageExpression: firstKey}}},
	} {
		t.Run(name, func(t *testing.T) {
			source.FailurePolicy = &fail
			ct := templateWithSource(t, source)
			if err := d.AddTemplate(t.Context(), ct); err != nil {
				t.Fatal(err)
			}
			if d.IsQueryCacheable(target.Name, ct.Spec.CRD.Spec.Names.Kind) {
				t.Error("a pass that depends on map iteration must not be cached")
			}
		})
	}
}

func TestDriverChecksAuditListType(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	fail := "Fail"
	ct := templateWithSource(t, &celSchema.Source{
		FailurePolicy: &fail,
		Validations:   []celSchema.Validation{{Expression: "object.spec.items.all(i, true)"}},
	})
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if !d.IsQueryCacheable(target.Name, ct.Spec.CRD.Spec.Names.Kind) {
		t.Fatal("expected a list check at review time")
	}
	h := &target.K8sValidationTarget{}
	for _, tc := range []struct {
		name      string
		items     any
		cacheable bool
	}{
		{"map", map[string]any{"key": "value"}, false},
		{"list", []any{"value"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Pod", "spec": map[string]any{"items": tc.items},
			}}
			audit := target.NewAuditReview(obj, nil, nil, types.SourceTypeOriginal)
			handled, review, err := h.HandleReview(audit)
			if err != nil || !handled {
				t.Fatalf("HandleReview() returned handled=%t err=%v", handled, err)
			}
			resp, err := d.Query(t.Context(), target.Name, []*unstructured.Unstructured{makeSimpleConstraint("check")}, review)
			if err != nil || len(resp.Results) != 0 {
				t.Fatalf("expected pass, got response=%v err=%v", resp, err)
			}
			if audit.Cacheable() != tc.cacheable {
				t.Errorf("got cacheable=%v, want %v", audit.Cacheable(), tc.cacheable)
			}
		})
	}
}

func TestDriverAuditReview(t *testing.T) {
	driver, err := New()
	if err != nil {
		t.Fatal(err)
	}
	h := &target.K8sValidationTarget{}
	pod := &unstructured.Unstructured{}
	raw := makeSimplePodReview(t).request.Object.Raw
	if err := pod.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pod.GetNamespace(), Labels: map[string]string{"env": "prod"}}}
	nsMap, err := util.NamespaceToMap(ns)
	if err != nil {
		t.Fatal(err)
	}
	constraints := []*unstructured.Unstructured{makeSimpleConstraint("check")}
	static := celSchema.Validation{Expression: "false", Message: "static"}
	ct := templateWithSource(t, &celSchema.Source{
		MatchConditions: []celSchema.MatchCondition{
			{Name: "has-object", Expression: "object != null"},
		},
		Validations: []celSchema.Validation{
			static,
			{
				Expression:        static.Expression,
				MessageExpression: "object.metadata.name + ':' + (namespaceObject == null ? 'none' : namespaceObject.metadata.labels.env)",
			},
		},
	})
	if err := driver.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	audit := target.NewAuditReview(pod, raw, ns, types.SourceTypeOriginal)
	webhook := target.AugmentedReview{AdmissionRequest: makeSimplePodReview(t).request, Namespace: ns, IsAdmission: true}
	withNS := []reviews.ReviewOpt{reviews.Namespace(nsMap)}
	wantWithNS := []string{static.Message, "test-pod:prod"}
	for _, tc := range []struct {
		name  string
		input any
		opts  []reviews.ReviewOpt
		want  []string
	}{
		{"admission", webhook, withNS, wantWithNS},
		{"admission without namespace option", webhook, nil, []string{static.Message, "test-pod:none"}},
		{"audit", audit, withNS, wantWithNS},
		{"no namespace option", audit, nil, []string{static.Message, "test-pod:none"}},
		{"generated", target.NewAuditReview(pod, nil, ns, types.SourceTypeGenerated), withNS, wantWithNS},
		{"namespace from option", target.NewAuditReview(pod, raw, nil, types.SourceTypeOriginal), withNS, wantWithNS},
		{"delete", target.AugmentedUnstructured{Object: *pod, Namespace: ns, Operation: admissionv1.Delete}, withNS, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handled, review, err := h.HandleReview(tc.input)
			if err != nil || !handled {
				t.Fatalf("HandleReview() returned handled=%t err=%v", handled, err)
			}
			response, err := driver.Query(t.Context(), target.Name, constraints, review, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			var messages []string
			for _, result := range response.Results {
				messages = append(messages, result.Msg)
			}
			if !slices.Equal(messages, tc.want) {
				t.Errorf("got messages %q, want %q", messages, tc.want)
			}
		})
	}
}

func TestDriverAdmissionUsesMatchedObjects(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ct := templateWithSource(t, &celSchema.Source{Validations: []celSchema.Validation{{
		Expression: "oldObject.metadata.name == 'old' && (request.operation == 'DELETE' ? object == null : object.metadata.name == 'test-pod')",
		Message:    "incorrect admission inputs",
	}}})
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	h := &target.K8sValidationTarget{}
	c := makeSimpleConstraint("check")
	if err := unstructured.SetNestedMap(c.Object, map[string]any{}, "spec", "match"); err != nil {
		t.Fatal(err)
	}
	m, err := h.ToMatcher(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []admissionv1.Operation{admissionv1.Update, admissionv1.Delete} {
		t.Run(string(operation), func(t *testing.T) {
			req := makeSimplePodReview(t).request
			req.Operation = operation
			req.OldObject.Raw = []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"old"}}`)
			_, review, err := h.HandleReview(target.AugmentedReview{AdmissionRequest: req, IsAdmission: true})
			if err != nil {
				t.Fatal(err)
			}
			if matched, err := m.Match(review); err != nil || !matched {
				t.Fatalf("match = %v, error = %v", matched, err)
			}
			// Re-decoding either field after matching would now fail.
			getter, ok := review.(ARGetter)
			if !ok {
				t.Fatalf("unexpected review type %T", review)
			}
			ar := getter.GetAdmissionRequest()
			ar.Object.Raw, ar.OldObject.Raw = []byte("{"), []byte("{")
			resp, err := d.Query(t.Context(), target.Name, []*unstructured.Unstructured{c}, review)
			if err != nil || len(resp.Results) != 0 {
				t.Fatalf("review = %v, error = %v", resp, err)
			}
			if ar.Object.Raw == nil {
				t.Error("CEL changed the request visible to other drivers")
			}
		})
	}
}

func TestDriverStaticMessageWithoutMatchConditions(t *testing.T) {
	driver, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ct := templateWithSource(t, &celSchema.Source{
		Validations: []celSchema.Validation{{Expression: "false", Message: "denied"}},
	})
	if err := driver.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	response, err := driver.Query(t.Context(), target.Name, []*unstructured.Unstructured{makeSimpleConstraint("check")}, makeSimplePodReview(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Results) != 1 || response.Results[0].Msg != "denied" {
		t.Fatalf("expected one denial with a static message, got %v", response.Results)
	}
}

func BenchmarkDriverQueryNamespaceConversion(b *testing.B) {
	ctx := context.Background()

	driver, err := New()
	if err != nil {
		b.Fatalf("Failed to create driver: %v", err)
	}
	if err := driver.AddTemplate(ctx, makeSimpleTemplate()); err != nil {
		b.Fatalf("Failed to add template: %v", err)
	}

	req := makeSimplePodReview(b)
	namespace := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]interface{}{
			"name": "test-namespace",
			"labels": map[string]interface{}{
				"environment": "production",
			},
		},
	}

	pod := &unstructured.Unstructured{}
	if err := pod.UnmarshalJSON(req.request.Object.Raw); err != nil {
		b.Fatal(err)
	}
	ns, err := mapToNamespace(namespace)
	if err != nil {
		b.Fatal(err)
	}
	h := &target.K8sValidationTarget{}
	_, audit, err := h.HandleReview(target.NewAuditReview(pod, req.request.Object.Raw, ns, types.SourceTypeOriginal))
	if err != nil {
		b.Fatal(err)
	}
	_, webhook, err := h.HandleReview(target.AugmentedReview{AdmissionRequest: req.request, Namespace: ns, IsAdmission: true})
	if err != nil {
		b.Fatal(err)
	}
	for _, constraintCount := range []int{1, 10, 100, 1000} {
		constraints := make([]*unstructured.Unstructured, constraintCount)
		for i := 0; i < constraintCount; i++ {
			constraints[i] = makeSimpleConstraint("test-constraint-" + strconv.Itoa(i))
		}

		b.Run("namespace-present/constraints-"+strconv.Itoa(constraintCount), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := driver.Query(ctx, "SimpleCheck", constraints, req, reviews.Namespace(namespace)); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("admission-namespace-present/constraints-"+strconv.Itoa(constraintCount), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := driver.Query(ctx, "SimpleCheck", constraints, webhook, reviews.Namespace(namespace)); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("audit-namespace-present/constraints-"+strconv.Itoa(constraintCount), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := driver.Query(ctx, "SimpleCheck", constraints, audit, reviews.Namespace(namespace)); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run("namespace-absent/constraints-"+strconv.Itoa(constraintCount), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := driver.Query(ctx, "SimpleCheck", constraints, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func makeSimplePodReview(tb testing.TB) *testReview {
	tb.Helper()
	pod := &corev1.Pod{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Pod",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "test-namespace",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "test", Image: "test:latest"}},
		},
	}

	podRaw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		tb.Fatalf("Failed to convert pod: %v", err)
	}

	return &testReview{
		request: &admissionv1.AdmissionRequest{
			Kind: metav1.GroupVersionKind{
				Group:   "",
				Version: "v1",
				Kind:    "Pod",
			},
			Resource: metav1.GroupVersionResource{
				Group:    "",
				Version:  "v1",
				Resource: "pods",
			},
			Name:      "test-pod",
			Namespace: "test-namespace",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: mustMarshal(tb, podRaw)},
		},
	}
}

// makeSimpleTemplate creates a simple CEL constraint template for testing.
func makeSimpleTemplate() *templates.ConstraintTemplate {
	ct := &templates.ConstraintTemplate{}
	ct.SetName("simplecheck")
	ct.Spec.CRD.Spec.Names.Kind = "SimpleCheck"

	ct.Spec.Targets = []templates.Target{{
		Target: "admission.k8s.gatekeeper.sh",
		Code: []templates.Code{{
			Engine: celSchema.Name,
			Source: &templates.Anything{
				Value: map[string]interface{}{
					"validations": []interface{}{
						map[string]interface{}{
							// Simple validation that always passes
							"expression": "true",
							"message":    "always passes",
						},
					},
					"failurePolicy": "Fail",
				},
			},
		}},
	}}

	return ct
}

// makeSimpleConstraint creates a constraint for the simple check template.
func makeSimpleConstraint(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "constraints.gatekeeper.sh/v1beta1",
			"kind":       "SimpleCheck",
			"metadata": map[string]interface{}{
				"name": name,
			},
			"spec": map[string]interface{}{
				"enforcementAction": "deny",
			},
		},
	}
}

func mustMarshal(t testing.TB, obj interface{}) []byte {
	t.Helper()
	jsonData, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("Failed to marshal to JSON: %v", err)
	}
	return jsonData
}
