package audit

import (
	"os"
	"path"
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func passingManager(t *testing.T) *Manager {
	t.Helper()
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	am.processExcluder = process.New()
	template := fakes.DenyAllRegoTemplate()
	template.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"blocked"}] { input.review.namespaceObject.metadata.labels.blocked == "yes" }
violation[{"msg":"bad"}] { input.review.object.metadata.name == "bad" }`}
	_, err := am.opa.AddTemplate(t.Context(), template)
	require.NoError(t, err)
	return am
}

func TestBatchPassReuse(t *testing.T) {
	am := passingManager(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid", ResourceVersion: "1"}}
	other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid", ResourceVersion: "1"}}
	am.client = fake.NewClientBuilder().WithObjects(ns, other).Build()
	dir := t.TempDir()
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	items := []unstructured.Unstructured{auditTestPod("one", "tenant"), auditTestPod("two", "tenant"), auditTestPod("three", "tenant")}
	scan := func(want, hits, keys int) {
		t.Helper()
		require.NoError(t, am.writeUnstructuredList(dir, items))
		run := am.newReviewRun()
		violations := 0
		err := am.reviewFile(t.Context(), run, gvk, path.Join(dir, auditObjectsFile), func(r reviewOutcome) {
			require.NoError(t, r.err)
			require.True(t, r.reviewed)
			violations += len(r.results)
		})
		require.NoError(t, err)
		require.NoError(t, am.finishReviewRun(run, true))
		require.Equal(t, want, violations)
		require.Equal(t, hits, run.next.hits)
		require.Len(t, run.next.passes, keys)
	}
	scan(0, 0, 1)
	scan(0, 3, 1)
	items[1].SetName("bad")
	scan(1, 0, 2)
	scan(1, 2, 2)
	items[1] = auditTestPod("two", "other")
	scan(0, 2, 3)
	scan(0, 3, 3)
	items[1] = auditTestPod("two", "tenant")
	scan(0, 2, 1)
	ns.Labels = map[string]string{"blocked": "yes"}
	require.NoError(t, am.client.Update(t.Context(), ns))
	scan(3, 0, 0)
	ns.Labels = nil
	require.NoError(t, am.client.Update(t.Context(), ns))
	scan(0, 0, 1)
	run := am.newReviewRun()
	require.NoError(t, os.Truncate(path.Join(dir, auditObjectsFile), 3))
	err := am.reviewFile(t.Context(), run, gvk, path.Join(dir, auditObjectsFile), func(reviewOutcome) {})
	require.Error(t, err)
	require.Empty(t, run.next.passes)
}

func TestWatchedSnapshotPassReuse(t *testing.T) {
	am := passingManager(t)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid", ResourceVersion: "1"}}
	pod := auditTestPod("good", "tenant")
	bad := auditTestPod("bad", "tenant")
	watched := []schema.GroupVersionKind{corev1.SchemeGroupVersion.WithKind("Namespace"), pod.GroupVersionKind()}
	reader := fake.NewClientBuilder().WithObjects(ns, &pod, &bad).Build()
	am.auditCache = NewAuditCacheLister(reader, &fakeWatchIterator{gvksToList: watched})
	scan := func(violations, hits int) {
		t.Helper()
		results, errs := am.auditFromCache(t.Context())
		require.Empty(t, errs)
		require.Len(t, results, violations)
		require.Equal(t, hits, am.passes.hits)
	}
	scan(1, 0)
	scan(1, 2)
	require.NoError(t, reader.Delete(t.Context(), &bad))
	scan(0, 2)
	ns.Labels = map[string]string{"blocked": "yes"}
	require.NoError(t, reader.Update(t.Context(), ns))
	scan(1, 0)
	scan(1, 1)
	require.NoError(t, reader.Delete(t.Context(), &pod))
	scan(0, 1)
	_, err := am.opa.AddTemplate(t.Context(), fakes.DenyAllRegoTemplate())
	require.NoError(t, err)
	scan(1, 0)
}

func TestMixedPolicyPassReuse(t *testing.T) {
	am := passingManager(t)
	am.client = fake.NewClientBuilder().WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid", ResourceVersion: "1"}}).Build()
	template := fakes.DenyAllRegoTemplate()
	template.Name = "dynamic"
	template.Spec.CRD.Spec.Names.Kind = "Dynamic"
	template.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg": "clock"}] { time.now_ns() == 0 }`}
	_, err := am.opa.AddTemplate(t.Context(), template)
	require.NoError(t, err)
	constraint := fakes.ConstraintFor("Dynamic")
	constraint.Object["spec"] = map[string]any{"match": map[string]any{"name": "dynamic"}}
	_, err = am.opa.AddConstraint(t.Context(), constraint)
	require.NoError(t, err)

	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	dir := t.TempDir()
	items := []unstructured.Unstructured{auditTestPod("stable", "tenant"), auditTestPod("dynamic", "tenant")}
	require.NoError(t, am.writeUnstructuredList(dir, items))
	scan := func(wantHits, wantPasses int) {
		t.Helper()
		run := am.newReviewRun()
		require.False(t, run.allCacheable, "mixed policy sets must wait for LIST completion")
		require.NotNil(t, run.next)
		run.next.begin(gvk)
		seen := 0
		err := am.reviewFile(t.Context(), run, gvk, path.Join(dir, auditObjectsFile), func(r reviewOutcome) {
			require.NoError(t, r.err)
			require.Empty(t, r.results)
			seen++
		})
		require.NoError(t, err)
		require.Equal(t, 2, seen)
		require.Equal(t, wantPasses, run.next.kinds[gvk].objects)
		require.False(t, run.next.hasBatches)
		require.Equal(t, wantHits, run.next.hits)
		require.NoError(t, am.finishReviewRun(run, true))
	}
	scan(0, 1)
	scan(1, 1)
	constraint.Object["spec"] = map[string]any{}
	_, err = am.opa.AddConstraint(t.Context(), constraint)
	require.NoError(t, err)
	scan(0, 0)
	scan(0, 0)
}
