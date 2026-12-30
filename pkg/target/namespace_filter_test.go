package target_test

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/frameworks/constraint/pkg/handler"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// Expose only the required interface to force a full matcher scan.
type scanTarget struct{ handler.TargetHandler }

func TestNamespaceFilterMatchesFullScan(t *testing.T) {
	ctx := t.Context()
	newClient := func(h handler.TargetHandler) *constraintclient.Client {
		d, err := rego.New()
		require.NoError(t, err)
		c, err := constraintclient.NewClient(constraintclient.Driver(d), constraintclient.Targets(h), constraintclient.EnforcementPoints(util.WebhookEnforcementPoint))
		require.NoError(t, err)
		_, err = c.AddTemplate(ctx, fakes.DenyAllRegoTemplate())
		require.NoError(t, err)
		return c
	}
	indexed := newClient(&target.K8sValidationTarget{})
	scan := newClient(scanTarget{&target.K8sValidationTarget{}})
	add := func(name string, match map[string]any) {
		t.Helper()
		u := fakes.DenyAllConstraint()
		u.SetName(name)
		require.NoError(t, unstructured.SetNestedMap(u.Object, match, "spec", "match"))
		for _, c := range []*constraintclient.Client{indexed, scan} {
			_, err := c.AddConstraint(ctx, u.DeepCopy())
			require.NoError(t, err)
		}
	}
	// Exercise both the universal and the kind-specific unpartitioned bucket.
	for i := range 70 {
		name := fmt.Sprintf("tenant-%d", i)
		add("labels-"+name, map[string]any{"namespaceSelector": map[string]any{"matchLabels": map[string]any{"team": name}}})
		add("glob-"+name, map[string]any{"namespaces": []any{name + "-*"}, "kinds": []any{map[string]any{"apiGroups": []any{""}, "kinds": []any{"Pod"}}}})
	}
	add("excluded", map[string]any{"excludedNamespaces": []any{"*-dev"}})
	add("contains", map[string]any{"namespaces": []any{"*nan*"}})
	add("old-object", map[string]any{"namespaces": []any{"tenant-*"}, "labelSelector": map[string]any{"matchLabels": map[string]any{"check": "yes"}}})
	add("exact", map[string]any{"namespaces": []any{"tenant-1-dev", "tenant-2-prod"}})
	add("negative", map[string]any{"namespaceSelector": map[string]any{"matchExpressions": []any{map[string]any{"key": "team", "operator": "NotIn", "values": []any{"tenant-1"}}}}})
	pod := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"tenant-1-dev","name":"p"}}`)}
	old := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"tenant-1-dev","name":"p","labels":{"check":"yes"}}}`)}
	nsObj := runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"tenant-2-prod","labels":{"team":"tenant-2"}}}`)}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-1-dev", ResourceVersion: "1", Labels: map[string]string{"team": "tenant-1"}}}
	req := target.AugmentedReview{Namespace: ns, IsAdmission: true, AdmissionRequest: &admissionv1.AdmissionRequest{Operation: admissionv1.Create, Kind: metav1.GroupVersionKind{Kind: "Pod", Version: "v1"}, Object: pod, Namespace: ns.Name}}
	decisions := func(c *constraintclient.Client, req target.AugmentedReview) ([]string, error) {
		resp, err := c.Review(ctx, req, reviews.EnforcementPoint(util.WebhookEnforcementPoint))
		if err != nil {
			return nil, err
		}
		var results []string
		for _, r := range resp.Results() {
			results = append(results, r.Constraint.GetName()+":"+r.EnforcementAction+":"+r.Msg)
		}
		slices.Sort(results)
		return results, nil
	}
	check := func() []string {
		t.Helper()
		want, err := decisions(scan, req)
		require.NoError(t, err)
		for range 2 {
			got, err := decisions(indexed, req)
			require.NoError(t, err)
			require.Equal(t, want, got)
		}
		return want
	}
	check()
	ns.Labels["team"] = "tenant-2"
	check()
	// An oversized label set bypasses filtering. Changing one of these
	// labels must still change the selected constraints.
	for i := range 130 {
		ns.Labels[fmt.Sprintf("k%d", i)] = "v"
	}
	check()
	ns.Labels["team"] = "tenant-3"
	check()
	ns.Labels = nil
	check()
	ns.Name = "tenant-2-prod"
	check()
	add("excluded", map[string]any{"excludedNamespaces": []any{"*-prod"}})
	check()
	req.AdmissionRequest.Operation = admissionv1.Update
	req.AdmissionRequest.OldObject = old
	check()
	req.AdmissionRequest.Object = nsObj
	check()
	req.AdmissionRequest.Operation = admissionv1.Delete
	req.AdmissionRequest.Object = runtime.RawExtension{}
	check()
	req.AdmissionRequest.Operation = admissionv1.Create
	req.AdmissionRequest.OldObject = runtime.RawExtension{}
	req.AdmissionRequest.Object = nsObj
	check()
	req.AdmissionRequest.Object = pod
	req.Namespace = nil
	check()
	req.AdmissionRequest.Object = runtime.RawExtension{Raw: []byte("{")}
	// Frameworks turns matcher errors into individual rejection results.
	rejected := check()
	require.NotEmpty(t, rejected)
	for _, r := range rejected {
		require.Contains(t, r, target.ErrRequestObject.Error())
	}
	req.AdmissionRequest.Object = pod
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			r := req
			r.Namespace = ns.DeepCopy()
			r.Namespace.Labels = map[string]string{"team": fmt.Sprintf("tenant-%d", i)}
			want, err := decisions(scan, r)
			if err != nil {
				t.Error(err)
				return
			}
			for range 8 {
				got, err := decisions(indexed, r)
				if err != nil || !slices.Equal(got, want) {
					t.Errorf("concurrent review got %v, %v, want %v", got, err, want)
					return
				}
			}
		})
	}
	wg.Wait()
}
