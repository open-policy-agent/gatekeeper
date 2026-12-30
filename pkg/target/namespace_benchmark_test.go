package target_test

import (
	"fmt"
	"testing"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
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

// All constraints target Pods, but only one matches the reviewed namespace.
func BenchmarkNamespaceReview(b *testing.B) {
	for _, mode := range []string{"namespaces=1", "namespaces=4", "selector", "glob", "excluded"} {
		b.Run(mode, func(b *testing.B) {
			for _, n := range []int{1, 100, 1000} {
				b.Run(fmt.Sprintf("constraints=%d", n), func(b *testing.B) {
					driver, err := rego.New()
					require.NoError(b, err)
					c, err := constraintclient.NewClient(constraintclient.Driver(driver), constraintclient.Targets(&target.K8sValidationTarget{}),
						constraintclient.EnforcementPoints(util.WebhookEnforcementPoint))
					require.NoError(b, err)
					_, err = c.AddTemplate(b.Context(), fakes.DenyAllRegoTemplate())
					require.NoError(b, err)
					for i := range n {
						u := fakes.DenyAllConstraint()
						u.SetName(fmt.Sprintf("deny-%d", i))
						criteria := map[string]any{
							"kinds": []any{map[string]any{"apiGroups": []any{""}, "kinds": []any{"Pod"}}},
						}
						name := fmt.Sprintf("ns-%d", i)
						switch mode {
						case "selector":
							criteria["namespaceSelector"] = map[string]any{"matchLabels": map[string]any{"team": name}}
						case "glob":
							criteria["namespaces"] = []any{name + "-*"}
						case "excluded":
							if i != 0 {
								criteria["excludedNamespaces"] = []any{"ns-0-*"}
							}
						default:
							names := []any{name + "-dev"}
							if mode == "namespaces=4" {
								for j := 1; j < 4; j++ {
									names = append(names, fmt.Sprintf("other-%d-%d", i, j))
								}
							}
							criteria["namespaces"] = names
						}
						require.NoError(b, unstructured.SetNestedMap(u.Object, criteria, "spec", "match"))
						_, err = c.AddConstraint(b.Context(), u)
						require.NoError(b, err)
					}
					req := &target.AugmentedReview{
						IsAdmission: true,
						Namespace:   &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns-0-dev", Labels: map[string]string{"team": "ns-0"}}},
						AdmissionRequest: &admissionv1.AdmissionRequest{
							Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
							Operation: admissionv1.Create, Name: "web", Namespace: "ns-0-dev",
							Object: runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web","namespace":"ns-0-dev"},"spec":{"containers":[{"name":"web","image":"example"}]}}`)},
						},
					}
					b.ReportAllocs()
					for b.Loop() {
						resp, err := c.Review(b.Context(), req, reviews.EnforcementPoint(util.WebhookEnforcementPoint))
						if err != nil {
							b.Fatal(err)
						}
						results := resp.Results()
						if len(results) != 1 || results[0].Constraint.GetName() != "deny-0" {
							b.Fatalf("expected a single denial from deny-0, got %v", results)
						}
					}
				})
			}
		})
	}
}
