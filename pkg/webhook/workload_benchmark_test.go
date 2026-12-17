package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	"github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	mutationsunversioned "github.com/open-policy-agent/gatekeeper/v3/apis/mutations/unversioned"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel"
	celSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/match"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/wildcard"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The workload in this file follows the CAPZ admission study: eight templates
// with one Constraint each, two AssignMetadata mutators, and equal shares of
// Pod, Service, Sandbox and SandboxClaim CREATE requests in one namespace.
// Every twentieth request is a privileged Pod that has to be denied.

const (
	workloadNamespace    = "phase1"
	workloadDenial       = "privileged-benchmark-denied"
	workloadSandboxGroup = "agents.x-k8s.io"
	workloadClaimGroup   = "extensions.agents.x-k8s.io"
	workloadMarker       = "phase1mutated"
)

type workloadRule struct {
	kind  string
	rego  string
	cel   string
	msg   string
	group string
	match string
}

const (
	workloadTenantRego = `not input.review.object.metadata.labels.tenant == "test"`
	workloadTenantCEL  = `has(object.metadata.labels) && 'tenant' in object.metadata.labels && object.metadata.labels.tenant == 'test'`
)

var workloadRules = []workloadRule{
	{"BenchRule0", `input.review.object.spec.containers[_].securityContext.privileged == true`, `object.spec.containers.all(c, !c.securityContext.privileged)`, workloadDenial, "", "Pod"},
	{"BenchRule1", `input.review.object.spec.clusterIP != "None"`, `object.spec.clusterIP == 'None'`, "phase1-rule-1", "", "Service"},
	{"BenchRule2", `c := input.review.object.spec.podTemplate.spec.containers[_]; not startswith(c.image, "registry.k8s.io/")`, `object.spec.podTemplate.spec.containers.all(c, c.image.startsWith('registry.k8s.io/'))`, "phase1-rule-2", workloadSandboxGroup, "Sandbox"},
	{"BenchRule3", `input.review.object.spec.warmPoolRef.name != "pool"`, `object.spec.warmPoolRef.name == 'pool'`, "phase1-rule-3", workloadClaimGroup, "SandboxClaim"},
	{"BenchRule4", workloadTenantRego, workloadTenantCEL, "phase1-rule-4", "", "Pod"},
	{"BenchRule5", workloadTenantRego, workloadTenantCEL, "phase1-rule-5", "", "Service"},
	{"BenchRule6", workloadTenantRego, workloadTenantCEL, "phase1-rule-6", workloadSandboxGroup, "Sandbox"},
	{"BenchRule7", workloadTenantRego, workloadTenantCEL, "phase1-rule-7", workloadClaimGroup, "SandboxClaim"},
}

// workloadConstraintMetadata is what the constraint controller keeps of a
// Constraint created with kubectl apply and updated by an audit: everything
// but the status.
func workloadConstraintMetadata(kind, name, group, match string) map[string]any {
	applied := fmt.Sprintf(`{"apiVersion":"constraints.gatekeeper.sh/v1beta1","kind":%q,"metadata":{"annotations":{},"name":%q},"spec":{"enforcementAction":"deny","match":{"kinds":[{"apiGroups":[%q],"kinds":[%q]}],"namespaces":[%q]}}}`+"\n", kind, name, group, match, workloadNamespace)
	return map[string]any{
		"name": name, "uid": "5b4a0de1-9cf8-4a6b-9a4c-7a1ad0f2c0aa", "resourceVersion": "184467", "generation": int64(1),
		"creationTimestamp": "2026-12-15T15:20:41Z",
		"annotations":       map[string]any{"kubectl.kubernetes.io/last-applied-configuration": applied},
		"managedFields": []any{
			map[string]any{
				"manager": "kubectl-client-side-apply", "operation": "Update", "apiVersion": "constraints.gatekeeper.sh/v1beta1", "time": "2026-12-15T15:20:41Z", "fieldsType": "FieldsV1",
				"fieldsV1": map[string]any{
					"f:metadata": map[string]any{"f:annotations": map[string]any{".": map[string]any{}, "f:kubectl.kubernetes.io/last-applied-configuration": map[string]any{}}},
					"f:spec":     map[string]any{".": map[string]any{}, "f:enforcementAction": map[string]any{}, "f:match": map[string]any{".": map[string]any{}, "f:kinds": map[string]any{}, "f:namespaces": map[string]any{}}},
				},
			},
			map[string]any{
				"manager": "gatekeeper", "operation": "Update", "apiVersion": "constraints.gatekeeper.sh/v1beta1", "time": "2026-12-15T15:21:58Z", "fieldsType": "FieldsV1", "subresource": "status",
				"fieldsV1": map[string]any{"f:status": map[string]any{".": map[string]any{}, "f:auditTimestamp": map[string]any{}, "f:byPod": map[string]any{}, "f:totalViolations": map[string]any{}}},
			},
		},
	}
}

func workloadClient(tb testing.TB, cel bool) *constraintclient.Client {
	tb.Helper()
	celDriver, err := k8scel.New()
	if err != nil {
		tb.Fatal(err)
	}
	regoDriver, err := rego.New(rego.Tracing(false))
	if err != nil {
		tb.Fatal(err)
	}
	// Both drivers are registered by default, in this order.
	client, err := constraintclient.NewClient(
		constraintclient.Targets(&target.K8sValidationTarget{}),
		constraintclient.Driver(celDriver), constraintclient.Driver(regoDriver),
		constraintclient.EnforcementPoints(util.WebhookEnforcementPoint),
	)
	if err != nil {
		tb.Fatal(err)
	}
	for _, rule := range workloadRules {
		template := &templates.ConstraintTemplate{}
		template.SetName(strings.ToLower(rule.kind))
		template.Spec.CRD.Spec.Names.Kind = rule.kind
		code := templates.Code{Engine: "Rego", Source: &templates.Anything{Value: map[string]any{
			"rego": fmt.Sprintf("package phase1\nviolation[{\"msg\": %q}] { %s }", rule.msg, rule.rego),
		}}}
		if cel {
			code = templates.Code{Engine: celSchema.Name, Source: &templates.Anything{Value: (&celSchema.Source{
				FailurePolicy: ptr.To("Fail"),
				GenerateVAP:   ptr.To(true),
				Validations:   []celSchema.Validation{{Expression: rule.cel, Message: rule.msg}},
			}).MustToUnstructured()}}
		}
		template.Spec.Targets = []templates.Target{{Target: target.Name, Code: []templates.Code{code}}}
		if _, err := client.AddTemplate(tb.Context(), template); err != nil {
			tb.Fatal(err)
		}
		constraint := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "constraints.gatekeeper.sh/v1beta1",
			"kind":       rule.kind,
			"metadata":   workloadConstraintMetadata(rule.kind, "rule"+rule.kind[len(rule.kind)-1:], rule.group, rule.match),
			"spec": map[string]any{"enforcementAction": "deny", "match": map[string]any{
				"namespaces": []any{workloadNamespace},
				"kinds":      []any{map[string]any{"apiGroups": []any{rule.group}, "kinds": []any{rule.match}}},
			}},
		}}
		if _, err := client.AddConstraint(tb.Context(), constraint); err != nil {
			tb.Fatal(err)
		}
	}
	return client
}

func workloadMutationSystem(tb testing.TB) *mutation.System {
	tb.Helper()
	system := mutation.NewSystem(mutation.SystemOpts{})
	for i, kind := range []string{"Pod", "Service"} {
		mutator, err := mutators.MutatorForAssignMetadata(&mutationsunversioned.AssignMetadata{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("phase1-mutation%d", i)},
			Spec: mutationsunversioned.AssignMetadataSpec{
				Match: match.Match{
					Kinds:      []match.Kinds{{APIGroups: []string{""}, Kinds: []string{kind}}},
					Namespaces: []wildcard.Wildcard{workloadNamespace},
				},
				Location:   "metadata.labels." + workloadMarker,
				Parameters: mutationsunversioned.MetadataParameters{Assign: makeValue("phase1-mutated")},
			},
		})
		if err != nil {
			tb.Fatal(err)
		}
		if err := system.Upsert(mutator); err != nil {
			tb.Fatal(err)
		}
	}
	return system
}

type workloadRequest struct {
	kind   string
	denied bool
	// mutate and validate are the AdmissionReview bodies the API server sends.
	// Validation sees the object after mutation.
	mutate   []byte
	validate []byte
}

func workloadObject(i int) (kind metav1.GroupVersionKind, resource string, object map[string]any, privileged bool) {
	name := fmt.Sprintf("trial-%07d", i)
	privileged = (i+1)%20 == 0
	labels := map[string]any{"app": "sandbox", "tenant": "test", "sandbox": name}
	metadata := map[string]any{
		"name": name, "namespace": workloadNamespace, "labels": labels,
		"creationTimestamp": nil,
		"managedFields": []any{map[string]any{
			"manager": "load", "operation": "Update", "apiVersion": "v1", "time": "2026-12-15T15:21:58Z", "fieldsType": "FieldsV1",
			"fieldsV1": map[string]any{
				"f:metadata": map[string]any{"f:labels": map[string]any{".": map[string]any{}, "f:app": map[string]any{}, "f:sandbox": map[string]any{}, "f:tenant": map[string]any{}}},
				"f:spec":     map[string]any{"f:restartPolicy": map[string]any{}, "f:schedulingGates": map[string]any{".": map[string]any{}}},
			},
		}},
	}
	podSpec := map[string]any{
		"containers": []any{map[string]any{
			"name": "main", "image": "registry.k8s.io/pause:3.10",
			"securityContext":          map[string]any{"privileged": privileged, "allowPrivilegeEscalation": privileged},
			"resources":                map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
			"terminationMessagePath":   "/dev/termination-log",
			"terminationMessagePolicy": "File",
			"imagePullPolicy":          "IfNotPresent",
			"volumeMounts":             []any{map[string]any{"name": "kube-api-access-x7k2p", "readOnly": true, "mountPath": "/var/run/secrets/kubernetes.io/serviceaccount"}},
		}},
		"volumes": []any{map[string]any{"name": "kube-api-access-x7k2p", "projected": map[string]any{"defaultMode": 420, "sources": []any{
			map[string]any{"serviceAccountToken": map[string]any{"expirationSeconds": 3607, "path": "token"}},
			map[string]any{"configMap": map[string]any{"name": "kube-root-ca.crt", "items": []any{map[string]any{"key": "ca.crt", "path": "ca.crt"}}}},
			map[string]any{"downwardAPI": map[string]any{"items": []any{map[string]any{"path": "namespace", "fieldRef": map[string]any{"apiVersion": "v1", "fieldPath": "metadata.namespace"}}}}},
		}}}},
		"schedulingGates":               []any{map[string]any{"name": "bench.example.com/hold"}},
		"restartPolicy":                 "Never",
		"terminationGracePeriodSeconds": 30,
		"dnsPolicy":                     "ClusterFirst",
		"serviceAccountName":            "default",
		"serviceAccount":                "default",
		"securityContext":               map[string]any{},
		"schedulerName":                 "default-scheduler",
		"tolerations": []any{
			map[string]any{"key": "node.kubernetes.io/not-ready", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 300},
			map[string]any{"key": "node.kubernetes.io/unreachable", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": 300},
		},
		"priority": 0, "enableServiceLinks": true, "preemptionPolicy": "PreemptLowerPriority",
	}
	switch {
	case privileged || i%4 == 3:
		return metav1.GroupVersionKind{Version: "v1", Kind: "Pod"}, "pods", map[string]any{
			"apiVersion": "v1", "kind": "Pod", "metadata": metadata, "spec": podSpec, "status": map[string]any{"phase": "Pending", "qosClass": "Burstable"},
		}, privileged
	case i%4 == 2:
		return metav1.GroupVersionKind{Version: "v1", Kind: "Service"}, "services", map[string]any{
			"apiVersion": "v1", "kind": "Service", "metadata": metadata, "status": map[string]any{"loadBalancer": map[string]any{}},
			"spec": map[string]any{
				"clusterIP": "None", "clusterIPs": []any{"None"}, "selector": map[string]any{"sandbox": name},
				"ports": []any{map[string]any{"name": "http", "protocol": "TCP", "port": 80, "targetPort": 8080}},
				"type":  "ClusterIP", "sessionAffinity": "None", "ipFamilies": []any{"IPv4"}, "ipFamilyPolicy": "SingleStack", "internalTrafficPolicy": "Cluster",
			},
		}, false
	case i%4 == 1:
		return metav1.GroupVersionKind{Group: workloadSandboxGroup, Version: "v1beta1", Kind: "Sandbox"}, "sandboxes", map[string]any{
			"apiVersion": workloadSandboxGroup + "/v1beta1", "kind": "Sandbox", "metadata": metadata,
			"spec": map[string]any{"podTemplate": map[string]any{"metadata": map[string]any{"labels": labels}, "spec": map[string]any{
				"containers": []any{map[string]any{
					"name": "main", "image": "registry.k8s.io/pause:3.10",
					"securityContext": map[string]any{"privileged": false, "allowPrivilegeEscalation": false},
					"resources":       map[string]any{"requests": map[string]any{"cpu": "10m", "memory": "16Mi"}},
				}},
				"schedulingGates": []any{map[string]any{"name": "bench.example.com/hold"}}, "restartPolicy": "Never",
			}}},
		}, false
	default:
		return metav1.GroupVersionKind{Group: workloadClaimGroup, Version: "v1beta1", Kind: "SandboxClaim"}, "sandboxclaims", map[string]any{
			"apiVersion": workloadClaimGroup + "/v1beta1", "kind": "SandboxClaim", "metadata": metadata,
			"spec": map[string]any{"warmPoolRef": map[string]any{"name": "pool"}},
		}, false
	}
}

func workloadReview(tb testing.TB, i int, kind metav1.GroupVersionKind, resource string, object map[string]any) []byte {
	tb.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		tb.Fatal(err)
	}
	gvr := metav1.GroupVersionResource{Group: kind.Group, Version: kind.Version, Resource: resource}
	review := admissionv1.AdmissionReview{
		TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
		Request: &admissionv1.AdmissionRequest{
			UID:  "0b8a3e44-9a3f-4e1c-8f45-000000000000",
			Kind: kind, Resource: gvr, RequestKind: &kind, RequestResource: &gvr,
			Name: fmt.Sprintf("trial-%07d", i), Namespace: workloadNamespace, Operation: admissionv1.Create,
			DryRun: ptr.To(true),
		},
	}
	review.Request.UserInfo.Username = "phase1-load"
	review.Request.UserInfo.Groups = []string{"system:authenticated"}
	review.Request.Object.Raw = raw
	review.Request.Options.Raw = []byte(`{"kind":"CreateOptions","apiVersion":"meta.k8s.io/v1","dryRun":["All"]}`)
	body, err := json.Marshal(review)
	if err != nil {
		tb.Fatal(err)
	}
	return body
}

func workloadRequests(tb testing.TB, n, extraLabels int) []workloadRequest {
	tb.Helper()
	requests := make([]workloadRequest, n)
	for i := range requests {
		kind, resource, object, privileged := workloadObject(i)
		for j := range extraLabels {
			key := fmt.Sprintf("example.org/label-%d", j)
			if err := unstructured.SetNestedField(object, fmt.Sprintf("value-%d", j), "metadata", "labels", key); err != nil {
				tb.Fatal(err)
			}
		}
		requests[i] = workloadRequest{kind: kind.Kind, denied: privileged, mutate: workloadReview(tb, i, kind, resource, object)}
		if kind.Kind == "Pod" || kind.Kind == "Service" {
			if err := unstructured.SetNestedField(object, "phase1-mutated", "metadata", "labels", workloadMarker); err != nil {
				tb.Fatal(err)
			}
		}
		requests[i].validate = workloadReview(tb, i, kind, resource, object)
	}
	return requests
}

func serveReview(tb testing.TB, webhook http.Handler, body []byte) *admissionv1.AdmissionResponse {
	request := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	webhook.ServeHTTP(recorder, request)
	review := admissionv1.AdmissionReview{}
	if err := json.Unmarshal(recorder.Body.Bytes(), &review); err != nil || review.Response == nil {
		tb.Fatal(recorder.Body.String(), err)
	}
	return review.Response
}

type workloadNamespaces struct{ nsGetter }

func (f *workloadNamespaces) Get(ctx context.Context, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
	if err := f.nsGetter.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	if ns, ok := obj.(*corev1.Namespace); ok {
		ns.UID = "2eeac43a-cf3e-48a6-99a1-9f43189478f0"
		ns.ResourceVersion = "2537"
		ns.Labels = map[string]string{corev1.LabelMetadataName: key.Name}
		ns.Spec.Finalizers = []corev1.FinalizerName{corev1.FinalizerKubernetes}
		ns.Status.Phase = corev1.NamespaceActive
	}
	return nil
}

func workloadWebhooks(tb testing.TB, cel bool) (mutate, validate http.Handler) {
	tb.Helper()
	return workloadWebhooksForClient(tb, workloadClient(tb, cel))
}

func workloadWebhooksForClient(tb testing.TB, client *constraintclient.Client) (mutate, validate http.Handler) {
	tb.Helper()
	system := workloadMutationSystem(tb)
	base := webhookHandler{injectedConfig: &v1alpha1.Config{}, client: &workloadNamespaces{}, processExcluder: process.New()}
	mutate = &admission.Webhook{Handler: &mutationHandler{webhookHandler: base, mutationSystem: system}}
	validate = &admission.Webhook{Handler: &validationHandler{
		opa:             client,
		mutationSystem:  system,
		expansionSystem: expansion.NewSystem(system),
		webhookHandler:  base,
		log:             log,
		semaphore:       make(chan struct{}, 8),
	}}
	return mutate, validate
}

func checkWorkloadMutation(tb testing.TB, request *workloadRequest, response *admissionv1.AdmissionResponse) {
	want := request.kind == "Pod" || request.kind == "Service"
	got := bytes.Contains(response.Patch, []byte(workloadMarker))
	if !response.Allowed || got != want || (!want && len(response.Patch) != 0) {
		tb.Fatalf("%s mutation: allowed %v, patch %s", request.kind, response.Allowed, response.Patch)
	}
}

func checkWorkloadValidation(tb testing.TB, request *workloadRequest, response *admissionv1.AdmissionResponse) {
	if response.Allowed == request.denied || (request.denied && !strings.Contains(response.Result.Message, workloadDenial)) {
		tb.Fatalf("%s validation: allowed %v, want denied %v: %v", request.kind, response.Allowed, request.denied, response.Result)
	}
}

func TestWorkloadAdmission(t *testing.T) {
	requests := workloadRequests(t, 400, 0)
	for _, engine := range []string{"rego", "cel"} {
		t.Run(engine, func(t *testing.T) {
			mutate, validate := workloadWebhooks(t, engine == "cel")
			denied, mutated := 0, 0
			for i := range requests {
				response := serveReview(t, mutate, requests[i].mutate)
				checkWorkloadMutation(t, &requests[i], response)
				if len(response.Patch) > 0 {
					mutated++
				}
				response = serveReview(t, validate, requests[i].validate)
				checkWorkloadValidation(t, &requests[i], response)
				if !response.Allowed {
					denied++
				}
			}
			if denied != 20 || mutated != 200 {
				t.Errorf("denied %d and mutated %d of 400 requests, want 20 and 200", denied, mutated)
			}
		})
	}
}

// BenchmarkWorkloadAdmission measures Gatekeeper's share of one request:
// decoding the AdmissionReview, the handler and encoding the response.
func BenchmarkWorkloadAdmission(b *testing.B) {
	requests := workloadRequests(b, 400, 0)
	for _, engine := range []string{"rego", "cel"} {
		mutate, validate := workloadWebhooks(b, engine == "cel")
		b.Run("mutation/"+engine, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				request := &requests[i%len(requests)]
				i++
				checkWorkloadMutation(b, request, serveReview(b, mutate, request.mutate))
			}
		})
		b.Run("validation/"+engine, func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				request := &requests[i%len(requests)]
				i++
				checkWorkloadValidation(b, request, serveReview(b, validate, request.validate))
			}
		})
	}
}

// Add one exact label selector per sandbox and kind. Each request matches
// one extra constraint, in addition to the two existing rules for its kind.
func labelValidationWebhook(tb testing.TB, perKind int) http.Handler {
	tb.Helper()
	c := workloadClient(tb, false)
	for j, rule := range workloadRules[:4] {
		for i := range perKind {
			// workloadObject cycles through the first four rules in reverse.
			value := fmt.Sprintf("trial-%07d", 4*i+3-j)
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "constraints.gatekeeper.sh/v1beta1",
				"kind":       rule.kind,
				"metadata":   map[string]any{"name": fmt.Sprintf("extra-%d-%d", j, i)},
				"spec": map[string]any{"enforcementAction": "deny", "match": map[string]any{
					"kinds":         []any{map[string]any{"apiGroups": []any{rule.group}, "kinds": []any{rule.match}}},
					"labelSelector": map[string]any{"matchLabels": map[string]any{"sandbox": value}},
				}},
			}}
			if _, err := c.AddConstraint(tb.Context(), u); err != nil {
				tb.Fatal(err)
			}
		}
	}
	_, validate := workloadWebhooksForClient(tb, c)
	return validate
}

func BenchmarkWorkloadLabelSelectors(b *testing.B) {
	for _, tc := range []struct{ perKind, extraLabels int }{{250, 0}, {1000, 0}, {2000, 0}, {1000, 20}} {
		b.Run(fmt.Sprintf("perKind=%d/extraLabels=%d", tc.perKind, tc.extraLabels), func(b *testing.B) {
			reqs := workloadRequests(b, 400, tc.extraLabels)
			validate := labelValidationWebhook(b, tc.perKind)
			check := func(i int) {
				req := &reqs[i]
				resp := serveReview(b, validate, req.validate)
				checkWorkloadValidation(b, req, resp)
				if req.denied {
					msg := resp.Result.Message
					if !strings.Contains(msg, "[rule0]") || strings.Count(msg, "[extra-") != 1 || !strings.Contains(msg, fmt.Sprintf("[extra-0-%d]", i/4)) {
						b.Fatalf("wrong denials for request %d: %s", i, msg)
					}
				}
			}
			for i := range reqs {
				check(i)
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				check(i % len(reqs))
				i++
			}
		})
	}
}
