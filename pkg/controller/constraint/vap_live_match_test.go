package constraint

import (
	"context"
	"testing"
	"time"

	celSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/transform"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// In template mode the API server reads spec.match.kinds from the live
// Constraint on every request. It has to keep doing so. The only filters it
// applies before CEL are the stored rules of the policy and of the binding,
// and a copy of the kinds there would wait for a controller after each edit.
// Nothing in this test reconciles, so a widened Constraint is only enforced
// if the generated objects leave kind matching to CEL.
func TestTemplateModeEnforcesWidenedKindsWithoutController(t *testing.T) {
	environment := &envtest.Environment{}
	configuration, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	testScheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(testScheme))
	require.NoError(t, apiextensionsv1.AddToScheme(testScheme))
	c, err := client.New(configuration, client.Options{Scheme: testScheme})
	require.NoError(t, err)
	ctx := context.Background()

	template := makeUnitCELTemplate()
	template.Name = "livematch"
	template.Spec.CRD.Spec.Names.Kind = "LiveMatch"
	template.Spec.Targets[0].Code[0].Source.Value = (&celSchema.Source{
		FailurePolicy: ptr.To("Fail"),
		Validations:   []celSchema.Validation{{Expression: `!has(object.metadata.labels) || !("bad" in object.metadata.labels)`, Message: "bad-label"}},
	}).MustToUnstructured()
	require.NoError(t, c.Create(ctx, &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "livematch.constraints.gatekeeper.sh"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "constraints.gatekeeper.sh",
			Scope: apiextensionsv1.ClusterScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "livematch", Singular: "livematch", Kind: "LiveMatch", ListKind: "LiveMatchList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: "v1beta1", Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object", XPreserveUnknownFields: ptr.To(true),
				}},
			}},
		},
	}))

	kinds := func(names ...any) []any {
		return []any{map[string]any{"apiGroups": []any{""}, "kinds": names}}
	}
	constraint := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "constraints.gatekeeper.sh/v1beta1",
		"kind":       "LiveMatch",
		"metadata":   map[string]any{"name": "live"},
		"spec":       map[string]any{"match": map[string]any{"kinds": kinds("Secret")}},
	}}
	require.Eventually(t, func() bool { return c.Create(ctx, constraint) == nil }, 10*time.Second, 50*time.Millisecond)

	generated, err := transform.TemplateToPolicyDefinitionWithWebhookConfig(template, nil, nil, nil)
	require.NoError(t, err)
	policy, err := v1beta1VAPToV1(generated)
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, policy.Spec.MatchConstraints.ResourceRules[0].Resources)
	require.NoError(t, c.Create(ctx, policy))
	generatedBinding, err := transform.ConstraintToBinding(constraint, []string{"deny"})
	require.NoError(t, err)
	binding, err := v1beta1ToV1(generatedBinding)
	require.NoError(t, err)
	require.Equal(t, policy.Name, binding.Spec.PolicyName)
	require.Empty(t, binding.Spec.MatchResources.ResourceRules)
	require.NoError(t, c.Create(ctx, binding))

	labels := map[string]string{"bad": "yes"}
	denied := func(obj client.Object) bool {
		err := c.Create(ctx, obj, client.DryRunAll)
		if err != nil {
			require.True(t, apierrors.IsInvalid(err), err)
			require.ErrorContains(t, err, "bad-label")
		}
		return err != nil
	}
	secret := func() client.Object {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "live", Namespace: "default", Labels: labels}}
	}
	configMap := func() client.Object {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "live", Namespace: "default", Labels: labels}}
	}
	require.Eventually(t, func() bool { return denied(secret()) }, 30*time.Second, 100*time.Millisecond, "policy did not take effect")
	require.False(t, denied(configMap()))

	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(constraint), constraint))
	require.NoError(t, unstructured.SetNestedSlice(constraint.Object, kinds("Secret", "ConfigMap"), "spec", "match", "kinds"))
	require.NoError(t, c.Update(ctx, constraint))
	require.Eventually(t, func() bool { return denied(configMap()) }, 10*time.Second, 50*time.Millisecond,
		"the API server did not enforce the widened Constraint on its own")
	require.True(t, denied(secret()))
}
