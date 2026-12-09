package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	"github.com/open-policy-agent/frameworks/constraint/pkg/apis/constraints"
	externadatav1alpha1 "github.com/open-policy-agent/frameworks/constraint/pkg/apis/externaldata/v1alpha1"
	templatesv1beta1 "github.com/open-policy-agent/frameworks/constraint/pkg/apis/templates/v1beta1"
	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	rtypes "github.com/open-policy-agent/frameworks/constraint/pkg/types"
	"github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	expansionunversioned "github.com/open-policy-agent/gatekeeper/v3/apis/expansion/unversioned"
	statusv1beta1 "github.com/open-policy-agent/gatekeeper/v3/apis/status/v1beta1"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	expansionfixtures "github.com/open-policy-agent/gatekeeper/v3/pkg/expansion/fixtures"
	exportutil "github.com/open-policy-agent/gatekeeper/v3/pkg/export/util"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/wildcard"
	testclients "github.com/open-policy-agent/gatekeeper/v3/test/clients"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8schema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	"sigs.k8s.io/yaml"
)

const (
	badLabelSelector = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: bad-labelselector
spec:
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Namespace"]
    labelSelector:
      matchExpressions:
        - operator: "In"
          key: "something"
`

	goodLabelSelector = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: good-labelselector
spec:
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Namespace"]
    labelSelector:
      matchExpressions:
        - operator: "In"
          key: "something"
          values: ["anything"]
`

	badNamespaceSelector = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: bad-namespaceselector
spec:
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Pod"]
    namespaceSelector:
      matchExpressions:
        - operator: "In"
          key: "something"
`

	goodNamespaceSelector = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: good-namespaceselector
spec:
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Pod"]
    namespaceSelector:
      matchExpressions:
        - operator: "In"
          key: "something"
          values: ["anything"]
`

	goodEnforcementAction = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: good-namespaceselector
spec:
  enforcementAction: dryrun
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Pod"]
`

	badEnforcementAction = `
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: K8sGoodRego
metadata:
  name: bad-namespaceselector
spec:
  enforcementAction: test
  match:
    kinds:
      - apiGroups: [""]
        kinds: ["Pod"]
`
	nameLargerThan63 = "abignameabignameabignameabignameabignameabignameabignameabigname"

	withMaxThreads = " with max threads"
)

func validProvider() *externadatav1alpha1.Provider {
	return &externadatav1alpha1.Provider{
		TypeMeta: metav1.TypeMeta{
			APIVersion: externadatav1alpha1.SchemeGroupVersion.String(),
			Kind:       "Provider",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-provider",
		},
		Spec: externadatav1alpha1.ProviderSpec{
			URL:      "https://localhost:8080/validate",
			Timeout:  1,
			CABundle: "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSUIwekNDQVgyZ0F3SUJBZ0lKQUkvTTdCWWp3Qit1TUEwR0NTcUdTSWIzRFFFQkJRVUFNRVV4Q3pBSkJnTlYKQkFZVEFrRlZNUk13RVFZRFZRUUlEQXBUYjIxbExWTjBZWFJsTVNFd0h3WURWUVFLREJoSmJuUmxjbTVsZENCWAphV1JuYVhSeklGQjBlU0JNZEdRd0hoY05NVEl3T1RFeU1qRTFNakF5V2hjTk1UVXdPVEV5TWpFMU1qQXlXakJGCk1Rc3dDUVlEVlFRR0V3SkJWVEVUTUJFR0ExVUVDQXdLVTI5dFpTMVRkR0YwWlRFaE1COEdBMVVFQ2d3WVNXNTAKWlhKdVpYUWdWMmxrWjJsMGN5QlFkSGtnVEhSa01Gd3dEUVlKS29aSWh2Y05BUUVCQlFBRFN3QXdTQUpCQU5MSgpoUEhoSVRxUWJQa2xHM2liQ1Z4d0dNUmZwL3Y0WHFoZmRRSGRjVmZIYXA2TlE1V29rLzR4SUErdWkzNS9NbU5hCnJ0TnVDK0JkWjF0TXVWQ1BGWmNDQXdFQUFhTlFNRTR3SFFZRFZSME9CQllFRkp2S3M4UmZKYVhUSDA4VytTR3YKelF5S24wSDhNQjhHQTFVZEl3UVlNQmFBRkp2S3M4UmZKYVhUSDA4VytTR3Z6UXlLbjBIOE1Bd0dBMVVkRXdRRgpNQU1CQWY4d0RRWUpLb1pJaHZjTkFRRUZCUUFEUVFCSmxmZkpIeWJqREd4Uk1xYVJtRGhYMCs2djAyVFVLWnNXCnI1UXVWYnBRaEg2dSswVWdjVzBqcDlRd3B4b1BUTFRXR1hFV0JCQnVyeEZ3aUNCaGtRK1YKLS0tLS1FTkQgQ0VSVElGSUNBVEUtLS0tLQo=",
		},
	}
}

func validRegoTemplate() *templates.ConstraintTemplate {
	return &templates.ConstraintTemplate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: templatesv1beta1.SchemeGroupVersion.String(),
			Kind:       "ConstraintTemplate",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "k8sgoodrego",
		},
		Spec: templates.ConstraintTemplateSpec{
			CRD: templates.CRD{
				Spec: templates.CRDSpec{
					Names: templates.Names{
						Kind: "K8sGoodRego",
					},
				},
			},
			Targets: []templates.Target{{
				Target: target.Name,
				Code: []templates.Code{{
					Engine: "Rego",
					Source: &templates.Anything{
						Value: map[string]interface{}{"rego": `
package goodrego

violation[{"msg": msg}] {
   msg := "Maybe this will work?"
}`},
					},
				}},
			}},
		},
	}
}

func validRegoTemplateConstraint() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}

	u.SetGroupVersionKind(k8schema.GroupVersionKind{
		Group:   constraints.Group,
		Version: "v1beta1",
		Kind:    "K8sGoodRego",
	})
	u.SetName("constraint")

	return u
}

func expectedOperationTemplate() *templates.ConstraintTemplate {
	return &templates.ConstraintTemplate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: templatesv1beta1.SchemeGroupVersion.String(),
			Kind:       "ConstraintTemplate",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: "k8sexpectedoperation",
		},
		Spec: templates.ConstraintTemplateSpec{
			CRD: templates.CRD{
				Spec: templates.CRDSpec{
					Names: templates.Names{
						Kind: "K8sExpectedOperation",
					},
					Validation: &templates.Validation{
						OpenAPIV3Schema: &apiextensions.JSONSchemaProps{
							Type: "object",
							Properties: map[string]apiextensions.JSONSchemaProps{
								"operation": {
									Type: "string",
								},
							},
						},
					},
				},
			},
			Targets: []templates.Target{{
				Target: target.Name,
				Code: []templates.Code{{
					Engine: "Rego",
					Source: &templates.Anything{
						Value: map[string]interface{}{"rego": `
package expectedoperation

violation[{"msg": msg}] {
   input.review.operation == input.parameters.operation
   msg := sprintf("expanded review preserved operation %v", [input.review.operation])
}`},
					},
				}},
			}},
		},
	}
}

func expectedOperationConstraint(operation admissionv1.Operation) *unstructured.Unstructured {
	u := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"spec": map[string]interface{}{
				"match": map[string]interface{}{
					"kinds": []interface{}{
						map[string]interface{}{
							"apiGroups": []interface{}{""},
							"kinds":     []interface{}{"Pod"},
						},
					},
					"source": "Generated",
				},
				"parameters": map[string]interface{}{
					"operation": string(operation),
				},
			},
		},
	}
	u.SetGroupVersionKind(k8schema.GroupVersionKind{
		Group:   constraints.Group,
		Version: "v1beta1",
		Kind:    "K8sExpectedOperation",
	})
	u.SetName("expected-operation-" + strings.ToLower(string(operation)))

	return u
}

func makeOpaClient() (*constraintclient.Client, error) {
	t := &target.K8sValidationTarget{}
	driver, err := rego.New(rego.Tracing(false))
	if err != nil {
		return nil, err
	}

	c, err := constraintclient.NewClient(constraintclient.Targets(t), constraintclient.Driver(driver), constraintclient.EnforcementPoints(util.WebhookEnforcementPoint))
	if err != nil {
		return nil, err
	}
	return c, nil
}

type nsGetter struct {
	testclients.NoopClient
}

func (f *nsGetter) IsObjectNamespaced(_ runtime.Object) (bool, error) {
	return false, nil
}

func (f *nsGetter) GroupVersionKindFor(_ runtime.Object) (k8schema.GroupVersionKind, error) {
	return k8schema.GroupVersionKind{}, nil
}

func (f *nsGetter) SubResource(_ string) ctrlclient.SubResourceClient {
	return nil
}

func (f *nsGetter) Get(_ context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object, _ ...ctrlclient.GetOption) error {
	if ns, ok := obj.(*corev1.Namespace); ok {
		ns.ObjectMeta = metav1.ObjectMeta{
			Name: key.Name,
		}
		return nil
	}

	return k8serrors.NewNotFound(k8schema.GroupResource{Resource: "namespaces"}, key.Name)
}

type errorNSGetter struct {
	testclients.NoopClient
}

func (f *errorNSGetter) IsObjectNamespaced(_ runtime.Object) (bool, error) {
	return false, nil
}

func (f *errorNSGetter) GroupVersionKindFor(_ runtime.Object) (k8schema.GroupVersionKind, error) {
	return k8schema.GroupVersionKind{}, nil
}

func (f *errorNSGetter) SubResource(_ string) ctrlclient.SubResourceClient {
	return nil
}

func (f *errorNSGetter) Get(_ context.Context, key ctrlclient.ObjectKey, _ ctrlclient.Object, _ ...ctrlclient.GetOption) error {
	return k8serrors.NewNotFound(k8schema.GroupResource{Resource: "namespaces"}, key.Name)
}

func TestReviewRequest(t *testing.T) {
	cfg := &v1alpha1.Config{
		Spec: v1alpha1.ConfigSpec{
			Validation: v1alpha1.Validation{
				Traces: []v1alpha1.Trace{},
			},
		},
	}
	tc := []struct {
		Name         string
		Template     string
		Cfg          *v1alpha1.Config
		CachedClient ctrlclient.Client
		APIReader    ctrlclient.Reader
		Error        bool
	}{
		{
			Name:         "cached client success",
			Cfg:          cfg,
			CachedClient: &nsGetter{},
			Error:        false,
		},
		{
			Name:         "cached client fail reader success",
			Cfg:          cfg,
			CachedClient: &errorNSGetter{},
			APIReader:    &nsGetter{},
			Error:        false,
		},
		{
			Name:         "reader fail",
			Cfg:          cfg,
			CachedClient: &errorNSGetter{},
			APIReader:    &errorNSGetter{},
			Error:        true,
		},
	}
	for _, tt := range tc {
		maxThreads := -1
		testFn := func(t *testing.T) {
			opa, err := makeOpaClient()
			if err != nil {
				t.Fatalf("Could not initialize OPA: %s", err)
			}
			expSystem := expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{}))
			handler := validationHandler{
				opa:             opa,
				expansionSystem: expSystem,
				webhookHandler: webhookHandler{
					injectedConfig: tt.Cfg,
					client:         tt.CachedClient,
					reader:         tt.APIReader,
				},
				log: log,
			}
			if maxThreads > 0 {
				handler.semaphore = make(chan struct{}, maxThreads)
			}
			review := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    "Pod",
					},
					Object: runtime.RawExtension{
						Raw: []byte(
							`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": "ns1"}}`),
					},
					Namespace: "ns1",
				},
			}
			_, err = handler.reviewRequest(context.Background(), review)
			if err != nil && !tt.Error {
				t.Errorf("err = %s; want nil", err)
			}
			if err == nil && tt.Error {
				t.Error("err = nil; want non-nil")
			}
		}
		t.Run(tt.Name, testFn)

		maxThreads = 1
		t.Run(tt.Name+withMaxThreads, testFn)
	}
}

func TestReviewRequestExpandedResourcesPreserveOperation(t *testing.T) {
	tests := []struct {
		name      string
		operation admissionv1.Operation
	}{
		{
			name:      "create",
			operation: admissionv1.Create,
		},
		{
			name:      "update",
			operation: admissionv1.Update,
		},
		{
			name:      "delete",
			operation: admissionv1.Delete,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			opa, err := makeOpaClient()
			require.NoError(t, err)

			_, err = opa.AddTemplate(ctx, expectedOperationTemplate())
			require.NoError(t, err)
			_, err = opa.AddConstraint(ctx, expectedOperationConstraint(tt.operation))
			require.NoError(t, err)

			template := &expansionunversioned.ExpansionTemplate{}
			err = yaml.Unmarshal([]byte(expansionfixtures.TempExpDeploymentExpandsPods), template)
			require.NoError(t, err)
			expSystem := expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{}))
			require.NoError(t, expSystem.UpsertTemplate(template))

			rawDeployment, err := yaml.YAMLToJSON([]byte(expansionfixtures.DeploymentNginx))
			require.NoError(t, err)
			req := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "apps",
						Version: "v1",
						Kind:    "Deployment",
					},
					Name:      "nginx-deployment",
					Namespace: "ns1",
					Operation: tt.operation,
					UserInfo: authenticationv1.UserInfo{
						Username: "user@example.com",
					},
				},
			}
			if tt.operation == admissionv1.Delete {
				req.OldObject = runtime.RawExtension{Raw: rawDeployment}
			} else {
				req.Object = runtime.RawExtension{Raw: rawDeployment}
			}

			handler := validationHandler{
				opa:             opa,
				expansionSystem: expSystem,
				webhookHandler: webhookHandler{
					injectedConfig: &v1alpha1.Config{},
					client:         &nsGetter{},
				},
				log: log,
			}

			resp, err := handler.reviewRequest(ctx, req)
			require.NoError(t, err)
			require.NotEmpty(t, resp.Results())
			for _, result := range resp.Results() {
				require.Contains(t, result.Msg, string(tt.operation))
			}
		})
	}
}

func TestSkipExcludedNamespaceDoesNotDecodeObject(t *testing.T) {
	// The request carries the kind, the name and the namespace, so a malformed
	// body must not turn into an error here.
	req := &admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
		Name:      "malformed",
		Namespace: "ns1",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte("{")},
	}

	handler := webhookHandler{processExcluder: process.New()}
	excluded, err := handler.skipExcludedNamespace(req, process.Webhook)
	require.NoError(t, err)
	require.False(t, excluded)

	excluder := process.New()
	excluder.Add([]v1alpha1.MatchEntry{{
		ExcludedNamespaces: []wildcard.Wildcard{"ns1"},
		Processes:          []string{string(process.Webhook)},
	}})
	handler.processExcluder = excluder
	excluded, err = handler.skipExcludedNamespace(req, process.Webhook)
	require.NoError(t, err)
	require.True(t, excluded)
}

func TestSkipExcludedNamespaceMatchesNamespaceObjectsByName(t *testing.T) {
	excluder := process.New()
	excluder.Add([]v1alpha1.MatchEntry{{
		ExcludedNamespaces: []wildcard.Wildcard{"ns-*"},
		Processes:          []string{string(process.Webhook)},
	}})

	handler := webhookHandler{processExcluder: excluder}

	namespace := &admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: namespaceKind},
		Name:      "ns-excluded",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"ns-excluded"}}`)},
	}

	excluded, err := handler.skipExcludedNamespace(namespace, process.Webhook)
	require.NoError(t, err)
	require.True(t, excluded, "a Namespace object must be matched by its own name")

	pod := &admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "Pod"},
		Name:      "ns-excluded",
		Namespace: "ordinary",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"ns-excluded","namespace":"ordinary"}}`)},
	}

	excluded, err = handler.skipExcludedNamespace(pod, process.Webhook)
	require.NoError(t, err)
	require.False(t, excluded, "a namespaced object must be matched by its namespace, not its name")
}

func TestSkipExcludedNamespaceNamespaceWithEmptyNameIsNotExcluded(t *testing.T) {
	excluder := process.New()
	excluder.Add([]v1alpha1.MatchEntry{{
		ExcludedNamespaces: []wildcard.Wildcard{"ns-*"},
		Processes:          []string{string(process.Webhook)},
	}})

	handler := webhookHandler{processExcluder: excluder}

	req := &admissionv1.AdmissionRequest{
		Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: namespaceKind},
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"generateName":"ns-"}}`)},
	}

	excluded, err := handler.skipExcludedNamespace(req, process.Webhook)
	require.NoError(t, err)
	require.False(t, excluded, "a Namespace request without a name must not match an exclusion pattern")
}

func TestSkipExcludedNamespaceNamespaceFallsBackToObjectName(t *testing.T) {
	excluder := process.New()
	excluder.Add([]v1alpha1.MatchEntry{{
		ExcludedNamespaces: []wildcard.Wildcard{"ns-*"},
		Processes:          []string{string(process.Webhook)},
	}})

	handler := webhookHandler{processExcluder: excluder}

	tests := []struct {
		name      string
		operation admissionv1.Operation
		object    []byte
		oldObject []byte
	}{
		{
			name:      "create",
			operation: admissionv1.Create,
			object:    []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"ns-abc12","generateName":"ns-"}}`),
		},
		{
			name:      "delete reads oldObject",
			operation: admissionv1.Delete,
			oldObject: []byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"ns-abc12"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind{Group: "", Version: "v1", Kind: namespaceKind},
				Operation: tt.operation,
				Object:    runtime.RawExtension{Raw: tt.object},
				OldObject: runtime.RawExtension{Raw: tt.oldObject},
			}

			excluded, err := handler.skipExcludedNamespace(req, process.Webhook)
			require.NoError(t, err)
			require.True(t, excluded, "a Namespace with an empty request name must be matched by metadata.name")
		})
	}
}

func TestExpandRequestSkipsDecodeWhenNoTemplateCanMatch(t *testing.T) {
	deploymentTemplate := &expansionunversioned.ExpansionTemplate{}
	require.NoError(t, yaml.Unmarshal([]byte(expansionfixtures.TempExpDeploymentExpandsPods), deploymentTemplate))

	tests := []struct {
		name        string
		templates   []*expansionunversioned.ExpansionTemplate
		requestKind metav1.GroupVersionKind
		operation   admissionv1.Operation
		wantErr     bool
	}{
		{
			name:        "no templates skips malformed object",
			requestKind: metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			operation:   admissionv1.Create,
		},
		{
			name:        "nonmatching template skips malformed object",
			templates:   []*expansionunversioned.ExpansionTemplate{deploymentTemplate},
			requestKind: metav1.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"},
			operation:   admissionv1.Create,
		},
		{
			name:        "matching create template decodes malformed object",
			templates:   []*expansionunversioned.ExpansionTemplate{deploymentTemplate},
			requestKind: metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			operation:   admissionv1.Create,
			wantErr:     true,
		},
		{
			name:        "matching delete template decodes malformed old object",
			templates:   []*expansionunversioned.ExpansionTemplate{deploymentTemplate},
			requestKind: metav1.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			operation:   admissionv1.Delete,
			wantErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expSystem := expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{}))
			for _, template := range tt.templates {
				require.NoError(t, expSystem.UpsertTemplate(template))
			}

			handler := validationHandler{expansionSystem: expSystem}
			req := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Kind:      tt.requestKind,
				Name:      "malformed",
				Namespace: "ns1",
				Operation: tt.operation,
				UserInfo:  authenticationv1.UserInfo{Username: "user@example.com"},
			}}
			if tt.operation == admissionv1.Delete {
				req.OldObject = runtime.RawExtension{Raw: []byte("{")}
			} else {
				req.Object = runtime.RawExtension{Raw: []byte("{")}
			}

			resultants, err := handler.expandRequest(req, &target.AugmentedReview{})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Empty(t, resultants)
		})
	}
}

func TestReviewDefaultNS(t *testing.T) {
	cfg := &v1alpha1.Config{
		Spec: v1alpha1.ConfigSpec{
			Match: []v1alpha1.MatchEntry{
				{
					ExcludedNamespaces: []wildcard.Wildcard{"default"},
					Processes:          []string{"*"},
				},
			},
			Validation: v1alpha1.Validation{
				Traces: []v1alpha1.Trace{},
			},
		},
	}
	maxThreads := -1
	testFn := func(t *testing.T) {
		ctx := context.Background()
		opa, err := makeOpaClient()
		if err != nil {
			t.Fatalf("Could not initialize OPA: %s", err)
		}
		if _, err := opa.AddTemplate(ctx, validRegoTemplate()); err != nil {
			t.Fatalf("could not add template: %s", err)
		}
		if _, err := opa.AddConstraint(ctx, validRegoTemplateConstraint()); err != nil {
			t.Fatalf("could not add constraint: %s", err)
		}
		pe := process.New()
		pe.Add(cfg.Spec.Match)
		expSystem := expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{}))
		handler := validationHandler{
			opa:             opa,
			expansionSystem: expSystem,
			webhookHandler: webhookHandler{
				injectedConfig:  cfg,
				client:          &nsGetter{},
				reader:          &nsGetter{},
				processExcluder: pe,
			},
			log: log,
		}
		if maxThreads > 0 {
			handler.semaphore = make(chan struct{}, maxThreads)
		}
		review := admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Kind: metav1.GroupVersionKind{
					Group:   "",
					Version: "v1",
					Kind:    "Pod",
				},
				Object: runtime.RawExtension{
					Raw: []byte(
						`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": ""}}`),
				},
				Namespace: "default",
			},
		}
		resp := handler.Handle(context.Background(), review)
		if err != nil {
			t.Errorf("err = %s; want nil", err)
		}
		if !resp.Allowed {
			t.Error("allowed = false; want true")
		}
	}
	t.Run("unlimited threads", testFn)

	maxThreads = 1
	t.Run("with max threads", testFn)
}

func TestExcludedNamespaces(t *testing.T) {
	cfg := &v1alpha1.Config{
		Spec: v1alpha1.ConfigSpec{
			Match: []v1alpha1.MatchEntry{
				{
					ExcludedNamespaces: []wildcard.Wildcard{"kube-*"},
					Processes:          []string{"*"},
				},
			},
			Validation: v1alpha1.Validation{
				Traces: []v1alpha1.Trace{},
			},
		},
	}
	ctx := context.Background()
	opa, err := makeOpaClient()
	if err != nil {
		t.Fatalf("Could not initialize OPA: %s", err)
	}
	if _, err := opa.AddTemplate(ctx, validRegoTemplate()); err != nil {
		t.Fatalf("could not add template: %s", err)
	}
	if _, err := opa.AddConstraint(ctx, validRegoTemplateConstraint()); err != nil {
		t.Fatalf("could not add constraint: %s", err)
	}
	pe := process.New()
	pe.Add(cfg.Spec.Match)
	expSystem := expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{}))
	handler := validationHandler{
		opa:             opa,
		expansionSystem: expSystem,
		webhookHandler: webhookHandler{
			injectedConfig:  cfg,
			client:          &nsGetter{},
			reader:          &nsGetter{},
			processExcluder: pe,
		},
		log: log,
	}
	tc := []struct {
		Name            string
		Namespace       string
		Operation       admissionv1.Operation
		Raw             []byte
		OldRaw          []byte
		AllowedExpected bool
	}{
		{
			Name:            "ExcludedNamespace invalid create",
			Namespace:       "notkube-test",
			Operation:       admissionv1.Create,
			Raw:             []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": ""}}`),
			AllowedExpected: false,
		},
		{
			Name:            "ExcludedNamespace valid create",
			Namespace:       "kube-test",
			Operation:       admissionv1.Create,
			Raw:             []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": ""}}`),
			AllowedExpected: true,
		},
		{
			Name:            "ExcludedNamespace invalid delete",
			Namespace:       "kube-test",
			Operation:       admissionv1.Delete,
			Raw:             nil,
			OldRaw:          nil,   // OldRaw is nil for K8s < 1.15
			AllowedExpected: false, // in that case, we do not except a valid namespace exclusion
		},
		{
			Name:            "ExcludedNamespace valid delete",
			Namespace:       "kube-test",
			Operation:       admissionv1.Delete,
			OldRaw:          []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "acbd","namespace": ""}}`),
			AllowedExpected: true,
		},
	}
	for _, tt := range tc {
		t.Run(tt.Name, func(t *testing.T) {
			review := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    "Pod",
					},
					Object: runtime.RawExtension{
						Raw: tt.Raw,
					},
					OldObject: runtime.RawExtension{
						Raw: tt.OldRaw,
					},
					Namespace: tt.Namespace,
					Operation: tt.Operation,
				},
			}
			resp := handler.Handle(context.Background(), review)
			require.Equal(t, tt.AllowedExpected, resp.Allowed, "invalid admission response")
		})
	}
}

func TestConstraintValidation(t *testing.T) {
	tc := []struct {
		Name          string
		Template      *templates.ConstraintTemplate
		Constraint    string
		ErrorExpected bool
		Operation     admissionv1.Operation
	}{
		{
			Name:          "Valid Constraint labelselector",
			Template:      validRegoTemplate(),
			Constraint:    goodLabelSelector,
			ErrorExpected: false,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Invalid Constraint labelselector",
			Template:      validRegoTemplate(),
			Constraint:    badLabelSelector,
			ErrorExpected: true,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Valid Constraint namespaceselector",
			Template:      validRegoTemplate(),
			Constraint:    goodNamespaceSelector,
			ErrorExpected: false,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Invalid Constraint namespaceselector",
			Template:      validRegoTemplate(),
			Constraint:    badNamespaceSelector,
			ErrorExpected: true,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Valid Constraint enforcementaction",
			Template:      validRegoTemplate(),
			Constraint:    goodEnforcementAction,
			ErrorExpected: false,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Invalid Constraint enforcementaction",
			Template:      validRegoTemplate(),
			Constraint:    badEnforcementAction,
			ErrorExpected: true,
			Operation:     admissionv1.Create,
		},
		{
			Name:          "Valid Constraint labelselector with delete operation",
			Template:      validRegoTemplate(),
			Constraint:    goodLabelSelector,
			ErrorExpected: false,
			Operation:     admissionv1.Delete,
		},
		{
			Name:          "Invalid Constraint labelselector with delete operation",
			Template:      validRegoTemplate(),
			Constraint:    badLabelSelector,
			ErrorExpected: true,
			Operation:     admissionv1.Delete,
		},
	}
	for _, tt := range tc {
		t.Run(tt.Name, func(t *testing.T) {
			opa, err := makeOpaClient()
			if err != nil {
				t.Fatalf("Could not initialize OPA: %s", err)
			}

			ctx := context.Background()
			if _, err := opa.AddTemplate(ctx, tt.Template); err != nil {
				t.Fatalf("Could not add template: %s", err)
			}
			handler := validationHandler{
				opa:             opa,
				expansionSystem: expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
				webhookHandler:  webhookHandler{},
				log:             log,
			}
			b, err := yaml.YAMLToJSON([]byte(tt.Constraint))
			if err != nil {
				t.Fatalf("Error parsing yaml: %s", err)
			}
			review := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "constraints.gatekeeper.sh",
						Version: "v1beta1",
						Kind:    "K8sGoodRego",
					},
					Operation: tt.Operation,
					Name:      "constraint",
				},
			}
			if tt.Operation == admissionv1.Delete {
				review.OldObject = runtime.RawExtension{
					Raw: b,
				}
			} else {
				review.Object = runtime.RawExtension{
					Raw: b,
				}
			}
			_, err = handler.validateGatekeeperResources(ctx, review)
			if err != nil && !tt.ErrorExpected {
				t.Errorf("err = %s; want nil", err)
			}
			if err == nil && tt.ErrorExpected {
				t.Error("err = nil; want non-nil")
			}
		})
	}
}

func Test_NonStatusGatekeeperResource_Name(t *testing.T) {
	h := &validationHandler{log: log}

	newReview := func(t *testing.T, obj runtime.Object) *admission.Request {
		t.Helper()

		b, err := convertToRawExtension(obj)
		require.NoError(t, err)

		review := &admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Kind:   metav1.GroupVersionKind(obj.GetObjectKind().GroupVersionKind()),
				Object: *b,
				Name:   nameLargerThan63,
			},
		}

		return review
	}

	tests := []struct {
		name      string
		newObject func() runtime.Object
	}{
		{
			name: "constraint template",
			newObject: func() runtime.Object {
				te := validRegoTemplate()
				te.Name = nameLargerThan63
				return te
			},
		},
		{
			name: "constraint",
			newObject: func() runtime.Object {
				constraint := validRegoTemplateConstraint()
				constraint.SetName(nameLargerThan63)
				return constraint
			},
		},
		{
			name: "config",
			newObject: func() runtime.Object {
				return &v1alpha1.Config{
					TypeMeta: metav1.TypeMeta{
						APIVersion: v1alpha1.GroupVersion.String(),
						Kind:       "Config",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name: nameLargerThan63,
					},
				}
			},
		},
		{
			name: "assign",
			newObject: func() runtime.Object {
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(k8schema.GroupVersionKind{
					Group:   mutationsGroup,
					Version: "v1beta1",
					Kind:    "Assign",
				})
				obj.SetName(nameLargerThan63)
				return obj
			},
		},
		{
			name: "provider",
			newObject: func() runtime.Object {
				provider := validProvider()
				provider.Name = nameLargerThan63
				return provider
			},
		},
		{
			name: "expansion template",
			newObject: func() runtime.Object {
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(k8schema.GroupVersionKind{
					Group:   "expansion.gatekeeper.sh",
					Version: "v1alpha1",
					Kind:    "ExpansionTemplate",
				})
				obj.SetName(nameLargerThan63)
				return obj
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := h.validateGatekeeperResources(context.Background(), newReview(t, tt.newObject()))
			require.False(t, got)
			require.ErrorContains(t, err, "resource cannot have metadata.name larger than 63 char")
		})
	}
}

func Test_StatusResource_Name(t *testing.T) {
	h := &validationHandler{log: log}

	newStatusReview := func(t *testing.T, operation admissionv1.Operation, kind string, obj runtime.Object) *admission.Request {
		t.Helper()

		b, err := convertToRawExtension(obj)
		require.NoError(t, err)

		review := &admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Kind:      metav1.GroupVersionKind(statusv1beta1.GroupVersion.WithKind(kind)),
				Operation: operation,
				Name:      nameLargerThan63,
			},
		}

		if operation == admissionv1.Delete {
			review.OldObject = *b
		} else {
			review.Object = *b
		}

		return review
	}

	statusResources := []struct {
		name      string
		kind      string
		newObject func() runtime.Object
	}{
		{
			name: "constraint template pod status",
			kind: "ConstraintTemplatePodStatus",
			newObject: func() runtime.Object {
				return &statusv1beta1.ConstraintTemplatePodStatus{
					TypeMeta: metav1.TypeMeta{
						APIVersion: statusv1beta1.GroupVersion.String(),
						Kind:       "ConstraintTemplatePodStatus",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      nameLargerThan63,
						Namespace: "gatekeeper-system",
					},
				}
			},
		},
		{
			name: "constraint pod status",
			kind: "ConstraintPodStatus",
			newObject: func() runtime.Object {
				return &statusv1beta1.ConstraintPodStatus{
					TypeMeta: metav1.TypeMeta{
						APIVersion: statusv1beta1.GroupVersion.String(),
						Kind:       "ConstraintPodStatus",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      nameLargerThan63,
						Namespace: "gatekeeper-system",
					},
				}
			},
		},
	}

	operations := []struct {
		name      string
		operation admissionv1.Operation
	}{
		{
			name:      "create",
			operation: admissionv1.Create,
		},
		{
			name:      "update",
			operation: admissionv1.Update,
		},
		{
			name:      "delete",
			operation: admissionv1.Delete,
		},
	}

	for _, statusResource := range statusResources {
		for _, operation := range operations {
			t.Run(statusResource.name+"/"+operation.name, func(t *testing.T) {
				got, err := h.validateGatekeeperResources(
					context.Background(),
					newStatusReview(t, operation.operation, statusResource.kind, statusResource.newObject()),
				)
				require.False(t, got)
				require.NoError(t, err)
			})
		}
	}
}

func Test_NonGkResource_Name(t *testing.T) {
	h := &validationHandler{log: log}
	fp := fakes.Pod(fakes.WithName(nameLargerThan63))

	b, err := convertToRawExtension(fp)
	require.NoError(t, err)

	review := &admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Kind:   metav1.GroupVersionKind(fp.GroupVersionKind()),
			Object: *b,
			Name:   fp.Name,
		},
	}

	// since this is not a gatekeeper resource, we should not enforce the metadata.name len check
	got, err := h.validateGatekeeperResources(context.Background(), review)
	require.False(t, got)
	require.NoError(t, err)
}

func TestTracing(t *testing.T) {
	tc := []struct {
		Name          string
		Template      *templates.ConstraintTemplate
		User          string
		TraceExpected bool
		Cfg           *v1alpha1.Config
	}{
		{
			Name:          "Valid Trace",
			Template:      validRegoTemplate(),
			TraceExpected: true,
			User:          "test@test.com",
			Cfg: &v1alpha1.Config{
				Spec: v1alpha1.ConfigSpec{
					Validation: v1alpha1.Validation{
						Traces: []v1alpha1.Trace{
							{
								User: "test@test.com",
								Kind: v1alpha1.GVK{
									Group:   "",
									Version: "v1",
									Kind:    "Namespace",
								},
							},
						},
					},
				},
			},
		},
		{
			Name:          "Wrong Kind",
			Template:      validRegoTemplate(),
			TraceExpected: false,
			User:          "test@test.com",
			Cfg: &v1alpha1.Config{
				Spec: v1alpha1.ConfigSpec{
					Validation: v1alpha1.Validation{
						Traces: []v1alpha1.Trace{
							{
								User: "test@test.com",
								Kind: v1alpha1.GVK{
									Group:   "",
									Version: "v1",
									Kind:    "Pod",
								},
							},
						},
					},
				},
			},
		},
		{
			Name:          "Wrong User",
			Template:      validRegoTemplate(),
			TraceExpected: false,
			User:          "other@test.com",
			Cfg: &v1alpha1.Config{
				Spec: v1alpha1.ConfigSpec{
					Validation: v1alpha1.Validation{
						Traces: []v1alpha1.Trace{
							{
								User: "test@test.com",
								Kind: v1alpha1.GVK{
									Group:   "",
									Version: "v1",
									Kind:    "Namespace",
								},
							},
						},
					},
				},
			},
		},
	}

	for _, tt := range tc {
		maxThreads := -1
		testFn := func(t *testing.T) {
			opa, err := makeOpaClient()
			if err != nil {
				t.Fatalf("Could not initialize OPA: %s", err)
			}

			ctx := context.Background()
			_, err = opa.AddTemplate(ctx, tt.Template)
			if err != nil {
				t.Fatalf("Could not add template: %s", err)
			}

			_, err = opa.AddConstraint(ctx, validRegoTemplateConstraint())
			if err != nil {
				t.Fatal(err)
			}

			handler := validationHandler{
				opa:             opa,
				expansionSystem: expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
				webhookHandler:  webhookHandler{injectedConfig: tt.Cfg},
				log:             log,
			}
			if maxThreads > 0 {
				handler.semaphore = make(chan struct{}, maxThreads)
			}

			review := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    "Namespace",
					},
					Object: runtime.RawExtension{
						Raw: []byte(`{"apiVersion": "v1", "kind": "Namespace"}`),
					},
					UserInfo: authenticationv1.UserInfo{
						Username: tt.User,
					},
				},
			}
			resp, err := handler.reviewRequest(context.Background(), review)
			if err != nil {
				t.Errorf("Unexpected error: %s", err)
			}
			_, err = handler.validateGatekeeperResources(ctx, review)
			if err != nil {
				t.Errorf("unable to validate gatekeeper resources: %s", err)
			}
			for _, r := range resp.ByTarget {
				if r.Trace == nil && tt.TraceExpected {
					t.Error("No trace when a trace is expected")
				}
				if r.Trace != nil && !tt.TraceExpected {
					t.Error("Trace when no trace is expected")
				}
			}
		}
		t.Run(tt.Name, testFn)
		maxThreads = 1
		t.Run(tt.Name+withMaxThreads, testFn)
	}
}

func newConstraint(kind, name string, enforcementAction string, t *testing.T) *unstructured.Unstructured {
	c := &unstructured.Unstructured{}
	c.SetGroupVersionKind(k8schema.GroupVersionKind{
		Group:   "constraints.gatekeeper.sh",
		Version: "v1alpha1",
		Kind:    kind,
	})
	c.SetName(name)
	if err := unstructured.SetNestedField(c.Object, enforcementAction, "spec", "enforcementAction"); err != nil {
		t.Errorf("unable to set enforcementAction for constraint resources: %s", err)
	}
	return c
}

type fakeAdmissionViolationExporter struct {
	messages []exportutil.ExportMsg
}

func (exporter *fakeAdmissionViolationExporter) TryExport(build func() *exportutil.ExportMsg) {
	message := build()
	exporter.messages = append(exporter.messages, *message)
}

func TestHandleAddsAuditAnnotationForEvaluationWithoutViolations(t *testing.T) {
	opa, err := makeOpaClient()
	require.NoError(t, err)

	handler := validationHandler{
		opa:                           opa,
		expansionSystem:               expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
		emitAdmissionAuditAnnotations: true,
		webhookHandler: webhookHandler{
			injectedConfig:  &v1alpha1.Config{},
			client:          &nsGetter{},
			reader:          &nsGetter{},
			processExcluder: process.New(),
		},
		log: log,
	}
	review := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       types.UID("clean-request"),
		Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
		Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "pods"},
		Namespace: "default",
		Name:      "allowed-pod",
		Operation: admissionv1.Create,
		Object: runtime.RawExtension{
			Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"allowed-pod","namespace":"default"}}`),
		},
	}}

	resp := handler.Handle(context.Background(), review)
	require.True(t, resp.Allowed)
	require.Empty(t, resp.AuditAnnotations)

	handler.admissionAuditAnnotationsIncludeSuccess = true
	resp = handler.Handle(context.Background(), review)
	require.True(t, resp.Allowed)
	require.Contains(t, resp.AuditAnnotations, admissionAuditAnnotationKey)

	var annotation admissionAuditAnnotation
	require.NoError(t, json.Unmarshal([]byte(resp.AuditAnnotations[admissionAuditAnnotationKey]), &annotation))
	require.True(t, annotation.Allowed)
	require.JSONEq(t, `{"schemaVersion":"v1","allowed":true,"violations":[],"totalViolations":0,"includedViolations":0,"truncated":false}`, resp.AuditAnnotations[admissionAuditAnnotationKey])
	require.Empty(t, annotation.Violations)
	require.Zero(t, annotation.TotalViolations)

	handler.admissionAuditAnnotationsIncludeSuccess = false
	resp = handler.Handle(context.Background(), review)
	require.True(t, resp.Allowed)
	require.Empty(t, resp.AuditAnnotations)

	handler.emitAdmissionAuditAnnotations = false
	resp = handler.Handle(context.Background(), review)
	require.True(t, resp.Allowed)
	require.Empty(t, resp.AuditAnnotations)

	handler.admissionAuditAnnotationsIncludeSuccess = true
	resp = handler.Handle(context.Background(), review)
	require.True(t, resp.Allowed)
	require.Empty(t, resp.AuditAnnotations)
}

func TestHandleAuditAnnotationModesPreserveViolations(tester *testing.T) {
	for _, action := range []string{string(util.Deny), string(util.Warn), string(util.Dryrun)} {
		for _, mode := range []struct {
			name           string
			enabled        bool
			includeSuccess bool
		}{
			{name: "disabled"},
			{name: "all evaluations", enabled: true, includeSuccess: true},
			{name: "violations only by default", enabled: true},
			{name: "include success without enablement", includeSuccess: true},
		} {
			tester.Run(action+"/"+mode.name, func(tester *testing.T) {
				ctx := context.Background()
				opa, err := makeOpaClient()
				require.NoError(tester, err)
				_, err = opa.AddTemplate(ctx, validRegoTemplate())
				require.NoError(tester, err)
				constraint := validRegoTemplateConstraint()
				require.NoError(tester, unstructured.SetNestedField(constraint.Object, action, "spec", "enforcementAction"))
				_, err = opa.AddConstraint(ctx, constraint)
				require.NoError(tester, err)

				handler := validationHandler{
					opa:                                     opa,
					expansionSystem:                         expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
					emitAdmissionAuditAnnotations:           mode.enabled,
					admissionAuditAnnotationsIncludeSuccess: mode.includeSuccess,
					webhookHandler: webhookHandler{
						injectedConfig:  &v1alpha1.Config{},
						client:          &nsGetter{},
						reader:          &nsGetter{},
						processExcluder: process.New(),
					},
					log: log,
				}
				review := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
					Kind:      metav1.GroupVersionKind{Version: "v1", Kind: "Pod"},
					Resource:  metav1.GroupVersionResource{Version: "v1", Resource: "pods"},
					Namespace: "ns1",
					Name:      "acbd",
					Operation: admissionv1.Create,
					Object: runtime.RawExtension{
						Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"acbd","namespace":"ns1"}}`),
					},
				}}

				response := handler.Handle(ctx, review)
				require.Equal(tester, action != string(util.Deny), response.Allowed)
				if action == string(util.Warn) {
					require.Len(tester, response.Warnings, 1)
				} else {
					require.Empty(tester, response.Warnings)
				}
				if !mode.enabled {
					require.Empty(tester, response.AuditAnnotations)
					return
				}

				var annotation admissionAuditAnnotation
				require.NoError(tester, json.Unmarshal([]byte(response.AuditAnnotations[admissionAuditAnnotationKey]), &annotation))
				require.Equal(tester, response.Allowed, annotation.Allowed)
				require.Equal(tester, 1, annotation.TotalViolations)
				require.Equal(tester, 1, annotation.IncludedViolations)
				require.Len(tester, annotation.Violations, 1)
				require.Equal(tester, action, annotation.Violations[0].EnforcementAction)
				require.Equal(tester, "constraint", annotation.Violations[0].ConstraintName)
			})
		}
	}
}

func TestHandleExportsDryrunAdmissionViolation(t *testing.T) {
	ctx := context.Background()
	opa, err := makeOpaClient()
	require.NoError(t, err)

	_, err = opa.AddTemplate(ctx, validRegoTemplate())
	require.NoError(t, err)
	constraint := validRegoTemplateConstraint()
	constraint.SetAnnotations(map[string]string{
		"owner":                        "platform",
		lastAppliedConfigurationAnnKey: "ignored",
	})
	require.NoError(t, unstructured.SetNestedField(constraint.Object, string(util.Dryrun), "spec", "enforcementAction"))
	_, err = opa.AddConstraint(ctx, constraint)
	require.NoError(t, err)

	exporter := &fakeAdmissionViolationExporter{}
	processExcluder := process.New()
	handler := validationHandler{
		opa:                           opa,
		expansionSystem:               expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
		admissionExporter:             exporter,
		emitAdmissionAuditAnnotations: true,
		webhookHandler: webhookHandler{
			injectedConfig:  &v1alpha1.Config{},
			client:          &nsGetter{},
			reader:          &nsGetter{},
			processExcluder: processExcluder,
		},
		log: log,
	}
	dryRun := false
	review := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID: types.UID("request-1"),
			Kind: metav1.GroupVersionKind{
				Group:   "",
				Version: "v1",
				Kind:    "Pod",
			},
			Resource: metav1.GroupVersionResource{
				Version:  "v1",
				Resource: "pods",
			},
			Object: runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"acbd","namespace":"ns1","labels":{"app":"demo"}}}`),
			},
			Namespace: "ns1",
			Operation: admissionv1.Create,
			UserInfo: authenticationv1.UserInfo{
				Username: "alice@example.com",
				UID:      "user-1",
				Groups:   []string{"developers", "system:authenticated"},
			},
			DryRun: &dryRun,
		},
	}

	resp := handler.Handle(ctx, review)
	require.True(t, resp.Allowed)
	require.Empty(t, resp.Warnings)
	require.Contains(t, resp.AuditAnnotations, admissionAuditAnnotationKey)
	var annotation admissionAuditAnnotation
	require.NoError(t, json.Unmarshal([]byte(resp.AuditAnnotations[admissionAuditAnnotationKey]), &annotation))
	require.True(t, annotation.Allowed)
	require.Equal(t, 1, annotation.TotalViolations)
	require.Equal(t, 1, annotation.IncludedViolations)
	require.Len(t, annotation.Violations, 1)
	require.Equal(t, "K8sGoodRego", annotation.Violations[0].ConstraintKind)
	require.Equal(t, "constraint", annotation.Violations[0].ConstraintName)
	require.Equal(t, string(util.Dryrun), annotation.Violations[0].EnforcementAction)
	require.Len(t, exporter.messages, 1)

	message := exporter.messages[0]
	require.Equal(t, "request-1", message.ID)
	require.Equal(t, exportutil.AdmissionViolationEventType, message.EventType)
	require.Equal(t, "Maybe this will work?", message.Message)
	require.Equal(t, string(util.Dryrun), message.EnforcementAction)
	require.Equal(t, "K8sGoodRego", message.Kind)
	require.Equal(t, "constraint", message.Name)
	require.Equal(t, map[string]string{"owner": "platform"}, message.ConstraintAnnotations)
	require.Equal(t, "", message.ResourceGroup)
	require.Equal(t, "v1", message.ResourceAPIVersion)
	require.Equal(t, "Pod", message.ResourceKind)
	require.Equal(t, "ns1", message.ResourceNamespace)
	require.Equal(t, "acbd", message.ResourceName)
	require.Equal(t, map[string]string{"app": "demo"}, message.ResourceLabels)
	_, err = time.Parse(time.RFC3339Nano, message.Timestamp)
	require.NoError(t, err)
	require.Equal(t, string(admissionv1.Create), message.Operation)
	require.Equal(t, "pods", message.RequestResource)
	require.Empty(t, message.RequestSubresource)
	require.Equal(t, "alice@example.com", message.RequestUsername)
	require.Equal(t, "user-1", message.RequestUserUID)
	require.Equal(t, []string{"developers", "system:authenticated"}, message.RequestUserGroups)
	require.NotNil(t, message.DryRun)
	require.False(t, *message.DryRun)
}

func TestProcessValidationResultsExportsAdmissionViolations(t *testing.T) {
	exporter := &fakeAdmissionViolationExporter{}
	handler := validationHandler{
		admissionExporter:             exporter,
		emitAdmissionAuditAnnotations: true,
		log:                           log,
	}
	dryRun := true
	review := &admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID: types.UID("delete-request"),
			Kind: metav1.GroupVersionKind{
				Version: "v1",
				Kind:    "Pod",
			},
			OldObject: runtime.RawExtension{
				Raw: []byte(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":"deleted-pod","namespace":"ns1","labels":{"app":"demo"}}}`),
			},
			Operation:          admissionv1.Delete,
			RequestResource:    &metav1.GroupVersionResource{Version: "v1", Resource: "pods"},
			RequestSubResource: "status",
			UserInfo: authenticationv1.UserInfo{
				Username: "system:serviceaccount:ns1:controller",
				UID:      "service-account-1",
				Groups:   []string{"system:serviceaccounts", "system:authenticated"},
			},
			DryRun: &dryRun,
		},
	}
	results := []*rtypes.Result{
		nil,
		{
			Msg:               "missing constraint",
			EnforcementAction: string(util.Deny),
		},
		{
			Msg:               "deny",
			Constraint:        newConstraint("Foo", "deny", string(util.Deny), t),
			EnforcementAction: string(util.Deny),
		},
		{
			Msg:               "warn",
			Constraint:        newConstraint("Foo", "warn", string(util.Warn), t),
			EnforcementAction: string(util.Warn),
		},
		{
			Msg:               "dryrun",
			Constraint:        newConstraint("Foo", "dryrun", string(util.Dryrun), t),
			EnforcementAction: string(util.Dryrun),
		},
		{
			Msg:                      "scoped",
			Constraint:               newConstraint("Foo", "scoped", string(util.Scoped), t),
			EnforcementAction:        string(util.Scoped),
			ScopedEnforcementActions: []string{string(util.Deny), string(util.Warn)},
		},
		{
			Msg:               "invalid",
			Constraint:        newConstraint("Foo", "invalid", "invalid", t),
			EnforcementAction: "invalid",
		},
	}

	denyMsgs, warnMsgs, auditResults := handler.processValidationResults(results, review)

	require.Len(t, denyMsgs, 2)
	require.Len(t, warnMsgs, 2)
	require.Equal(t, 4, auditResults.totalViolations)
	require.Len(t, auditResults.violations, 4)
	require.Len(t, exporter.messages, 4)
	timestamp := exporter.messages[0].Timestamp
	_, err := time.Parse(time.RFC3339Nano, timestamp)
	require.NoError(t, err)
	for _, message := range exporter.messages {
		require.Equal(t, "delete-request", message.ID)
		require.Equal(t, "ns1", message.ResourceNamespace)
		require.Equal(t, "deleted-pod", message.ResourceName)
		require.Equal(t, map[string]string{"app": "demo"}, message.ResourceLabels)
		require.Equal(t, timestamp, message.Timestamp)
		require.Equal(t, string(admissionv1.Delete), message.Operation)
		require.Equal(t, "pods", message.RequestResource)
		require.Equal(t, "status", message.RequestSubresource)
		require.Equal(t, "system:serviceaccount:ns1:controller", message.RequestUsername)
		require.Equal(t, "service-account-1", message.RequestUserUID)
		require.Equal(t, []string{"system:serviceaccounts", "system:authenticated"}, message.RequestUserGroups)
		require.NotNil(t, message.DryRun)
		require.True(t, *message.DryRun)
	}
	require.Equal(t, string(util.Deny), exporter.messages[0].EnforcementAction)
	require.Equal(t, string(util.Warn), exporter.messages[1].EnforcementAction)
	require.Equal(t, string(util.Dryrun), exporter.messages[2].EnforcementAction)
	require.Equal(t, string(util.Scoped), exporter.messages[3].EnforcementAction)
	require.Equal(t, []string{string(util.Deny), string(util.Warn)}, exporter.messages[3].EnforcementActions)
}

func TestNewAdmissionViolationExportMessageConnect(t *testing.T) {
	review := &admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			UID: types.UID("connect-request"),
			Kind: metav1.GroupVersionKind{
				Version: "v1",
				Kind:    "PodExecOptions",
			},
			Resource: metav1.GroupVersionResource{
				Version:  "v1",
				Resource: "pods",
			},
			SubResource: "exec",
			Name:        "example",
			Namespace:   "default",
			Operation:   admissionv1.Connect,
		},
	}

	message := newAdmissionViolationExportMessage(review, &unstructured.Unstructured{})

	require.Equal(t, "connect-request", message.ID)
	require.Equal(t, string(admissionv1.Connect), message.Operation)
	require.Equal(t, "pods", message.RequestResource)
	require.Equal(t, "exec", message.RequestSubresource)
	require.Equal(t, "default", message.ResourceNamespace)
	require.Equal(t, "example", message.ResourceName)
}

func TestProcessValidationResults(t *testing.T) {
	resDryRun := &rtypes.Result{
		Msg:               "test",
		Constraint:        newConstraint("Foo", "ph", "dryrun", t),
		EnforcementAction: "dryrun",
	}
	resDeny := &rtypes.Result{
		Msg:               "test",
		Constraint:        newConstraint("Foo", "ph", "deny", t),
		EnforcementAction: "deny",
	}
	resWarn := &rtypes.Result{
		Msg:               "test",
		Constraint:        newConstraint("Foo", "ph", "warn", t),
		EnforcementAction: "warn",
	}
	resRandom := &rtypes.Result{
		Msg:               "test",
		Constraint:        newConstraint("Foo", "ph", "random", t),
		EnforcementAction: "random",
	}

	tc := []struct {
		Name                 string
		Result               []*rtypes.Result
		ExpectedDenyMsgCount int
		ExpectedWarnMsgCount int
	}{
		{
			Name: "Only One Dry Run",
			Result: []*rtypes.Result{
				resDryRun,
			},
			ExpectedDenyMsgCount: 0,
			ExpectedWarnMsgCount: 0,
		},
		{
			Name: "Only One Deny",
			Result: []*rtypes.Result{
				resDeny,
			},
			ExpectedDenyMsgCount: 1,
			ExpectedWarnMsgCount: 0,
		},
		{
			Name: "Only One Warn",
			Result: []*rtypes.Result{
				resWarn,
			},
			ExpectedDenyMsgCount: 0,
			ExpectedWarnMsgCount: 1,
		},
		{
			Name: "One Dry Run and One Deny",
			Result: []*rtypes.Result{
				resDryRun,
				resDeny,
			},
			ExpectedDenyMsgCount: 1,
			ExpectedWarnMsgCount: 0,
		},
		{
			Name: "One Dry Run, One Deny, One Warn",
			Result: []*rtypes.Result{
				resDryRun,
				resDeny,
				resWarn,
			},
			ExpectedDenyMsgCount: 1,
			ExpectedWarnMsgCount: 1,
		},
		{
			Name: "Two Deny",
			Result: []*rtypes.Result{
				resDeny,
				resDeny,
			},
			ExpectedDenyMsgCount: 2,
			ExpectedWarnMsgCount: 0,
		},
		{
			Name: "Two Warn",
			Result: []*rtypes.Result{
				resWarn,
				resWarn,
			},
			ExpectedDenyMsgCount: 0,
			ExpectedWarnMsgCount: 2,
		},
		{
			Name: "Two Dry Run",
			Result: []*rtypes.Result{
				resDryRun,
				resDryRun,
			},
			ExpectedDenyMsgCount: 0,
			ExpectedWarnMsgCount: 0,
		},
		{
			Name: "Random EnforcementAction",
			Result: []*rtypes.Result{
				resRandom,
			},
			ExpectedDenyMsgCount: 0,
			ExpectedWarnMsgCount: 0,
		},
	}

	for _, tt := range tc {
		maxThreads := -1
		testFn := func(t *testing.T) {
			opa, err := makeOpaClient()
			if err != nil {
				t.Fatalf("Could not initialize OPA: %s", err)
			}
			handler := validationHandler{
				opa:             opa,
				expansionSystem: expansion.NewSystem(mutation.NewSystem(mutation.SystemOpts{})),
				webhookHandler:  webhookHandler{},
				log:             log,
			}
			if maxThreads > 0 {
				handler.semaphore = make(chan struct{}, maxThreads)
			}
			review := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind: metav1.GroupVersionKind{
						Group:   "",
						Version: "v1",
						Kind:    "Namespace",
					},
					Object: runtime.RawExtension{
						Raw: []byte(`{"apiVersion": "v1", "kind": "Namespace"}`),
					},
				},
			}
			denyMsgs, warnMsgs, _ := handler.processValidationResults(tt.Result, review)
			if len(denyMsgs) != tt.ExpectedDenyMsgCount {
				t.Errorf("denyMsgs: expected count = %d; actual count = %d", tt.ExpectedDenyMsgCount, len(denyMsgs))
			}
			if len(warnMsgs) != tt.ExpectedWarnMsgCount {
				t.Errorf("warnMsgs: expected count = %d; actual count = %d", tt.ExpectedWarnMsgCount, len(warnMsgs))
			}
		}
		t.Run(tt.Name, testFn)

		maxThreads = 1
		t.Run(tt.Name+withMaxThreads, testFn)
	}
}

func TestValidateConfigResource(t *testing.T) {
	tc := []struct {
		name      string
		rName     string
		deleteOp  bool
		expectErr bool
	}{
		{
			name:      "Wrong name",
			rName:     "FooBar",
			expectErr: true,
		},
		{
			name:  "Correct name",
			rName: "config",
		},
		{
			name:     "Delete operation with no name",
			deleteOp: true,
		},
		{
			name:      "Delete operation with name",
			deleteOp:  true,
			rName:     "abc",
			expectErr: true,
		},
	}

	for _, tt := range tc {
		t.Run(tt.name, func(t *testing.T) {
			handler := validationHandler{log: log}
			req := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Name: tt.rName,
					Kind: metav1.GroupVersionKind(v1alpha1.GroupVersion.WithKind("Config")),
				},
			}
			if tt.deleteOp {
				req.Operation = admissionv1.Delete
			}

			_, err := handler.validateGatekeeperResources(context.Background(), req)

			if tt.expectErr && err == nil {
				t.Errorf("Expected error but received nil")
			}
			if !tt.expectErr && err != nil {
				t.Errorf("Did not expect error but received: %v", err)
			}
		})
	}
}

func TestValidateProvider(t *testing.T) {
	tests := []struct {
		name     string
		provider *externadatav1alpha1.Provider
		want     bool
		wantErr  bool
	}{
		{
			name:     "valid provider",
			provider: validProvider(),
			want:     false,
			wantErr:  false,
		},
		{
			name: "invalid provider",
			provider: func() *externadatav1alpha1.Provider {
				return &externadatav1alpha1.Provider{}
			}(),
			want:    false,
			wantErr: true,
		},
		{
			name: "provider with no CA",
			provider: func() *externadatav1alpha1.Provider {
				p := validProvider()
				p.Spec.CABundle = ""
				return p
			}(),
			want:    true,
			wantErr: true,
		},
		{
			name: "provider with big name",
			provider: func() *externadatav1alpha1.Provider {
				p := validProvider()
				p.Name = "abignameabignameabignameabignameabignameabignameabignameabigname"
				return p
			}(),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &validationHandler{log: log}
			b, err := convertToRawExtension(tt.provider)
			require.NoError(t, err)

			req := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Kind:   metav1.GroupVersionKind(externadatav1alpha1.SchemeGroupVersion.WithKind("Provider")),
					Object: *b,
					Name:   tt.provider.Name,
				},
			}
			got, err := h.validateGatekeeperResources(context.Background(), req)
			if (err != nil) != tt.wantErr {
				t.Errorf("validationHandler.validateGatekeeperResources() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("validationHandler.validateGatekeeperResources() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetReqObject(t *testing.T) {
	tests := []struct {
		name           string
		operation      admissionv1.Operation
		objectRaw      []byte
		oldObjectRaw   []byte
		expectedOutput []byte
	}{
		{
			name:           "Create operation",
			operation:      admissionv1.Create,
			objectRaw:      []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "test-pod"}}`),
			oldObjectRaw:   nil,
			expectedOutput: []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "test-pod"}}`),
		},
		{
			name:           "Update operation",
			operation:      admissionv1.Update,
			objectRaw:      []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "updated-pod"}}`),
			oldObjectRaw:   nil,
			expectedOutput: []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "updated-pod"}}`),
		},
		{
			name:           "Delete operation",
			operation:      admissionv1.Delete,
			objectRaw:      nil,
			oldObjectRaw:   []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "deleted-pod"}}`),
			expectedOutput: []byte(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "deleted-pod"}}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: tt.operation,
					Object:    runtime.RawExtension{Raw: tt.objectRaw},
					OldObject: runtime.RawExtension{Raw: tt.oldObjectRaw},
				},
			}

			result := getReqObject(req)
			if !bytes.Equal(result, tt.expectedOutput) {
				t.Errorf("getAnyObject() = %s, want %s", string(result), string(tt.expectedOutput))
			}
		})
	}
}

func TestAppendValidationWebhookIfEnabled(t *testing.T) {
	originalVwhName := VwhName
	originalAdditionalVwhNames := AdditionalVwhNamesToRotateCerts
	t.Cleanup(func() {
		VwhName = originalVwhName
		AdditionalVwhNamesToRotateCerts = originalAdditionalVwhNames
	})
	tests := []struct {
		name               string
		vwhName            string
		additionalVwhNames string
		input              []rotator.WebhookInfo
		expectedWebhooks   []rotator.WebhookInfo
	}{
		{
			name:               "adding to empty list",
			vwhName:            "test-validation-webhook",
			additionalVwhNames: "additional-validation-webhook-1,additional-validation-webhook-2",
			input:              []rotator.WebhookInfo{},
			expectedWebhooks: []rotator.WebhookInfo{
				// default webhook info type is validating
				{Name: "test-validation-webhook"},
				{Name: "additional-validation-webhook-1"},
				{Name: "additional-validation-webhook-2"},
			},
		},
		{
			name:               "adding only one webhook",
			vwhName:            "test-validation-webhook",
			additionalVwhNames: "",
			input:              []rotator.WebhookInfo{},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "test-validation-webhook"},
			},
		},
		{
			name:               "adding to existing webhooks",
			vwhName:            "test-validation-webhook",
			additionalVwhNames: "additional-validation-webhook-1,additional-validation-webhook-2",
			input: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
			},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
				{Name: "test-validation-webhook"},
				{Name: "additional-validation-webhook-1"},
				{Name: "additional-validation-webhook-2"},
			},
		},
		{
			name:               "deduplicate vwhName and additionalVwhNames",
			vwhName:            "test-validation-webhook",
			additionalVwhNames: "test-validation-webhook,additional-validation-webhook-1,additional-validation-webhook-2",
			input: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
			},
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "existing-webhook"},
				{Name: "test-validation-webhook"},
				{Name: "additional-validation-webhook-1"},
				{Name: "additional-validation-webhook-2"},
			},
		},
		{
			name:             "empty primary name preserves existing webhooks",
			input:            []rotator.WebhookInfo{{Name: "existing-mutation-webhook", Type: rotator.Mutating}},
			expectedWebhooks: []rotator.WebhookInfo{{Name: "existing-mutation-webhook", Type: rotator.Mutating}},
		},
		{
			name:               "empty primary name retains additional webhooks",
			additionalVwhNames: "additional-validation-webhook-1,,additional-validation-webhook-2,",
			expectedWebhooks: []rotator.WebhookInfo{
				{Name: "additional-validation-webhook-1"},
				{Name: "additional-validation-webhook-2"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			VwhName = &tt.vwhName
			AdditionalVwhNamesToRotateCerts = &tt.additionalVwhNames
			actualWebhooks := AppendValidationWebhookIfEnabled(tt.input)
			require.Equal(t, tt.expectedWebhooks, actualWebhooks)
		})
	}
}

// converts runtime.Object to runtime.RawExtension.
func convertToRawExtension(obj runtime.Object) (*runtime.RawExtension, error) {
	re := &runtime.RawExtension{}
	b, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	re.Raw = b
	return re, nil
}
