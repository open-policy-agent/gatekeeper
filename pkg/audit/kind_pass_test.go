package audit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	configv1alpha1 "github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion/fixtures"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/wildcard"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// Run complete audits against a real API server. A full scan of the two
// kinds takes four LIST pages. A kind proven unchanged takes none.
func TestUnchangedKindsSkipLists(t *testing.T) {
	const objects = 600
	f := newStaticKindsFixture(t, objects, 8<<10, 8<<10)
	am, err := New(f.mgr, f.deps)
	require.NoError(t, err)
	configMaps := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	lastAudit := ""
	scan := func(pages int64, unchanged int, violations int64) {
		t.Helper()
		f.calls.take()
		require.NoError(t, am.audit(f.ctx))
		calls := f.calls.take()
		require.Equal(t, pages, calls.pages, "LIST pages")
		// Each skipped kind costs one single-object read and one short watch.
		require.GreaterOrEqual(t, calls.probes, int64(unchanged))
		require.GreaterOrEqual(t, calls.watches, int64(unchanged))
		require.NotNil(t, am.passes)
		require.Equal(t, unchanged, am.passes.unchanged, "unchanged kinds")
		require.Zero(t, f.calls.openWatches.Load(), "a watch outlived the audit")
		if violations >= 0 {
			require.Equal(t, violations, f.totalViolations(t))
		}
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

	// The first scan has nothing to compare with. The second records how
	// the kinds are served before it lists them. The audit's own status
	// writes advance the cluster, so later proofs need a real bookmark.
	scan(4, 0, 0)
	scan(4, 0, 0)
	scan(0, 2, 0)
	require.GreaterOrEqual(t, am.passes.hits, 2*objects)

	// A load balancer may route a new connection to a different server
	// before it advertises its identity lease. Force a new connection.
	utilnet.CloseIdleConnectionsFor(f.calls.RoundTripper)
	// Simulate the old connection already having been collected. The
	// first full LIST reconnects, the second establishes serving identity.
	for _, kind := range am.passes.kinds {
		kind.connection = (&listConnection{}).identity()
	}
	scan(4, 0, 0)
	scan(4, 0, 0)
	scan(0, 2, 0)

	// A change that violates the policy, then a fix and a deletion.
	label(configMap("cm-1", staticTenant), "bad", "yes")
	scan(2, 1, 1)
	label(configMap("cm-1", staticTenant), "bad", "")
	require.NoError(t, f.client.Delete(f.ctx, configMap("cm-2", staticTenant)))
	scan(2, 1, 0)

	// Another API server process may represent the same objects differently.
	otherServer := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: "apiserver-other", Namespace: metav1.NamespaceSystem, Labels: map[string]string{"apiserver.kubernetes.io/identity": testAPIServerName}},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To("apiserver-other_1"), LeaseDurationSeconds: ptr.To[int32](3600), RenewTime: ptr.To(metav1.NowMicro())},
	}
	require.NoError(t, f.client.Create(f.ctx, otherServer))
	scan(4, 0, 0)
	// No unique serving identity with the extra, anonymous host.
	scan(4, 0, 0)
	require.NoError(t, f.client.Delete(f.ctx, otherServer))
	scan(4, 0, 0)
	scan(0, 2, 0)

	// Without a watch there is no proof, and no error either.
	deny := func(req *http.Request) bool { return req.URL.Query().Get("watch") == "true" }
	f.calls.fail.Store(&deny)
	scan(4, 0, 0)
	f.calls.fail.Store(nil)
	// With a single lister the denial prevents later kinds from
	// recording their serving identity until the next ordinary LIST.
	ready := 0
	for _, kind := range am.passes.kinds {
		if kind.serving != "" {
			ready++
		}
	}
	require.Positive(t, ready)
	scan(int64(2*(2-ready)), ready, 0)
	scan(0, 2, 0)

	// A version the server no longer retains only affects its own kind.
	am.passes.kinds[configMaps].version = "1"
	scan(2, 1, 0)

	// A policy change discards every earlier result.
	other := fakes.DenyAllRegoTemplate()
	other.Name = "auditother"
	other.Spec.CRD.Spec.Names.Kind = "AuditOther"
	_, err = f.deps.Client.AddTemplate(f.ctx, other)
	require.NoError(t, err)
	scan(4, 0, 0)
	scan(4, 0, 0)
	scan(0, 2, 0)

	// A namespace is an input to every review of its objects.
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticTenant}}
	label(tenant, "blocked", "yes")
	scan(4, 0, 2*objects-1)
	label(tenant, "blocked", "")
	scan(4, 0, 0)

	// An excluded object was never reviewed. It must be once it is included.
	const hidden = "hidden"
	require.NoError(t, f.client.Create(f.ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: hidden}}))
	excluder := process.New()
	excluder.Add([]configv1alpha1.MatchEntry{{Processes: []string{"audit"}, ExcludedNamespaces: []wildcard.Wildcard{hidden}}})
	f.deps.ProcessExcluder.Replace(excluder)
	scan(4, 0, 0)
	bad := configMap("bad", hidden)
	bad.Labels = map[string]string{"bad": "yes"}
	require.NoError(t, f.client.Create(f.ctx, bad))
	scan(4, 0, 0)
	scan(0, 2, 0)
	f.deps.ProcessExcluder.Replace(process.New())
	scan(4, 0, 1)

	// A new schema default changes what the API server returns for stored
	// objects without changing any of them.
	before := localAPIIdentity(f.ctx, am.client, widgetGVK)
	require.NotEmpty(t, before)
	require.NotEqual(t, before, localAPIIdentity(f.ctx, am.client, configMaps))
	scan(4, 0, 1)
	scan(2, 1, 1)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	require.NoError(t, f.client.Get(f.ctx, client.ObjectKey{Name: "widgets." + widgetGVK.Group}, crd))
	spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	spec.Properties["mode"] = apiextensionsv1.JSONSchemaProps{Type: "string", Default: &apiextensionsv1.JSON{Raw: []byte(`"bad"`)}}
	// Change the schema after the first schema check but before the
	// metadata read. The LIST can see either default during propagation,
	// but the audit must not reuse the previous passes for this kind.
	updated := make(chan error, 1)
	editSchema := func(req *http.Request) bool {
		if strings.HasSuffix(req.URL.Path, "/widgets") && req.URL.Query().Get("limit") == "1" {
			f.calls.fail.Store(nil)
			updated <- f.client.Update(f.ctx, crd)
		}
		return false
	}
	f.calls.fail.Store(&editSchema)
	scan(4, 0, -1)
	select {
	case err := <-updated:
		require.NoError(t, err)
	default:
		t.Fatal("missing metadata read during the schema update")
	}
	require.Eventually(t, func() bool {
		widget := staticWidget("widget-0", staticTenant)
		if err := f.client.Get(f.ctx, client.ObjectKeyFromObject(widget), widget); err != nil {
			return false
		}
		mode, _, _ := unstructured.NestedString(widget.Object, "spec", "mode")
		return mode == "bad"
	}, 10*time.Second, 50*time.Millisecond, "schema default did not take effect")
	require.Empty(t, localAPIIdentity(f.ctx, am.client, widgetGVK))
	scan(4, 0, 1+objects)
}

func TestUnchangedSince(t *testing.T) {
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	bookmark := func(version string) watch.Event {
		return watch.Event{Type: watch.Bookmark, Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{ResourceVersion: version}}}
	}
	change := func(kind watch.EventType) watch.Event {
		return watch.Event{Type: kind, Object: &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "50"}}}
	}
	failure := func(err *apierrors.StatusError) watch.Event {
		return watch.Event{Type: watch.Error, Object: &err.ErrStatus}
	}
	for _, tc := range []struct {
		name     string
		current  string
		since    string
		events   []watch.Event
		watchErr error
		version  string
		unproven bool
		cancel   bool
	}{
		{name: "same version needs no watch", current: "7", since: "7", watchErr: errors.New("unused"), version: "7"},
		{name: "older read", current: "6", since: "7"},
		{name: "opaque version", current: "abc", since: "7"},
		{name: "bookmark at the read", current: "9", since: "7", events: []watch.Event{bookmark("9")}, version: "9"},
		{name: "bookmark past the read", current: "9", since: "7", events: []watch.Event{bookmark("8"), bookmark("12")}, version: "12"},
		{name: "stale bookmark", current: "9", since: "7", events: []watch.Event{bookmark("8")}, unproven: true},
		{name: "audit budget expired", current: "9", since: "7", cancel: true},
		{name: "silence", current: "9", since: "7", unproven: true},
		{name: "added", current: "9", since: "7", events: []watch.Event{change(watch.Added), bookmark("9")}},
		{name: "modified", current: "9", since: "7", events: []watch.Event{change(watch.Modified), bookmark("9")}},
		{name: "deleted", current: "9", since: "7", events: []watch.Event{bookmark("8"), change(watch.Deleted), bookmark("9")}},
		{name: "expired", current: "9", since: "7", events: []watch.Event{failure(apierrors.NewResourceExpired("too old"))}},
		{name: "server error", current: "9", since: "7", events: []watch.Event{failure(apierrors.NewInternalError(errors.New("boom")))}, unproven: true},
		{name: "expired request", current: "9", since: "7", watchErr: apierrors.NewResourceExpired("too old")},
		{name: "watch denied", current: "9", since: "7", watchErr: apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", nil), unproven: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run := &reviewRun{probes: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					options := client.ListOptions{}
					options.ApplyOptions(opts)
					require.EqualValues(t, 1, options.Limit)
					list.SetResourceVersion(tc.current)
					return nil
				},
				Watch: func(_ context.Context, _ client.WithWatch, _ client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
					options := client.ListOptions{}
					options.ApplyOptions(opts)
					require.Equal(t, tc.since, options.Raw.ResourceVersion)
					require.True(t, options.Raw.AllowWatchBookmarks)
					require.EqualValues(t, unchangedWatchSeconds, *options.Raw.TimeoutSeconds)
					if tc.watchErr != nil {
						return nil, tc.watchErr
					}
					// The server ends the watch at its timeout.
					events := watch.NewFakeWithChanSize(len(tc.events), false)
					for _, event := range tc.events {
						events.Action(event.Type, event.Object)
					}
					if tc.cancel {
						cancel()
					}
					events.Stop()
					return events, nil
				},
			}).Build()}
			pages := &kindPages{gvk: gvk}
			version, ok := run.unchangedSince(ctx, pages, tc.since)
			require.Equal(t, tc.name == "added" || tc.name == "modified" || tc.name == "deleted", pages.changed)
			require.Equal(t, tc.version != "", ok)
			require.Equal(t, tc.version, version)
			require.Equal(t, tc.unproven, run.unproven.Load())
			require.Equal(t, tc.name == "silence" || tc.name == "stale bookmark", run.silent.Load())
		})
	}
	require.False(t, (&Manager{}).kindUnchanged(t.Context(), &reviewRun{}, &kindPages{gvk: gvk}), "missing probe client")
}

// Storage outside the API server gives no known meaning to its versions.
func TestServingIdentityRequiresKnownStorage(t *testing.T) {
	gvk := schema.GroupVersionKind{Group: "metrics.example.com", Version: "v1", Kind: "Sample"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gvk.GroupVersion()})
	mapper.Add(gvk, meta.RESTScopeNamespace)
	object := func(apiVersion, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "spec": spec}}
		u.SetNamespace(namespace)
		u.SetName(name)
		return u
	}
	lease := func(holder any) *unstructured.Unstructured {
		u := object("coordination.k8s.io/v1", "Lease", metav1.NamespaceSystem, "apiserver-a", map[string]any{"holderIdentity": holder})
		u.SetLabels(map[string]string{"apiserver.kubernetes.io/identity": testAPIServerName, corev1.LabelHostname: "a"})
		return u
	}
	server := serverPod("a")
	server.UID = "pod"
	server.Status.PodIP = "192.0.2.1"
	peer := func() *x509.Certificate {
		return &x509.Certificate{IPAddresses: []net.IP{net.ParseIP(server.Status.PodIP)}}
	}
	server.Status.ContainerStatuses = serverStatus()
	local := object("apiregistration.k8s.io/v1", "APIService", "", "v1.metrics.example.com", map[string]any{"group": gvk.Group})
	local.SetUID("svc")
	local.SetResourceVersion("77")
	local.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Available", "status": "True", "reason": "Local"}}}
	pending := local.DeepCopy()
	delete(pending.Object, "status")
	changed := local.DeepCopy()
	changed.SetResourceVersion("78")
	aggregated := object("apiregistration.k8s.io/v1", "APIService", "", "v1.metrics.example.com", map[string]any{"service": map[string]any{"name": "metrics"}})
	crd := func(strategy string) *unstructured.Unstructured {
		u := object("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "samples.metrics.example.com", map[string]any{"conversion": map[string]any{"strategy": strategy}})
		u.SetUID("uid")
		u.SetGeneration(1)
		return u
	}
	updated := crd("None")
	updated.SetGeneration(2)
	for _, tc := range []struct {
		name    string
		objects []client.Object
		want    string
	}{
		{name: "unknown type", objects: []client.Object{lease("a_1"), local}},
		{name: "updated schema may not be serving yet", objects: []client.Object{lease("a_1"), local, updated}},
		{name: "custom resource", objects: []client.Object{lease("a_1"), local, crd("None")}, want: "test-image a_1/pod svc/77 uid"},
		{name: "registration changed", objects: []client.Object{lease("a_1"), changed, crd("None")}, want: "test-image a_1/pod svc/78 uid"},
		{name: "local availability pending", objects: []client.Object{lease("a_1"), pending, crd("None")}},
		{name: "conversion webhook", objects: []client.Object{lease("a_1"), local, crd("Webhook")}},
		{name: "aggregated", objects: []client.Object{lease("a_1"), aggregated}},
		{name: "unregistered", objects: []client.Object{lease("a_1")}},
		{name: "no server identity", objects: []client.Object{local, crd("None")}},
		{name: "anonymous server", objects: []client.Object{lease(""), local, crd("None")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(s))
			lists := 0
			c := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(server).WithObjects(tc.objects...).WithInterceptorFuncs(interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					return c.List(ctx, list, opts...)
				},
			}).Build()
			run := &reviewRun{probes: c}
			require.Equal(t, tc.want, run.servingIdentity(t.Context(), gvk, peer))
			first := lists
			require.Equal(t, tc.want, run.servingIdentity(t.Context(), gvk, peer))
			switch {
			case tc.want != "":
				require.Positive(t, first)
				require.Equal(t, 2*first, lists, "successful identity must be checked again")
			case first > 0:
				require.True(t, run.unproven.Load())
				require.Equal(t, first, lists, "control-plane failure applies to the whole scan")
			default:
				require.False(t, run.unproven.Load(), "ineligible resource must not suppress other kinds")
			}
			if tc.want == "" && tc.name != "no server identity" && tc.name != "anonymous server" {
				require.Zero(t, lists, "ineligible kinds should not list Pods or Leases")
			}
		})
	}
}

func TestListConnection(t *testing.T) {
	var c listConnection
	require.Nil(t, c.identity().Value())
	conn := &tls.Conn{}
	c.observe(httptrace.GotConnInfo{Conn: conn})
	original := c.identity()
	require.Same(t, conn, original.Value())
	c.observe(httptrace.GotConnInfo{Conn: conn, Reused: true})
	require.Equal(t, original, c.identity())
	c.observe(httptrace.GotConnInfo{Conn: &tls.Conn{}})
	require.Nil(t, c.identity().Value(), "a new connection invalidates the snapshot")
}

func TestRecheckPrefetchedPass(t *testing.T) {
	am := newReviewObjectsTestManager(t, "tenant")
	am.processExcluder = process.New()
	p := &kindPages{gvk: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, kept: &kindPass{}}
	require.True(t, am.canKeep(t.Context(), nil, p))
	am.processExcluder.Replace(process.New())
	require.False(t, am.canKeep(t.Context(), nil, p))
	p.kept.excluder = am.processExcluder.Generation()
	require.True(t, am.canKeep(t.Context(), nil, p))
	require.NoError(t, am.expansionSystem.UpsertTemplate(fixtures.LoadTemplate(fixtures.TempExpDeploymentExpandsPods, t)))
	require.False(t, am.canKeep(t.Context(), nil, p))
}

func TestBookmarkBudgetSharedByKinds(t *testing.T) {
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	run := &reviewRun{previous: &passCache{kinds: map[schema.GroupVersionKind]*kindPass{gvk: {}}}}
	run.bookmarkOnce.Do(func() { run.bookmarkDeadline = time.Now().Add(-time.Second) })
	run.probes = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			t.Fatal("started an optional LIST after the scan exhausted its budget")
			return nil
		},
	}).Build()
	am := newReviewObjectsTestManager(t, "tenant")
	require.False(t, am.kindUnchanged(t.Context(), run, &kindPages{gvk: gvk}))
}

func TestPrefetchedPassUsesNamespaceAtReview(t *testing.T) {
	am := newReviewObjectsTestManager(t, staticTenant)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: staticTenant, UID: "tenant-1", ResourceVersion: "10"}}
	am.client = fake.NewClientBuilder().WithObjects(ns).Build()
	stamp := am.namespaceReview(ns).stamp
	require.NotNil(t, stamp)
	key := passKey{42}
	am.passes = &passCache{revision: am.newReviewRun().revision, passes: map[passKey]passEntry{key: {stamp: stamp, count: 10}}}
	run := am.newReviewRun()
	p := &kindPages{gvk: corev1.SchemeGroupVersion.WithKind("ConfigMap"), kept: &kindPass{keys: []passKey{key}}}
	ns.Labels = map[string]string{"blocked": "true"}
	require.NoError(t, am.client.Update(t.Context(), ns))
	require.False(t, am.canKeep(t.Context(), run, p))
}

func TestMixedAPIServerVersionsDisableReuse(t *testing.T) {
	a, b := serverPod("a"), serverPod("b")
	a.Status.PodIP = "192.0.2.1"
	b.Status.PodIP = "192.0.2.2"
	peer := &x509.Certificate{IPAddresses: []net.IP{net.ParseIP(a.Status.PodIP)}}
	a.Status.ContainerStatuses = serverStatus()
	b.Status.ContainerStatuses = serverStatus()
	lease := func(name string) *coordinationv1.Lease {
		return &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceSystem, Labels: map[string]string{"apiserver.kubernetes.io/identity": testAPIServerName, corev1.LabelHostname: name}},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: &name},
		}
	}
	id := func(objects ...client.Object) string {
		am := &Manager{client: fake.NewClientBuilder().WithObjects(objects...).Build()}
		return apiServers(t.Context(), am.client, peer)
	}
	require.NotEmpty(t, id(lease("a"), lease("b"), a, b))
	peer.IPAddresses = append(peer.IPAddresses, net.ParseIP(b.Status.PodIP))
	require.Empty(t, id(lease("a"), lease("b"), a, b), "shared certificate")
	peer.IPAddresses = []net.IP{net.ParseIP("192.0.2.3")}
	require.Empty(t, id(lease("a"), lease("b"), a, b), "unknown peer")
	peer.IPAddresses = []net.IP{net.ParseIP(a.Status.PodIP)}
	require.Empty(t, id(lease("a"), a, b))
	require.Empty(t, id(lease("a"), lease("b"), a))
	b.Spec.Containers[0].Args = []string{"--feature-gates=Example=true"}
	require.Empty(t, id(lease("a"), lease("b"), a, b))
	a.Spec.Containers[0].Command = []string{"/usr/local/bin/kube-apiserver", "--feature-gates=Example=true"}
	require.NotEmpty(t, id(lease("a"), lease("b"), a, b))
	b.Status.ContainerStatuses[0].ImageID = "other-build"
	require.Empty(t, id(lease("a"), lease("b"), a, b))
}

func TestProbeMapper(t *testing.T) {
	mapper := probeMapper([]*metav1.APIResourceList{{
		GroupVersion: "example.com/v1",
		APIResources: []metav1.APIResource{
			{Name: "people", Kind: "Person", Namespaced: true},
			{Name: "people/status", Kind: "Person", Namespaced: true},
		},
	}})
	m, err := mapper.RESTMapping(schema.GroupKind{Group: "example.com", Kind: "Person"}, "v1")
	require.NoError(t, err)
	require.Equal(t, "people", m.Resource.Resource)
	require.Equal(t, meta.RESTScopeNamespace, m.Scope)
	_, err = mapper.RESTMapping(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "v1")
	require.True(t, meta.IsNoMatchError(err))
}

func TestBookmarkCooldown(t *testing.T) {
	am := newReviewObjectsTestManager(t, "tenant")
	run := am.newReviewRun()
	run.silent.Store(true)
	require.NoError(t, am.finishReviewRun(run, true))
	for remaining := 5; remaining > 0; remaining-- {
		run = am.newReviewRun()
		require.Equal(t, remaining, run.previous.bookmarkCooldown)
		require.NoError(t, am.finishReviewRun(run, true))
	}
	require.Zero(t, am.passes.bookmarkCooldown)
}

func TestAPIServerUnverifiableSettingsDisableReuse(t *testing.T) {
	for _, command := range [][]string{nil, {"/bin/sh", "-c", "kube-apiserver --feature-gates=Example=true"}, {"wrapper", testAPIServerName}} {
		pod := serverPod("a")
		pod.Spec.Containers[0].Command = command
		_, ok := representationFlags(pod)
		require.False(t, ok, command)
	}
	for _, arg := range []string{
		"--feature-gates=$(FEATURES)", "$(EXTRA_FLAG)", "--runtime-config", "--emulated-version",
		"--etcd-servers-overrides=/pods#https://example.com:2379",
		"--encryption-provider-config=/etc/kubernetes/config", "--encryption-provider-config-automatic-reload=true",
	} {
		pod := serverPod("a")
		pod.Spec.Containers[0].Args = []string{arg}
		_, ok := representationFlags(pod)
		require.False(t, ok, arg)
	}
}

func TestKindChangeCooldown(t *testing.T) {
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	var previous *passCache
	finish := func(changed bool) int {
		next := &passCache{kinds: map[schema.GroupVersionKind]*kindPass{gvk: {objects: minKindPassObjects}}}
		next.finish(&kindPages{gvk: gvk, objects: minKindPassObjects, listBytes: targetListBytes, version: "42", changed: changed}, previous, true)
		previous = next
		return next.kinds[gvk].cooldown
	}
	require.Zero(t, finish(true))
	require.Zero(t, finish(false))
	require.Zero(t, finish(true))
	require.Equal(t, 5, finish(true))
	for remaining := 5; remaining > 0; remaining-- {
		run := &reviewRun{previous: previous, probes: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				t.Fatal("queried the API server during cooldown")
				return nil
			},
		}).Build()}
		am := newReviewObjectsTestManager(t, "tenant")
		require.False(t, am.kindUnchanged(t.Context(), run, &kindPages{gvk: gvk}))
		require.Zero(t, run.bookmarkDeadline)
		require.Equal(t, remaining-1, finish(false))
	}
}

func TestSmallListDoesNotTriggerKindProbes(t *testing.T) {
	gvk := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	next := &passCache{kinds: map[schema.GroupVersionKind]*kindPass{gvk: {objects: minKindPassObjects}}}
	next.finish(&kindPages{gvk: gvk, objects: minKindPassObjects, listBytes: targetListBytes - 1, version: "42"}, nil, true)
	require.Empty(t, next.kinds)
}
