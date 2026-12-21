package audit

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-policy-agent/gatekeeper/v3/apis"
	configv1alpha1 "github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/wildcard"
	"github.com/open-policy-agent/gatekeeper/v3/test/testutils"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	controllerconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	staticTenant      = "tenant"
	testAPIServerName = "kube-apiserver"
)

var widgetGVK = schema.GroupVersionKind{Group: "audit.example.com", Version: "v1", Kind: "Widget"}

// apiCalls counts what the audit asks of the API server for the two kinds
// under test. Bytes are those actually read from the response bodies.
type apiCalls struct {
	http.RoundTripper
	pages, probes, watches, bytes atomic.Int64
}

type apiCallTotals struct{ pages, probes, watches, bytes int64 }

func (c *apiCalls) take() apiCallTotals {
	return apiCallTotals{c.pages.Swap(0), c.probes.Swap(0), c.watches.Swap(0), c.bytes.Swap(0)}
}

type countedBody struct {
	io.ReadCloser
	read *atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.read.Add(int64(n))
	return n, err
}

func (c *apiCalls) RoundTrip(req *http.Request) (*http.Response, error) {
	collection := req.Method == http.MethodGet &&
		(strings.HasSuffix(req.URL.Path, "/configmaps") || strings.HasSuffix(req.URL.Path, "/widgets"))
	if !collection {
		return c.RoundTripper.RoundTrip(req)
	}
	query := req.URL.Query()
	watching := query.Get("watch") == "true"
	switch {
	case watching:
		c.watches.Add(1)
	case query.Get("limit") == "1":
		c.probes.Add(1)
	default:
		c.pages.Add(1)
	}
	resp, err := c.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &countedBody{resp.Body, &c.bytes}
	return resp, nil
}

// staticKindsFixture audits ConfigMaps and a custom resource on a real API
// server with a policy that passes unless an object or its namespace opts in.
type staticKindsFixture struct {
	mgr        manager.Manager
	deps       *Dependencies
	client     client.Client
	calls      *apiCalls
	constraint *unstructured.Unstructured
	ctx        context.Context
}

func newStaticKindsFixture(t *testing.T, objects, payload, widgetPayload int) *staticKindsFixture {
	t.Helper()
	restore := setAuditGlobalsForReviewTest(t)
	oldMatch, oldChunk, oldCache, oldTrigger := *auditMatchKindOnly, *auditChunkSize, *auditFromCache, *enableAuditTrigger
	t.Cleanup(func() {
		restore()
		*auditMatchKindOnly, *auditChunkSize, *auditFromCache, *enableAuditTrigger = oldMatch, oldChunk, oldCache, oldTrigger
	})
	*apiCacheDir, *auditMatchKindOnly, *auditChunkSize, *auditFromCache, *enableAuditTrigger = t.TempDir(), true, defaultListLimit, false, false

	testScheme := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(testScheme))
	require.NoError(t, apis.AddToScheme(testScheme))
	require.NoError(t, apiextensionsv1.AddToScheme(testScheme))
	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnv.Stop()) })
	cfg.QPS = -1
	ctx := context.Background()
	apiClient, err := client.New(cfg, client.Options{Scheme: testScheme})
	require.NoError(t, err)

	opa := testutils.SetupDataClient(t)
	template := fakes.DenyAllRegoTemplate()
	template.Name = "auditoptin"
	template.Spec.CRD.Spec.Names.Kind = "AuditOptIn"
	template.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"blocked"}] { input.review.namespaceObject.metadata.labels.blocked == "yes" }
violation[{"msg":"bad"}] { input.review.object.metadata.labels.bad == "yes" }
violation[{"msg":"mode"}] { input.review.object.spec.mode == "bad" }`}
	crd, err := opa.CreateCRD(ctx, template)
	require.NoError(t, err)
	versionedCRD := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, apiextensionsv1.Convert_apiextensions_CustomResourceDefinition_To_v1_CustomResourceDefinition(crd, versionedCRD, nil))
	require.NoError(t, apiClient.Create(ctx, versionedCRD))
	_, err = opa.AddTemplate(ctx, template)
	require.NoError(t, err)
	require.NoError(t, apiClient.Create(ctx, widgetCRD()))

	constraint := fakes.ConstraintFor("AuditOptIn")
	constraint.Object["spec"] = map[string]any{
		"enforcementAction": "dryrun",
		"match": map[string]any{"kinds": []any{
			map[string]any{"apiGroups": []any{""}, "kinds": []any{"ConfigMap"}},
			map[string]any{"apiGroups": []any{widgetGVK.Group}, "kinds": []any{widgetGVK.Kind}},
		}},
	}
	require.Eventually(t, func() bool { return apiClient.Create(ctx, constraint) == nil },
		10*time.Second, 50*time.Millisecond, "constraint CRD did not become available")
	_, err = opa.AddConstraint(ctx, constraint)
	require.NoError(t, err)

	require.NoError(t, apiClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticTenant}}))
	padding := strings.Repeat("x", widgetPayload)
	widget := func(name string) *unstructured.Unstructured {
		u := staticWidget(name, staticTenant)
		if padding != "" {
			u.SetAnnotations(map[string]string{"padding": padding})
		}
		return u
	}
	require.Eventually(t, func() bool { return apiClient.Create(ctx, widget("widget-0")) == nil },
		10*time.Second, 50*time.Millisecond, "widget CRD did not become available")
	data := strings.Repeat("x", payload)
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	for worker := range 16 {
		wg.Go(func() {
			for i := worker; i < objects; i += 16 {
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cm-%d", i), Namespace: staticTenant}, Data: map[string]string{"payload": data}}
				if err := apiClient.Create(ctx, cm); err != nil {
					failed.Store(&err)
				}
				if i == 0 {
					continue
				}
				if err := apiClient.Create(ctx, widget(fmt.Sprintf("widget-%d", i))); err != nil {
					failed.Store(&err)
				}
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		require.NoError(t, *err)
	}

	f := &staticKindsFixture{client: apiClient, constraint: constraint, calls: &apiCalls{}}
	managerConfig := rest.CopyConfig(cfg)
	managerConfig.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		f.calls.RoundTripper = rt
		return f.calls
	})
	skipNameValidation := true
	f.mgr, err = manager.New(managerConfig, manager.Options{
		Scheme:     testScheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: controllerconfig.Controller{SkipNameValidation: &skipNameValidation},
	})
	require.NoError(t, err)
	f.deps = &Dependencies{
		Client:          opa,
		ProcessExcluder: process.New(),
		ExpansionSystem: expansion.NewSystem(nil),
	}
	f.ctx = logf.IntoContext(ctx, log)
	return f
}

func widgetCRD() *apiextensionsv1.CustomResourceDefinition {
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "widgets." + widgetGVK.Group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: widgetGVK.Group,
			Scope: apiextensionsv1.NamespaceScoped,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Plural: "widgets", Singular: "widget", Kind: widgetGVK.Kind, ListKind: "WidgetList"},
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: widgetGVK.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{"spec": {
						Type:       "object",
						Properties: map[string]apiextensionsv1.JSONSchemaProps{"size": {Type: "integer"}},
					}},
				}},
			}},
		},
	}
}

func staticWidget(name, namespace string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"size": int64(1)}}}
	u.SetGroupVersionKind(widgetGVK)
	u.SetName(name)
	u.SetNamespace(namespace)
	return u
}

func (f *staticKindsFixture) totalViolations(t *testing.T) int64 {
	t.Helper()
	u := f.constraint.DeepCopy()
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKeyFromObject(u), u))
	total, _, err := unstructured.NestedInt64(u.Object, "status", "totalViolations")
	require.NoError(t, err)
	return total
}

// procCPU returns the CPU seconds consumed so far by this process, or by the
// envtest API server and etcd it started. It reads zero without /proc.
func procCPU(controlPlane bool) float64 {
	var ticks int64
	self := strconv.Itoa(os.Getpid())
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	for _, file := range stats {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		name, rest, ok := strings.Cut(string(raw), ") ")
		fields := strings.Fields(rest)
		if !ok || len(fields) < 13 {
			continue
		}
		pid, command, _ := strings.Cut(name, " (")
		if controlPlane {
			if fields[1] != self || (command != testAPIServerName && command != "etcd") {
				continue
			}
		} else if pid != self {
			continue
		}
		user, _ := strconv.ParseInt(fields[11], 10, 64)
		system, _ := strconv.ParseInt(fields[12], 10, 64)
		ticks += user + system
	}
	return float64(ticks) / 100
}

// TestAuditStaticKindLoad reports the API work of repeated audits over two
// large kinds. It only uses the audit entry point, so the same file measures
// any revision. AUDIT_LOAD_OBJECTS sets the objects per kind and
// AUDIT_LOAD_CHURN how many ConfigMaps change before each measured audit.
func TestAuditStaticKindLoad(t *testing.T) {
	objects, _ := strconv.Atoi(os.Getenv("AUDIT_LOAD_OBJECTS"))
	if objects == 0 {
		t.Skip("set AUDIT_LOAD_OBJECTS to measure")
	}
	churn, _ := strconv.Atoi(os.Getenv("AUDIT_LOAD_CHURN"))
	f := newStaticKindsFixture(t, objects, 2048, 0)
	am, err := New(f.mgr, f.deps)
	require.NoError(t, err)
	for round := range 9 {
		if round >= 3 {
			for i := range churn {
				cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cm-%d", (round*churn+i)%objects), Namespace: staticTenant}}
				require.NoError(t, f.client.Patch(f.ctx, cm, client.RawPatch("application/merge-patch+json", fmt.Appendf(nil, `{"data":{"round":"%d"}}`, round))))
			}
		}
		f.calls.take()
		start, own, server := time.Now(), procCPU(false), procCPU(true)
		require.NoError(t, am.audit(f.ctx))
		calls := f.calls.take()
		require.Zero(t, f.totalViolations(t))
		t.Logf("audit=%d objects=%d churn=%d seconds=%.2f list_pages=%d list_probes=%d watches=%d response_mib=%.2f audit_cpu_s=%.2f control_plane_cpu_s=%.2f",
			round+1, objects, churn, time.Since(start).Seconds(), calls.pages, calls.probes, calls.watches,
			float64(calls.bytes)/(1<<20), procCPU(false)-own, procCPU(true)-server)
	}
}

func TestAuditRechecksListedContent(t *testing.T) {
	const objects = 600
	f := newStaticKindsFixture(t, objects, 512, 512)
	am, err := New(f.mgr, f.deps)
	require.NoError(t, err)

	lastAudit := ""
	scan := func(violations int64) {
		t.Helper()
		f.calls.take()
		require.NoError(t, am.audit(f.ctx))
		calls := f.calls.take()
		require.Equal(t, int64(4), calls.pages)
		require.Zero(t, calls.watches)
		require.Zero(t, calls.probes)
		require.NotNil(t, am.passes)
		require.Equal(t, violations, f.totalViolations(t))
		u := f.constraint.DeepCopy()
		require.NoError(t, f.client.Get(f.ctx, client.ObjectKeyFromObject(u), u))
		timestamp, _, _ := unstructured.NestedString(u.Object, "status", "auditTimestamp")
		require.NotEqual(t, lastAudit, timestamp, "status was not published")
		lastAudit = timestamp
	}
	label := func(obj client.Object, key, value string) {
		t.Helper()
		patch := `{"metadata":{"labels":{"` + key + `":null}}}`
		if value != "" {
			patch = `{"metadata":{"labels":{"` + key + `":"` + value + `"}}}`
		}
		require.NoError(t, f.client.Patch(f.ctx, obj, client.RawPatch("application/merge-patch+json", []byte(patch))))
	}
	configMap := func(name, namespace string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	}

	scan(0)
	scan(0)
	require.GreaterOrEqual(t, am.passes.hits, 2*objects)

	// A change that violates the policy, then a fix and a deletion.
	label(configMap("cm-1", staticTenant), "bad", "yes")
	scan(1)
	label(configMap("cm-1", staticTenant), "bad", "")
	require.NoError(t, f.client.Delete(f.ctx, configMap("cm-2", staticTenant)))
	scan(0)

	// A policy change discards every earlier result.
	other := fakes.DenyAllRegoTemplate()
	other.Name = "auditother"
	other.Spec.CRD.Spec.Names.Kind = "AuditOther"
	_, err = f.deps.Client.AddTemplate(f.ctx, other)
	require.NoError(t, err)
	scan(0)

	// A namespace is an input to every review of its objects.
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticTenant}}
	label(tenant, "blocked", "yes")
	scan(2*objects - 1)
	label(tenant, "blocked", "")
	scan(0)

	// An excluded object was never reviewed. It must be once it is included.
	const hidden = "hidden"
	require.NoError(t, f.client.Create(f.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hidden}}))
	excluder := process.New()
	excluder.Add([]configv1alpha1.MatchEntry{{Processes: []string{"audit"}, ExcludedNamespaces: []wildcard.Wildcard{hidden}}})
	f.deps.ProcessExcluder.Replace(excluder)
	scan(0)
	bad := configMap("bad", hidden)
	bad.Labels = map[string]string{"bad": "yes"}
	require.NoError(t, f.client.Create(f.ctx, bad))
	scan(0)
	scan(0)
	f.deps.ProcessExcluder.Replace(process.New())
	scan(1)

	// A new schema default changes what the API server returns for stored
	// objects without changing any of them.
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Name: "widgets." + widgetGVK.Group}, crd))
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	spec.Properties["mode"] = apiextensionsv1.JSONSchemaProps{Type: "string", Default: &apiextensionsv1.JSON{Raw: []byte(`"bad"`)}}
	require.NoError(t, f.client.Update(f.ctx, crd))
	require.Eventually(t, func() bool {
		widget := staticWidget("widget-0", staticTenant)
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(widget), widget); err != nil {
			return false
		}
		mode, _, _ := unstructured.NestedString(widget.Object, "spec", "mode")
		return mode == "bad"
	}, 10*time.Second, 50*time.Millisecond, "schema default did not take effect")

	scan(1 + objects)
}
