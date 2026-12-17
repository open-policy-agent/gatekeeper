package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion/fixtures"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func configureReview(t *testing.T) {
	t.Helper()
	t.Cleanup(setAuditGlobalsForReviewTest(t))
	*apiCacheDir = t.TempDir()
}

func TestReviewWorkerCount(t *testing.T) {
	previous := runtime.GOMAXPROCS(16)
	defer runtime.GOMAXPROCS(previous)
	require.Equal(t, 0, reviewWorkerCount(0))
	require.Equal(t, 1, reviewWorkerCount(1))
	require.Equal(t, 3, reviewWorkerCount(3))
	require.Equal(t, 8, reviewWorkerCount(100))
	runtime.GOMAXPROCS(2)
	require.Equal(t, 2, reviewWorkerCount(100))
}

func TestParallelPageReview(t *testing.T) {
	configureReview(t)
	const pages, perPage = 11, 13
	am := newReviewObjectsTestManager(t, "tenant")
	var gets atomic.Int64
	am.client = fake.NewClientBuilder().WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid"}}).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			gets.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	for page := range pages {
		dir := path.Join(*apiCacheDir, fmt.Sprintf("Pod_%d", page))
		require.NoError(t, os.Mkdir(dir, 0o750))
		items := make([]unstructured.Unstructured, perPage)
		for i := range items {
			items[i] = auditTestPod(fmt.Sprintf("pod-%d-%d", page, i), "tenant")
		}
		require.NoError(t, am.writeUnstructuredList(dir, items))
	}
	review := func(ctx context.Context, procs int) (reviewObjectsSummary, error) {
		previous := runtime.GOMAXPROCS(procs)
		defer runtime.GOMAXPROCS(previous)
		queues := map[util.KindVersionName]*LimitQueue{}
		counts := map[util.KindVersionName]int64{}
		actions := map[util.EnforcementAction]int64{}
		coverage := &objectReviewCoverage{}
		run := am.newReviewRun()
		err := am.reviewObjects(ctx, corev1.SchemeGroupVersion.WithKind("Pod"), pages, run, coverage, queues, counts, actions, "timestamp", &auditExportPublishingState{})
		if err == nil {
			require.True(t, coverage.reviewed)
			require.NotNil(t, run.next)
			require.Empty(t, run.next.passes, "violations must be rechecked")
			require.EqualValues(t, pages*perPage, actions[util.Deny])
		}
		return summarizeReviewObjects(queues, counts, actions), err
	}
	want, err := review(t.Context(), 1)
	require.NoError(t, err)
	got, err := review(t.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.EqualValues(t, 2, gets.Load(), "one namespace GET per scan")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = review(ctx, 4)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, os.WriteFile(path.Join(*apiCacheDir, "Pod_3", auditObjectsFile), []byte("[{"), 0o600))
	_, err = review(t.Context(), 4)
	require.ErrorContains(t, err, "reading audit spool file")
}

func TestPipelineRejectsViolationsFromPreviousPolicy(t *testing.T) {
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	run := am.newReviewRun()
	p := newKindPages(corev1.SchemeGroupVersion.WithKind("Pod"), *apiCacheDir)
	require.NoError(t, os.Mkdir(p.batchDir(0), 0o750))
	require.NoError(t, am.writeUnstructuredList(p.batchDir(0), []unstructured.Unstructured{auditTestPod("pod", "tenant")}))
	p.publish()
	constraint := fakes.DenyAllConstraint()
	constraint.SetName("second")
	_, err := am.opa.AddConstraint(t.Context(), constraint)
	require.NoError(t, err)
	p.finish(nil)

	totals := map[util.EnforcementAction]int64{}
	err = am.reviewStream(t.Context(), p, run, &objectReviewCoverage{}, map[util.KindVersionName]*LimitQueue{},
		map[util.KindVersionName]int64{}, totals, "test", &auditExportPublishingState{})
	require.ErrorContains(t, err, "audit policy changed")
	require.Empty(t, totals)
}

func TestIncrementalReview(t *testing.T) {
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid", ResourceVersion: "1"}}
	am.client = fake.NewClientBuilder().WithObjects(ns).Build()
	tmpl := fakes.DenyAllRegoTemplate()
	tmpl.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"blocked"}] { input.review.namespaceObject.metadata.labels.blocked == "yes" }
violation[{"msg":"bad"}] { input.review.object.metadata.name == "bad" }`}
	_, err := am.opa.AddTemplate(t.Context(), tmpl)
	require.NoError(t, err)
	pod := auditTestPod("good", "tenant")
	review := func(r *reviewRun, obj *unstructured.Unstructured, want int) {
		t.Helper()
		raw, err := obj.MarshalJSON()
		require.NoError(t, err)
		out := am.reviewItem(t.Context(), r, obj.GroupVersionKind(), raw, r.next.recorder(obj.GroupVersionKind()))
		require.NoError(t, out.err)
		require.True(t, out.reviewed)
		require.Len(t, out.results, want)
	}
	cold := am.newReviewRun()
	review(cold, &pod, 0)
	require.NotNil(t, cold.next)
	require.Len(t, cold.next.passes, 1)
	am.passes = cold.next
	warm := am.newReviewRun()
	review(warm, &pod, 0)
	require.Equal(t, 1, warm.next.hits)
	changed := pod.DeepCopy()
	changed.SetName("bad")
	review(warm, changed, 1)
	require.Len(t, warm.next.passes, 1)
	am.passes = warm.next
	ns.Labels = map[string]string{"blocked": "yes"}
	require.NoError(t, am.client.Update(t.Context(), ns))
	changedNS := am.newReviewRun()
	review(changedNS, &pod, 1)
	require.Zero(t, changedNS.next.hits)
	require.Empty(t, changedNS.next.passes)

	// A second policy loaded after a scan started invalidates previous passes
	// even if this scan has already looked up the namespace.
	_, err = am.opa.AddTemplate(t.Context(), fakes.DenyAllRegoTemplate())
	require.NoError(t, err)
	review(warm, &pod, 1)
	require.Equal(t, 1, warm.next.hits)
	for _, keepPasses := range []bool{true, false} {
		require.ErrorContains(t, am.finishReviewRun(warm, keepPasses), "audit policy changed")
		require.Nil(t, am.passes)
	}
	am.passes = warm.next
	require.Nil(t, am.newReviewRun().previous)
	*logStatsAudit = true
	stats := am.newReviewRun()
	require.Nil(t, stats.next)
	require.NoError(t, am.checkReviewPolicy(stats))
	*logStatsAudit = false
	tmpl.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"time"}] { time.now_ns() == 0 }`}
	_, err = am.opa.AddTemplate(t.Context(), tmpl)
	require.NoError(t, err)
	require.ErrorContains(t, am.finishReviewRun(stats, false), "audit policy changed")
	dynamic := am.newReviewRun()
	require.False(t, dynamic.allCacheable)
	review(dynamic, &pod, 0)
	require.Empty(t, dynamic.next.passes, "a time-dependent pass cannot be reused")
	require.NoError(t, am.checkReviewPolicy(dynamic))
	_, err = am.opa.AddTemplate(t.Context(), fakes.DenyAllRegoTemplate())
	require.NoError(t, err)
	require.ErrorContains(t, am.finishReviewRun(dynamic, false), "audit policy changed")
}

func TestIncrementalExpansion(t *testing.T) {
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	tmpl := fakes.DenyAllRegoTemplate()
	tmpl.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"generated"}] { input.review.kind.kind == "Pod" }`}
	_, err := am.opa.AddTemplate(t.Context(), tmpl)
	require.NoError(t, err)
	obj := fixtures.LoadFixture(fixtures.DeploymentNginx, t)
	raw, err := obj.MarshalJSON()
	require.NoError(t, err)
	first := am.newReviewRun()
	out := am.reviewItem(t.Context(), first, obj.GroupVersionKind(), raw, first.next.recorder(obj.GroupVersionKind()))
	require.NoError(t, out.err)
	require.Empty(t, out.results)
	require.Len(t, first.next.passes, 1)
	am.passes = first.next
	require.NoError(t, am.expansionSystem.UpsertTemplate(fixtures.LoadTemplate(fixtures.TempExpDeploymentExpandsPods, t)))
	second := am.newReviewRun()
	out = am.reviewItem(t.Context(), second, obj.GroupVersionKind(), raw, second.next.recorder(obj.GroupVersionKind()))
	require.NoError(t, out.err)
	require.Len(t, out.results, 1)
	require.Empty(t, second.next.passes)
}

func TestAuditPage(t *testing.T) {
	am := &Manager{processExcluder: processExcluderFor([]string{"skip-*"})}
	dir := t.TempDir()
	var page auditPage
	require.NoError(t, json.Unmarshal([]byte(`{"apiVersion":"v1","kind":"PodList","metadata":{"continue":"next"},"items":[
        {"metadata":{"namespace":"skip-one","name":"excluded"}},
        {"metadata":{"namespace":"keep","name":"typed"},"spec":{"n":9007199254740993}},
        {"apiVersion":"v1","kind":"Pod","metadata":{"namespace":"keep","name":"unstructured"}}]}`), &page))
	require.Equal(t, "next", page.GetContinue())
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	_, err := am.writePage(dir, gvk, &page)
	require.NoError(t, err)
	file := path.Join(dir, auditObjectsFile)
	data, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(data), "excluded")
	var names []string
	require.NoError(t, readSpool(t.Context(), file, func(raw json.RawMessage) {
		obj, input, err := decodeItem(raw, gvk)
		require.NoError(t, err)
		require.Equal(t, gvk, obj.GroupVersionKind())
		names = append(names, obj.GetName())
		if obj.GetName() == "typed" {
			require.Nil(t, input)
			value, found, err := unstructured.NestedInt64(obj.Object, "spec", "n")
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, int64(9007199254740993), value)
		} else {
			require.Equal(t, []byte(raw), input)
		}
	}))
	require.Equal(t, []string{"typed", "unstructured"}, names)

	require.NoError(t, json.Unmarshal([]byte(`{"apiVersion":"v1","kind":"PodList","items":null}`), &page))
	require.Empty(t, page.rawItems)
	require.Empty(t, page.GetContinue())
}

func TestAuditPageUnstructuredContent(t *testing.T) {
	var page auditPage
	page.SetUnstructuredContent(map[string]any{
		"apiVersion": "v1", "kind": "PodList",
		"metadata": map[string]any{"continue": "next"},
		"items":    []any{map[string]any{"metadata": map[string]any{"name": "typed"}}},
	})
	require.Equal(t, "next", page.GetContinue())
	dir := t.TempDir()
	am := &Manager{}
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	_, err := am.writePage(dir, gvk, &page)
	require.NoError(t, err)
	var names []string
	require.NoError(t, readSpool(t.Context(), path.Join(dir, auditObjectsFile), func(raw json.RawMessage) {
		obj, _, err := decodeItem(raw, gvk)
		require.NoError(t, err)
		require.Equal(t, gvk, obj.GroupVersionKind())
		names = append(names, obj.GetName())
	}))
	require.Equal(t, []string{"typed"}, names)
}

func (am *Manager) reviewObjects(ctx context.Context, gvk schema.GroupVersionKind, folderCount int, run *reviewRun, coverage *objectReviewCoverage,
	updateLists map[util.KindVersionName]*LimitQueue,
	totalViolationsPerConstraint map[util.KindVersionName]int64,
	totalViolationsPerEnforcementAction map[util.EnforcementAction]int64,
	timestamp string,
	auditExportPublishingState *auditExportPublishingState,
) error {
	p := newKindPages(gvk, *apiCacheDir)
	p.count = folderCount
	p.finish(nil)
	return am.reviewStream(ctx, p, run, coverage, updateLists, totalViolationsPerConstraint, totalViolationsPerEnforcementAction, timestamp, auditExportPublishingState)
}
