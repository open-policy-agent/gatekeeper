package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAdaptiveList(t *testing.T) {
	configureReview(t)
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{gvk.GroupVersion()})
	mapper.Add(gvk, meta.RESTScopeNamespace)
	for _, tc := range []struct {
		limit     int
		oversized string
		expected  []string
		batches   int
	}{
		{defaultListLimit, "", []string{"500:", "5000:", "5000:next", "5000:last"}, 5},
		{defaultListLimit, "5000:", []string{"500:", "5000:", "500:", "500:next", "500:last"}, 3},
		{defaultListLimit, "5000:next", []string{"500:", "5000:", "5000:next", "500:", "500:next", "500:last"}, 3},
		{123, "", []string{"123:", "123:next", "123:last"}, 3},
		{0, "", []string{"0:"}, 1},
	} {
		t.Run(fmt.Sprint(tc.limit, tc.oversized), func(t *testing.T) {
			old := *auditChunkSize
			t.Cleanup(func() { *auditChunkSize = old })
			*auditChunkSize = tc.limit
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				q := req.URL.Query()
				token := q.Get("continue")
				limit := q.Get("limit")
				if limit == "" {
					limit = "0"
				}
				requests = append(requests, limit+":"+token)
				w.Header().Set("Content-Type", "application/json")
				if tc.oversized == limit+":"+token {
					fmt.Fprint(w, strings.Repeat(" ", 2*targetListBytes+1))
					return
				}
				next, n := "", 1
				switch token {
				case "":
					if tc.limit > 0 {
						next = "next"
					}
				case "next":
					next = "last"
					if limit == "5000" {
						n = 1001
					}
				}
				fmt.Fprintf(w, `{"apiVersion":"v1","kind":"PodList","metadata":{"remainingItemCount":10000,"continue":%q},"items":[%s{}]}`, next, strings.Repeat("{},", n-1))
			}))
			defer server.Close()
			cfg := &rest.Config{Host: server.URL, QPS: -1}
			cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper { return auditTransport{rt} })
			c, err := client.New(cfg, client.Options{Mapper: mapper})
			require.NoError(t, err)
			am := &Manager{client: c}
			var p *kindPages
			am.scanKinds(t.Context(), []schema.GroupVersionKind{gvk}, func(schema.GroupVersionKind) bool { return true }, func(attempt *kindPages) {
				<-attempt.done
				if attempt.retry {
					require.Error(t, attempt.err)
					require.NoError(t, os.RemoveAll(attempt.dir))
					return
				}
				require.NoError(t, attempt.err)
				p = attempt
			})
			require.NotNil(t, p)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(p.dir)) })
			require.Equal(t, tc.expected, requests)
			require.Equal(t, tc.batches, p.count)
			for i := range p.count {
				n := 0
				require.NoError(t, readSpool(t.Context(), path.Join(p.batchDir(i), auditObjectsFile), func(json.RawMessage) { n++ }))
				require.LessOrEqual(t, n, defaultListLimit)
			}
			if tc.limit == defaultListLimit && tc.oversized == "" {
				require.NoError(t, os.RemoveAll(p.dir))
				requests = nil
				am.scanKinds(t.Context(), []schema.GroupVersionKind{gvk}, func(schema.GroupVersionKind) bool { return true }, func(attempt *kindPages) {
					<-attempt.done
					require.NoError(t, attempt.err)
					require.NoError(t, os.RemoveAll(attempt.dir))
				})
				require.Equal(t, tc.expected[1:], requests, "the next scan should avoid the discarded sample")
			} else {
				require.Empty(t, am.listLimits)
			}
		})
	}
}

func TestAdaptiveLimitRequiresSizeEstimate(t *testing.T) {
	page := &auditPage{rawItems: []json.RawMessage{[]byte("{}")}}
	require.EqualValues(t, 500, sampledListLimit(page))
	remaining := int64(5000)
	page.SetRemainingItemCount(&remaining)
	require.EqualValues(t, 5000, sampledListLimit(page))
	page.rawItems[0] = make([]byte, 50000)
	require.EqualValues(t, 500, sampledListLimit(page))
	page.rawItems = nil
	require.EqualValues(t, 500, sampledListLimit(page))
}

func TestScopeChangeRestartsProbe(t *testing.T) {
	configureReview(t)
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	var limits []int64
	am := &Manager{client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			o := (&client.ListOptions{}).ApplyOptions(opts)
			require.Empty(t, o.Continue)
			limits = append(limits, o.Limit)
			if len(limits) == 1 {
				list.SetContinue("probe")
			}
			return nil
		},
	}).Build()}
	p := newKindPages(gvk, t.TempDir())
	require.NoError(t, am.listKind(t.Context(), p, func(schema.GroupVersionKind) bool { return len(limits) > 0 }))
	require.Equal(t, []int64{1, defaultListLimit}, limits)
	require.False(t, p.skipped)
}

func TestPipelineOverlapsAndDiscardsFailedList(t *testing.T) {
	configureReview(t)
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	am := newReviewObjectsTestManager(t, "tenant")
	reviewStarted := make(chan struct{})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "uid"}}
	am.client = fake.NewClientBuilder().WithObjects(ns).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			close(reviewStarted)
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			p, ok := list.(*auditPage)
			if !ok {
				return fmt.Errorf("unexpected list type %T", list)
			}
			if (&client.ListOptions{}).ApplyOptions(opts).Continue == "" {
				p.rawItems = []json.RawMessage{[]byte(`{"metadata":{"name":"a","namespace":"tenant"}}`)}
				p.SetContinue("next")
				return nil
			}
			select {
			case <-reviewStarted:
				return errors.New("continuation failed")
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}).Build()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	run := am.newReviewRun()
	p := newKindPages(gvk, path.Join(t.TempDir(), "pages"))
	go func() { p.finish(am.listKind(ctx, p, func(schema.GroupVersionKind) bool { return true })) }()
	totals := map[util.EnforcementAction]int64{}
	err := am.reviewStream(ctx, p, run, &objectReviewCoverage{}, map[util.KindVersionName]*LimitQueue{}, map[util.KindVersionName]int64{}, totals, "test", &auditExportPublishingState{})
	<-p.done
	require.NoError(t, err)
	require.ErrorContains(t, p.err, "continuation failed")
	require.Empty(t, totals, "failed LIST must never publish partial violations")
}

func TestConcurrentListingsAreBounded(t *testing.T) {
	configureReview(t)
	previous := runtime.GOMAXPROCS(8)
	defer runtime.GOMAXPROCS(previous)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var active, peak atomic.Int32
	barrier := make(chan struct{})
	am := &Manager{client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			n := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); n > old; old = peak.Load() {
				if peak.CompareAndSwap(old, n) {
					if n == 2 {
						close(barrier)
					}
					break
				}
			}
			select {
			case <-barrier:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}).Build()}
	var kinds []schema.GroupVersionKind
	for i := range 8 {
		kinds = append(kinds, schema.GroupVersionKind{Kind: "Item", Group: fmt.Sprint(i)})
	}
	seen := map[string]bool{}
	am.scanKinds(ctx, kinds, func(schema.GroupVersionKind) bool { return true }, func(p *kindPages) {
		<-p.done
		require.NoError(t, p.err)
		require.False(t, seen[p.dir])
		seen[p.dir] = true
	})
	require.EqualValues(t, 2, peak.Load())
	require.Len(t, seen, len(kinds))
	require.EqualValues(t, 0, active.Load())
	entries, err := os.ReadDir(*apiCacheDir)
	require.NoError(t, err)
	require.Empty(t, entries)

	old := *auditChunkSize
	t.Cleanup(func() { *auditChunkSize = old })
	for _, size := range []int{0, 5000} {
		*auditChunkSize = size
		peak.Store(0)
		am.scanKinds(ctx, kinds, func(schema.GroupVersionKind) bool { return true }, func(p *kindPages) {
			<-p.done
			require.NoError(t, p.err)
		})
		require.EqualValues(t, 1, peak.Load())
	}
}

func TestFailedListStopsQueuedReviews(t *testing.T) {
	p := newKindPages(corev1.SchemeGroupVersion.WithKind("Pod"), t.TempDir())
	p.publish()
	p.publish()
	require.True(t, p.reviewable(0))
	p.finish(errors.New("continuation failed"))
	require.False(t, p.reviewable(1))
	require.True(t, p.available(1), "collector must drain already started workers")
	require.False(t, p.available(2))
}

func TestScopeChangeAfterPrefetchedProbe(t *testing.T) {
	configureReview(t)
	gvk := corev1.SchemeGroupVersion.WithKind("Pod")
	other := corev1.SchemeGroupVersion.WithKind("Service")
	var active atomic.Bool
	var limits []int64
	am := &Manager{client: fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == "PodList" {
				limits = append(limits, (&client.ListOptions{}).ApplyOptions(opts).Limit)
			}
			return nil
		},
	}).Build()}
	var reviewed []schema.GroupVersionKind
	am.scanKinds(t.Context(), []schema.GroupVersionKind{gvk, other}, func(k schema.GroupVersionKind) bool {
		return k == other || active.Load()
	}, func(p *kindPages) {
		<-p.done
		require.NoError(t, p.err)
		if p.skipped {
			active.Store(true)
			return
		}
		reviewed = append(reviewed, p.gvk)
	})
	require.Equal(t, []int64{1, defaultListLimit}, limits)
	require.Equal(t, []schema.GroupVersionKind{other, gvk}, reviewed)
}

func TestAutomaticScopeEmptyReadableKinds(t *testing.T) {
	configureReview(t)
	previous := *enableAuditTrigger
	t.Cleanup(func() { *enableAuditTrigger = previous })
	for _, tc := range []struct {
		name                                 string
		match                                string
		trigger, allDenied, partial, wantErr bool
	}{
		{name: "unrelated denial", match: "Pod"},
		{name: "matching denial", match: "Secret", wantErr: true},
		{name: "trigger requires complete scope", match: "Pod", trigger: true, wantErr: true},
		{name: "nothing readable", match: "Pod", allDenied: true, wantErr: true},
		{name: "incomplete discovery", match: "Pod", partial: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			*enableAuditTrigger = tc.trigger
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch req.URL.Path {
				case coreDiscoveryPath:
					fmt.Fprint(w, `{"kind":"APIVersions","apiVersion":"v1","versions":["v1"]}`)
				case coreV1DiscoveryPath:
					fmt.Fprint(w, `{"groupVersion":"v1","resources":[{"name":"configmaps","kind":"ConfigMap","verbs":["list"]},{"name":"secrets","kind":"Secret","verbs":["list"]}]}`)
				case groupDiscoveryPath:
					if tc.partial {
						fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"missing","versions":[{"groupVersion":"missing/v1","version":"v1"}]}]}`)
						return
					}
					fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`)
				default:
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			am := newReviewObjectsTestManager(t, "tenant")
			am.mgr = &auditResourcesTestManager{config: &rest.Config{Host: server.URL}}
			constraint := fakes.DenyAllConstraint()
			constraint.Object["spec"] = map[string]any{"match": map[string]any{"kinds": []any{
				map[string]any{"apiGroups": []any{""}, "kinds": []any{tc.match}},
			}}}
			_, err := am.opa.AddConstraint(t.Context(), constraint)
			require.NoError(t, err)
			am.client = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
					if tc.allDenied || list.GetObjectKind().GroupVersionKind().Kind == "SecretList" {
						return apierrors.NewForbidden(schema.GroupResource{Resource: "resource"}, "", errors.New("denied"))
					}
					return nil
				},
			}).Build()
			err = am.auditResources(t.Context(), nil, nil, nil, nil, "", nil)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
