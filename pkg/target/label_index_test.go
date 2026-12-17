package target_test

import (
	"fmt"
	"slices"
	"testing"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/frameworks/constraint/pkg/handler"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestLabelIndexMatchesFullScan(t *testing.T) {
	ctx := t.Context()
	newClient := func(h handler.TargetHandler) *constraintclient.Client {
		d, err := rego.New()
		require.NoError(t, err)
		c, err := constraintclient.NewClient(constraintclient.Driver(d), constraintclient.Targets(h),
			constraintclient.EnforcementPoints(util.WebhookEnforcementPoint, util.AuditEnforcementPoint))
		require.NoError(t, err)
		_, err = c.AddTemplate(ctx, fakes.DenyAllRegoTemplate())
		require.NoError(t, err)
		return c
	}
	indexed := newClient(&target.K8sValidationTarget{})
	scan := newClient(scanTarget{&target.K8sValidationTarget{}})
	add := func(name string, criteria map[string]any) *unstructured.Unstructured {
		t.Helper()
		u := fakes.DenyAllConstraint()
		u.SetName(name)
		require.NoError(t, unstructured.SetNestedMap(u.Object, criteria, "spec", "match"))
		for _, c := range []*constraintclient.Client{indexed, scan} {
			_, err := c.AddConstraint(ctx, u.DeepCopy())
			require.NoError(t, err)
		}
		return u
	}
	byTeam := func(team string) map[string]any {
		return map[string]any{"labelSelector": map[string]any{"matchLabels": map[string]any{"team": team}}}
	}
	// Both groups exceed the namespace cache threshold. They share a kind,
	// namespace and namespace labels, but must never share a cache entry.
	for _, team := range []string{"red", "blue"} {
		for i := range 66 {
			m := byTeam(team)
			m["kinds"] = []any{map[string]any{"apiGroups": []any{""}, "kinds": []any{"Pod"}}}
			m["namespaces"] = []any{fmt.Sprintf("ns-%d-*", i)}
			add(fmt.Sprintf("%s-%d", team, i), m)
		}
	}
	add("empty", byTeam(""))
	add("multi", map[string]any{"namespaces": []any{"ns-0-dev", "ns-1-dev"}, "labelSelector": map[string]any{"matchLabels": map[string]any{"app": "web", "team": "red"}}})
	for _, tc := range []struct {
		name, op string
		values   []any
	}{
		{"single", "In", []any{"red"}}, {"many", "In", []any{"red", "blue"}}, {"not", "NotIn", []any{"blue"}}, {"missing", "DoesNotExist", nil}, {"present", "Exists", nil},
	} {
		e := map[string]any{"key": "team", "operator": tc.op}
		if tc.values != nil {
			e["values"] = tc.values
		}
		add(tc.name, map[string]any{"labelSelector": map[string]any{"matchExpressions": []any{e}}})
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-0-dev"}}
	raw := func(labels string) runtime.RawExtension {
		return runtime.RawExtension{Raw: []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"p","namespace":"ns-0-dev","labels":%s}}`, labels))}
	}
	red, blue := raw(`{"team":"red","app":"web"}`), raw(`{"team":"blue"}`)
	results := func(c *constraintclient.Client, obj any, ep string) []string {
		t.Helper()
		r, err := c.Review(ctx, obj, reviews.EnforcementPoint(ep))
		require.NoError(t, err)
		var names []string
		for _, result := range r.Results() {
			names = append(names, result.Constraint.GetName()+":"+result.Msg)
		}
		slices.Sort(names)
		return names
	}
	check := func(obj any, ep string) []string {
		t.Helper()
		want := results(scan, obj, ep)
		require.Equal(t, want, results(indexed, obj, ep))
		return want
	}
	req := &target.AugmentedReview{IsAdmission: true, Namespace: ns, AdmissionRequest: &admissionv1.AdmissionRequest{
		Kind: metav1.GroupVersionKind{Kind: "Pod", Version: "v1"}, Operation: admissionv1.Create, Namespace: ns.Name,
	}}
	create := func(obj runtime.RawExtension) []string {
		t.Helper()
		req.AdmissionRequest.Object = obj
		return check(req, util.WebhookEnforcementPoint)
	}
	for _, obj := range []runtime.RawExtension{red, blue, red, raw(`{}`), raw(`{"team":""}`), raw(`{"team":null}`), raw(`{"team":123}`), raw(`{"team":"red","other":123}`)} {
		create(obj)
		u := &unstructured.Unstructured{}
		require.NoError(t, u.UnmarshalJSON(obj.Raw))
		check(target.NewAuditReview(u, obj.Raw, ns, types.SourceTypeOriginal), util.AuditEnforcementPoint)
	}
	req.AdmissionRequest.Operation = admissionv1.Update
	req.AdmissionRequest.OldObject = red
	for _, obj := range []runtime.RawExtension{red, blue, raw(`{}`), raw(`{"team":"red"}`)} {
		req.AdmissionRequest.Object = obj
		check(req, util.WebhookEnforcementPoint)
	}
	req.AdmissionRequest.Operation = admissionv1.Delete
	req.AdmissionRequest.Object = runtime.RawExtension{}
	check(req, util.WebhookEnforcementPoint)
	req.AdmissionRequest.Operation = admissionv1.Create
	req.AdmissionRequest.OldObject = runtime.RawExtension{}
	before := create(red)
	add("changing", byTeam("red"))
	require.Len(t, create(red), len(before)+1)
	u := add("changing", byTeam("blue"))
	require.Equal(t, before, create(red))
	withBlue := create(blue)
	for _, c := range []*constraintclient.Client{indexed, scan} {
		_, err := c.RemoveConstraint(ctx, u.DeepCopy())
		require.NoError(t, err)
	}
	require.Len(t, create(blue), len(withBlue)-1)
	req.Namespace = nil
	create(red)
	create(runtime.RawExtension{Raw: []byte(`{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"ns-0-dev","labels":{"team":"red"}}}`)})
	rejections := create(runtime.RawExtension{Raw: []byte("{")})
	require.NotEmpty(t, rejections)
	for _, msg := range rejections {
		require.Contains(t, msg, target.ErrRequestObject.Error())
	}
}
