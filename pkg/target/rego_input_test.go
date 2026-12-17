package target

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/match"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestRegoReviewInput(t *testing.T) {
	h := &K8sValidationTarget{}
	resource := func(value string) runtime.RawExtension {
		return runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web-0"},"spec":{"list":[{"n":` + value + `},-4,1.25,null],"count":42}}`)}
	}
	check := func(g *gkReview, fallback bool) {
		t.Helper()
		encoded, err := json.Marshal(g)
		require.NoError(t, err)
		var want map[string]any
		require.NoError(t, json.Unmarshal(encoded, &want))
		obj, old, _, err := gkReviewToObject(g)
		require.NoError(t, err)
		objBefore, oldBefore := obj.DeepCopy(), old.DeepCopy()
		got, err := g.RegoReviewInput()
		require.NoError(t, err)
		if fallback {
			require.Nil(t, got)
		} else {
			require.Equal(t, want, got)
		}
		require.Equal(t, objBefore, obj)
		require.Equal(t, oldBefore, old)
	}
	for _, n := range []string{"1000000", "9007199254740993", "9223372036854775807", "-9223372036854775808", "-0", "-0.0", "0.123", "1e20", "true", "null"} {
		t.Run(n, func(t *testing.T) {
			for _, op := range []admissionv1.Operation{admissionv1.Create, admissionv1.Update, admissionv1.Delete} {
				req := &admissionv1.AdmissionRequest{Operation: op, Namespace: "test", Options: runtime.RawExtension{Raw: []byte(`{"dryRun":["All"]}`)}}
				req.UserInfo.Username = "example"
				if op == admissionv1.Create {
					req.Object = resource(n)
				} else {
					req.OldObject = resource(n)
				}
				if op == admissionv1.Update {
					req.Object = resource("2")
				}
				_, g, err := h.handleReview(&AugmentedReview{AdmissionRequest: req, IsAdmission: true})
				require.NoError(t, err)
				check(g, n == "-0")
			}
			obj := &unstructured.Unstructured{}
			raw := resource(n).Raw
			require.NoError(t, obj.UnmarshalJSON(raw))
			_, g, err := h.handleReview(NewAuditReview(obj, raw, nil, ""))
			require.NoError(t, err)
			check(g, n == "-0")
		})
	}
	for _, raw := range []string{`[-0]`, `{"x": -0 }`, "[1,\n-0\n]"} {
		require.True(t, hasNegativeZero([]byte(raw)))
	}
	for _, raw := range []string{`"web-0"`, `"nginx-0.4.1"`, `"ip-10-0-1-23"`, `"abc-0fff"`} {
		require.False(t, hasNegativeZero([]byte(raw)))
	}
	v, _, ok := regoValue(math.Copysign(0, -1))
	require.True(t, ok)
	f, _ := v.(float64)
	require.True(t, math.Signbit(f))
}

func TestKindIndexConservative(t *testing.T) {
	h := &K8sValidationTarget{}
	pod := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod"}`)}
	secret := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Secret"}`)}
	for _, tc := range []struct {
		current, old runtime.RawExtension
		key          string
	}{
		{pod, runtime.RawExtension{}, "Pod"},
		{runtime.RawExtension{}, secret, "Secret"},
		{pod, pod, "Pod"},
		{pod, secret, ""},
		{pod, runtime.RawExtension{Raw: []byte("{")}, ""},
		{runtime.RawExtension{}, runtime.RawExtension{}, ""},
	} {
		g := &gkReview{AdmissionRequest: admissionv1.AdmissionRequest{Object: tc.current, OldObject: tc.old}}
		g.Kind.Kind = "DifferentRequestKind"
		require.Equal(t, tc.key, h.ReviewKey(g))
	}
	require.Empty(t, h.ReviewKey(&kindScopeQuery{}))
	m := &Matcher{match: &match.Match{Kinds: []match.Kinds{{Kinds: []string{"Pod", "Secret"}}}}}
	require.Equal(t, []string{"Pod", "Secret"}, h.MatcherKeys(m))
	m.match.Kinds = append(m.match.Kinds, match.Kinds{Kinds: []string{"*"}})
	require.Empty(t, h.MatcherKeys(m))
	m.match.Kinds[1].Kinds = nil
	require.Empty(t, h.MatcherKeys(m))
}

func TestRegoEnvelopeMatchesJSON(t *testing.T) {
	dryRun := false
	req := admissionv1.AdmissionRequest{
		UID: "uid", Operation: admissionv1.Update, Name: "api", Namespace: "team",
		Kind:            metav1.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"},
		Resource:        metav1.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		RequestKind:     &metav1.GroupVersionKind{Group: "extensions", Version: "v1beta1", Kind: "Scale"},
		RequestResource: &metav1.GroupVersionResource{Group: "extensions", Version: "v1beta1", Resource: "deployments"},
		SubResource:     "scale", RequestSubResource: "original", DryRun: &dryRun,
		UserInfo: authenticationv1.UserInfo{
			Username: "user", UID: "123", Groups: []string{"one", "two"},
			Extra: map[string]authenticationv1.ExtraValue{"nil": nil, "empty": {}, "values": {"<x>", "β"}},
		},
		Options: runtime.RawExtension{Raw: []byte(`{"dryRun":["All"],"n":9007199254740993}`)},
	}
	// Populate every field to catch additions when upgrading Kubernetes.
	for _, r := range []admissionv1.AdmissionRequest{req, {}, {
		Options:  runtime.RawExtension{Object: &metav1.DeleteOptions{DryRun: []string{"All"}}},
		UserInfo: authenticationv1.UserInfo{Groups: []string{}, Extra: map[string]authenticationv1.ExtraValue{}},
	}} {
		g := &gkReview{AdmissionRequest: r, isAdmission: true}
		data, err := json.Marshal(g)
		require.NoError(t, err)
		var want map[string]any
		require.NoError(t, json.Unmarshal(data, &want))
		got, err := g.RegoReviewInput()
		require.NoError(t, err)
		require.Equal(t, want, got)
		if r.UID != "" {
			require.Len(t, got, reflect.TypeOf(r).NumField())
			require.Len(t, got["userInfo"], reflect.TypeOf(r.UserInfo).NumField())
		}
	}
	for _, r := range []admissionv1.AdmissionRequest{
		{Name: "bad\xff"},
		{UserInfo: authenticationv1.UserInfo{Extra: map[string]authenticationv1.ExtraValue{"bad\xff": {"value"}}}},
		{Options: runtime.RawExtension{Raw: []byte("{")}},
	} {
		g := &gkReview{AdmissionRequest: r, isAdmission: true}
		got, err := g.RegoReviewInput()
		require.NoError(t, err)
		require.Nil(t, got, "use the JSON fallback")
	}
}
