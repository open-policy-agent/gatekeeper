package webhook

import (
	"fmt"
	"sync"
	"testing"

	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestNamespaceOption(t *testing.T) {
	h := &validationHandler{}
	require.Nil(t, h.namespaceOpt(nil))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "first", UID: "a", ResourceVersion: "1", Labels: map[string]string{"tenant": "one"}}}
	check := func() {
		t.Helper()
		cfg := &reviews.ReviewCfg{}
		h.namespaceOpt(ns)(cfg)
		expected, err := util.NamespaceToMap(ns)
		require.NoError(t, err)
		require.Equal(t, expected, cfg.Namespace)
	}
	check()
	cached := h.lastNamespace.Load()
	require.NotNil(t, cached)
	ns = ns.DeepCopy()
	check()
	require.Same(t, cached, h.lastNamespace.Load())
	ns.ResourceVersion = "2"
	ns.Labels["tenant"] = "two"
	check()
	ns.UID = "b"
	ns.Labels["tenant"] = "three"
	check()
	ns.ResourceVersion = ""
	ns.Labels["tenant"] = "four"
	check()
	ns.Labels["tenant"] = "five"
	check()
	ns.UID = ""
	ns.ResourceVersion = "2"
	check()
}

func TestNamespaceOptionConcurrent(t *testing.T) {
	h := &validationHandler{}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			name := fmt.Sprintf("ns-%d", i%3)
			for j := range 50 {
				version := fmt.Sprint(j)
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), ResourceVersion: version}}
				cfg := &reviews.ReviewCfg{}
				h.namespaceOpt(ns)(cfg)
				meta, ok := cfg.Namespace["metadata"].(map[string]any)
				if !ok || meta["name"] != name || meta["resourceVersion"] != version {
					t.Errorf("unexpected namespace for %s at %s", name, version)
					return
				}
			}
		})
	}
	wg.Wait()
}
