package webhook

import (
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const scopePodKind = "Pod"

func scopedWebhook(tb testing.TB, scoped bool) (*validationHandler, admission.Request) {
	tb.Helper()
	client, err := makeOpaClient()
	require.NoError(tb, err)
	_, err = client.AddTemplate(tb.Context(), validRegoTemplate())
	require.NoError(tb, err)
	c := validRegoTemplateConstraint()
	spec := map[string]any{
		"match":             map[string]any{"kinds": []any{map[string]any{"apiGroups": []any{""}, "kinds": []any{scopePodKind}}}},
		"enforcementAction": "deny",
	}
	if scoped {
		spec["enforcementAction"] = "scoped"
		spec["scopedEnforcementActions"] = []any{map[string]any{
			"action":            "deny",
			"enforcementPoints": []any{map[string]any{"name": util.AuditEnforcementPoint}, map[string]any{"name": util.VAPEnforcementPoint}},
		}}
	}
	c.Object["spec"] = spec
	_, err = client.AddConstraint(tb.Context(), c)
	require.NoError(tb, err)
	handler := &validationHandler{
		opa:             client,
		expansionSystem: expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
		webhookHandler: webhookHandler{
			injectedConfig:  &v1alpha1.Config{},
			processExcluder: process.New(),
			client:          &nsGetter{},
		},
	}
	return handler, admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Service"},
		Namespace: "test",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Service","metadata":{"name":"demo","namespace":"test"}}`)},
	}}
}

func TestWebhookScope(t *testing.T) {
	ctx := t.Context()
	h, req := scopedWebhook(t, false)
	h.client, h.reader = &errorNSGetter{}, &errorNSGetter{}
	// An unrelated kind must not need a namespace lookup.
	require.True(t, h.Handle(ctx, req).Allowed)
	h.injectedConfig.Spec.Validation.Traces = []v1alpha1.Trace{{Kind: v1alpha1.GVK{Version: "v1", Kind: "Service"}}}
	require.False(t, h.Handle(ctx, req).Allowed, "trace requires full review")
	h.injectedConfig.Spec.Validation.Traces = nil
	h.client = &nsGetter{}
	pod := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"test","name":"demo"}}`)}
	for _, edit := range []func(*admission.Request){
		func(r *admission.Request) { r.Kind.Kind = scopePodKind; r.Object = pod },
		func(r *admission.Request) { r.Object = pod },
		func(r *admission.Request) { r.Operation = admissionv1.Update; r.OldObject = pod },
		func(r *admission.Request) { r.Object.Raw = []byte("{") },
	} {
		r := req
		edit(&r)
		require.False(t, h.Handle(ctx, r).Allowed)
	}
	// The same constraint now applies to all kinds.
	_, err := h.opa.AddConstraint(ctx, validRegoTemplateConstraint())
	require.NoError(t, err)
	require.False(t, h.Handle(ctx, req).Allowed)
}

func TestWebhookScopedEnforcement(t *testing.T) {
	h, req := scopedWebhook(t, true)
	req.Kind.Kind = scopePodKind
	req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"test","name":"demo"}}`)
	h.client, h.reader = &errorNSGetter{}, &errorNSGetter{}
	require.True(t, h.Handle(t.Context(), req).Allowed)
	h.client = &nsGetter{}
	_, err := h.opa.AddConstraint(t.Context(), validRegoTemplateConstraint())
	require.NoError(t, err)
	require.False(t, h.Handle(t.Context(), req).Allowed, "unscoped enforcement must still run in the webhook")
}

func BenchmarkWebhookScope(b *testing.B) {
	for _, tc := range []struct {
		name     string
		scoped   bool
		matching bool
	}{
		{"unrelated", false, false},
		{"scoped", true, true},
		{"enforced", false, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			h, req := scopedWebhook(b, tc.scoped)
			if tc.matching {
				req.Kind.Kind = scopePodKind
				req.Object.Raw = []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"test","name":"demo"}}`)
			}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if h.Handle(ctx, req).Allowed != (tc.scoped || !tc.matching) {
					b.Fatal("unexpected admission decision")
				}
			}
		})
	}
}

func TestWebhookKindNames(t *testing.T) {
	h, _ := scopedWebhook(t, true)
	kinds := func() []string {
		return target.InspectKindScope(t.Context(), h.opa, util.WebhookEnforcementPoint).KindNames()
	}
	require.Equal(t, []string{}, kinds(), "VAP and audit scope leave no validation calls")
	h, _ = scopedWebhook(t, false)
	require.Equal(t, []string{scopePodKind}, kinds())
	c := validRegoTemplateConstraint()
	c.Object["spec"] = map[string]any{"enforcementAction": "deny"}
	_, err := h.opa.AddConstraint(t.Context(), c)
	require.NoError(t, err)
	require.Nil(t, kinds(), "one unrestricted policy requires broad routing")
}

// The default configuration must not need even a reader for webhook routing.
func TestRouteDisabledByDefault(t *testing.T) {
	t.Setenv("POD_NAME", "webhook")
	t.Setenv("POD_NAMESPACE", "system")
	t.Setenv(validationRoutingEnv, "")
	t.Setenv(mutationRoutingEnv, "")
	routes, err := SetupRouting(nil, nil, nil, nil, nil)
	require.NoError(t, err)
	require.Nil(t, routes.Validation)
	require.Nil(t, routes.Mutation)
	release, err := routes.Mutation.BeforeChange(t.Context())
	require.NoError(t, err)
	release()
}
