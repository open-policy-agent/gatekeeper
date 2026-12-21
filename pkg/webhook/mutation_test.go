package webhook

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	configv1alpha1 "github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	mutationsunversioned "github.com/open-policy-agent/gatekeeper/v3/apis/mutations/unversioned"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/match"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assign"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assignmeta"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func makeValue(v interface{}) mutationsunversioned.AssignField {
	return mutationsunversioned.AssignField{Value: &types.Anything{Value: v}}
}

func TestWebhookAssign(t *testing.T) {
	sys := mutation.NewSystem(mutation.SystemOpts{})

	v := &mutationsunversioned.Assign{
		ObjectMeta: metav1.ObjectMeta{Name: "AddFoo"},
		Spec: mutationsunversioned.AssignSpec{
			ApplyTo:  []match.MutationApplyTo{{ApplyTo: match.ApplyTo{Groups: []string{""}, Versions: []string{"v1"}, Kinds: []string{"Pod"}}}},
			Location: "spec.value",
			Parameters: mutationsunversioned.Parameters{
				Assign: makeValue("foo"),
			},
		},
	}
	if err := assign.IsValidAssign(v); err != nil {
		t.Fatal(err)
	}

	m, err := mutators.MutatorForAssign(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := sys.Upsert(m); err != nil {
		t.Fatal(err)
	}

	h := &mutationHandler{
		webhookHandler: webhookHandler{
			injectedConfig: &configv1alpha1.Config{
				Spec: configv1alpha1.ConfigSpec{
					Validation: configv1alpha1.Validation{
						Traces: []configv1alpha1.Trace{},
					},
				},
			},
			client:          &nsGetter{},
			reader:          &nsGetter{},
			processExcluder: process.New(),
		},
		mutationSystem: sys,
		deserializer:   codecs.UniversalDeserializer(),
		log:            log,
	}

	raw := []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": "ns1"}}`)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Kind: metav1.GroupVersionKind{
				Group:   "",
				Version: "v1",
				Kind:    "Pod",
			},
			Object:    runtime.RawExtension{Raw: raw},
			Namespace: "ns1",
			Operation: admissionv1.Create,
		},
	}

	resp := h.Handle(context.Background(), req)

	expectedVal := []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": "ns1"}, "spec": {"value": "foo"}}`)
	expected := admission.PatchResponseFromRaw(raw, expectedVal)

	if !reflect.DeepEqual(resp, expected) {
		t.Errorf("unexpected response: %+v\n\nexpected: %+v", resp, expected)
	}
}

func TestWebhookAssignMetadata(t *testing.T) {
	sys := mutation.NewSystem(mutation.SystemOpts{})

	v := &mutationsunversioned.AssignMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: "AddFoo"},
		Spec: mutationsunversioned.AssignMetadataSpec{
			Location: "metadata.labels.foo",
			Parameters: mutationsunversioned.MetadataParameters{
				Assign: makeValue("bar"),
			},
		},
	}
	if err := assignmeta.IsValidAssignMetadata(v); err != nil {
		t.Fatal(err)
	}

	m, err := mutators.MutatorForAssignMetadata(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := sys.Upsert(m); err != nil {
		t.Fatal(err)
	}

	h := &mutationHandler{
		webhookHandler: webhookHandler{
			injectedConfig: &configv1alpha1.Config{
				Spec: configv1alpha1.ConfigSpec{
					Validation: configv1alpha1.Validation{
						Traces: []configv1alpha1.Trace{},
					},
				},
			},
			client:          &nsGetter{},
			reader:          &nsGetter{},
			processExcluder: process.New(),
		},
		mutationSystem: sys,
		deserializer:   codecs.UniversalDeserializer(),
		log:            log,
	}

	raw := []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": "ns1"}}`)

	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Kind: metav1.GroupVersionKind{
				Group:   "",
				Version: "v1",
				Kind:    "Pod",
			},
			Object:    runtime.RawExtension{Raw: raw},
			Namespace: "ns1",
			Operation: admissionv1.Create,
		},
	}

	resp := h.Handle(context.Background(), req)

	expectedVal := []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd", "namespace": "ns1", "labels": {"foo":"bar"}}}`)
	expected := admission.PatchResponseFromRaw(raw, expectedVal)

	if !reflect.DeepEqual(resp, expected) {
		t.Errorf("unexpected response: %+v\n\nexpected: %+v", resp, expected)
	}
}

func TestAppendMutationWebhookIfEnabled(t *testing.T) {
	tests := []struct {
		name               string
		mwhName            string
		additionalMwhNames string
		input              []rotator.WebhookInfo
		expectedWebhooks   []rotator.WebhookInfo
	}{
		{
			name:               "adding to empty list",
			mwhName:            "test-mutation-webhook",
			additionalMwhNames: "additional-mutation-webhook-1,additional-mutation-webhook-2",
			input:              []rotator.WebhookInfo{},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "test-mutation-webhook", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-1", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-2", Type: rotator.Mutating},
			},
		},
		{
			name:               "adding only one webhook",
			mwhName:            "test-mutation-webhook",
			additionalMwhNames: "",
			input:              []rotator.WebhookInfo{},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "test-mutation-webhook", Type: rotator.Mutating},
			},
		},
		{
			name:               "adding to existing webhooks",
			mwhName:            "test-mutation-webhook",
			additionalMwhNames: "additional-mutation-webhook-1,additional-mutation-webhook-2",
			input: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
			},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
				{Name: "test-mutation-webhook", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-1", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-2", Type: rotator.Mutating},
			},
		},
		{
			name:               "deduplicate mwhName and additionalMwhNames",
			mwhName:            "test-mutation-webhook",
			additionalMwhNames: "test-mutation-webhook,additional-mutation-webhook-1,additional-mutation-webhook-2",
			input: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
			},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
				{Name: "test-mutation-webhook", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-1", Type: rotator.Mutating},
				{Name: "additional-mutation-webhook-2", Type: rotator.Mutating},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			MwhName = &tt.mwhName
			AdditionalMwhNamesToRotateCerts = &tt.additionalMwhNames
			actualWebhooks := AppendMutationWebhookIfEnabled(tt.input)
			require.Equal(t, tt.expectedWebhooks, actualWebhooks)
		})
	}
}

func TestMutationCandidatesUseObjectKind(t *testing.T) {
	sys := mutation.NewSystem(mutation.SystemOpts{})
	h := &mutationHandler{
		mutationSystem: sys,
		webhookHandler: webhookHandler{
			client: &errorNSGetter{}, reader: &errorNSGetter{}, processExcluder: process.New(),
		},
	}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Service"},
		Namespace: "test", Operation: admissionv1.Create,
		Object: runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"demo"}}`)},
	}}
	ctx := t.Context()
	require.True(t, h.Handle(ctx, req).Allowed)
	add := &mutationsunversioned.AssignMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: "label"},
		Spec: mutationsunversioned.AssignMetadataSpec{
			Match:      match.Match{Kinds: []match.Kinds{{Kinds: []string{"Pod"}, APIGroups: []string{""}}}},
			Location:   "metadata.labels.foo",
			Parameters: mutationsunversioned.MetadataParameters{Assign: makeValue("bar")},
		},
	}
	m, err := mutators.MutatorForAssignMetadata(add)
	require.NoError(t, err)
	require.NoError(t, sys.Upsert(m))
	require.True(t, h.Handle(ctx, req).Allowed, "no namespace lookup for unrelated kinds")
	// An inconsistent request header cannot suppress mutations of the actual object.
	req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"demo"}}`)
	require.False(t, h.Handle(ctx, req).Allowed, "namespace lookup errors must still propagate for candidates")
	h.client = &nsGetter{}
	require.NotEmpty(t, h.Handle(ctx, req).Patches)
	add.Spec.Match.Kinds[0].Kinds = []string{"*"}
	m, err = mutators.MutatorForAssignMetadata(add)
	require.NoError(t, err)
	require.NoError(t, sys.Upsert(m))
	req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"demo"}}`)
	require.NotEmpty(t, h.Handle(ctx, req).Patches)
	require.NoError(t, sys.Remove(m.ID()))
	require.Empty(t, h.Handle(ctx, req).Patches)
}

func metadataWebhook(tb testing.TB, locations ...string) *mutationHandler {
	tb.Helper()
	sys := mutation.NewSystem(mutation.SystemOpts{})
	for i, location := range locations {
		m, err := mutators.MutatorForAssignMetadata(&mutationsunversioned.AssignMetadata{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("add-%d", i)},
			Spec: mutationsunversioned.AssignMetadataSpec{
				Location:   location,
				Parameters: mutationsunversioned.MetadataParameters{Assign: makeValue("bar")},
			},
		})
		require.NoError(tb, err)
		require.NoError(tb, sys.Upsert(m))
	}
	return &mutationHandler{
		webhookHandler: webhookHandler{client: &nsGetter{}, processExcluder: process.New()},
		mutationSystem: sys,
	}
}

func metadataRequest(raw string) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Object:    runtime.RawExtension{Raw: []byte(raw)},
		Namespace: "ns1", Operation: admissionv1.Create,
	}}
}

func BenchmarkMutationMetadata(b *testing.B) {
	h := metadataWebhook(b, "metadata.labels.foo")
	const container = `{"name":"app","image":"example.com/app","resources":{"requests":{"cpu":"10m","memory":"16Mi"}},"securityContext":{"privileged":false}}`
	for _, size := range []int{1, 32} {
		b.Run(fmt.Sprintf("containers-%d", size), func(b *testing.B) {
			req := metadataRequest(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"test","namespace":"ns1","labels":{"app":"test"}},"spec":{"containers":[` + strings.Repeat(container+",", size-1) + container + `]}}`)
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				resp := h.Handle(ctx, req)
				if !resp.Allowed || len(resp.Patches) != 1 || resp.Patches[0].Path != "/metadata/labels/foo" {
					b.Fatal(resp)
				}
			}
		})
	}
}

func TestMetadataPatchParity(t *testing.T) {
	h := metadataWebhook(t, "metadata.labels.foo", "metadata.labels.other", `metadata.annotations."example.com/a~b"`)
	for _, tc := range []struct {
		name   string
		before string
		after  string
	}{
		{"no metadata", `{}`, `{"metadata":{"labels":{"foo":"bar","other":"bar"},"annotations":{"example.com/a~b":"bar"}}}`},
		{"absent parents", `{"metadata":{"name":"demo"}}`, `{"metadata":{"name":"demo","labels":{"foo":"bar","other":"bar"},"annotations":{"example.com/a~b":"bar"}}}`},
		{"existing parents", `{"metadata":{"namespace":"ns1","labels":{"foo":"mine"},"annotations":{"keep":"value"}}}`, `{"metadata":{"namespace":"ns1","labels":{"foo":"mine","other":"bar"},"annotations":{"keep":"value","example.com/a~b":"bar"}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := func(s string) string {
				if s == "{}" {
					return `{"apiVersion":"v1","kind":"Pod"}`
				}
				return `{"apiVersion":"v1","kind":"Pod",` + s[1:]
			}
			req := metadataRequest(pod(tc.before))
			resp := h.Handle(t.Context(), req)
			want := admission.PatchResponseFromRaw(req.Object.Raw, []byte(pod(tc.after)))
			require.True(t, resp.Allowed)
			require.Equal(t, want.PatchType, resp.PatchType)
			require.ElementsMatch(t, want.Patches, resp.Patches)
			again := h.Handle(t.Context(), metadataRequest(pod(tc.after)))
			require.True(t, again.Allowed)
			require.Empty(t, again.Patches)
		})
	}
	require.False(t, h.Handle(t.Context(), metadataRequest(`{"kind":"Pod","apiVersion":"v1","metadata":{"labels":"not a map"}}`)).Allowed)
}

func TestMetadataPatchConvergence(t *testing.T) {
	h := metadataWebhook(t, "metadata.labels.foo")
	// This rule sorts before the one that enables it.
	m, err := mutators.MutatorForAssignMetadata(&mutationsunversioned.AssignMetadata{
		ObjectMeta: metav1.ObjectMeta{Name: "a-first"},
		Spec: mutationsunversioned.AssignMetadataSpec{
			Match:      match.Match{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}}},
			Location:   "metadata.annotations.extra",
			Parameters: mutationsunversioned.MetadataParameters{Assign: makeValue("seen")},
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.mutationSystem.Upsert(m))
	req := metadataRequest(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"demo"}}`)
	check := func(want string) {
		t.Helper()
		resp := h.Handle(t.Context(), req)
		require.True(t, resp.Allowed)
		require.ElementsMatch(t, admission.PatchResponseFromRaw(req.Object.Raw, []byte(want)).Patches, resp.Patches)
	}
	check(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"demo","labels":{"foo":"bar"},"annotations":{"extra":"seen"}}}`)
	a, err := mutators.MutatorForAssign(&mutationsunversioned.Assign{
		ObjectMeta: metav1.ObjectMeta{Name: "spec"},
		Spec: mutationsunversioned.AssignSpec{
			ApplyTo:    []match.MutationApplyTo{{ApplyTo: match.ApplyTo{Groups: []string{""}, Versions: []string{"v1"}, Kinds: []string{"Pod"}}}},
			Location:   "spec.value",
			Parameters: mutationsunversioned.Parameters{Assign: makeValue("set")},
		},
	})
	require.NoError(t, err)
	require.NoError(t, h.mutationSystem.Upsert(a))
	check(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"demo","labels":{"foo":"bar"},"annotations":{"extra":"seen"}},"spec":{"value":"set"}}`)
}
