package target

import (
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestNamespacePartitions(t *testing.T) {
	h := &K8sValidationTarget{}
	pod := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"declared"}}`)}
	namespace := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"declared"}}`)}
	ns := makeNamespace("explicit")
	// The explicit namespace wins over both the request and object namespace.
	g := &gkReview{AdmissionRequest: admissionv1.AdmissionRequest{Object: pod, Namespace: "request"}, namespace: ns}
	require.Equal(t, ns.Name, h.ReviewPartition(g, h.ReviewKey(g)))
	g.namespace = nil
	require.Empty(t, h.ReviewPartition(g, h.ReviewKey(g)))

	for _, obj := range []runtime.RawExtension{namespace, {Raw: []byte("{")}, {}} {
		r := &gkReview{AdmissionRequest: admissionv1.AdmissionRequest{Object: obj, OldObject: namespace}, namespace: ns}
		require.Empty(t, h.ReviewPartition(r, h.ReviewKey(r)))
	}
	require.Empty(t, h.ReviewPartition(&kindScopeQuery{}, ""))

	for _, tc := range []struct {
		names []any
		want  []string
	}{
		{nil, nil},
		{[]any{"explicit"}, []string{"explicit"}},
		{[]any{"explicit", "declared"}, []string{"explicit", "declared"}},
		{[]any{"explicit", "other*"}, nil},
		{[]any{"exp*"}, nil},
		{[]any{"*cit"}, nil},
		{[]any{"*"}, nil},
	} {
		c := makeConstraint(setNamespaceSelector("team", "blue"))
		if tc.names != nil {
			require.NoError(t, unstructured.SetNestedSlice(c.Object, tc.names, "spec", "match", "namespaces"))
		}
		matcher, err := h.ToMatcher(c)
		require.NoError(t, err)
		require.Equal(t, tc.want, h.MatcherPartitions(matcher), "namespaces %v", tc.names)
	}
}
