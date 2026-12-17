package routing

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	podKind     = "Pod"
	serviceKind = "Service"
	configName  = "webhooks"
	testNS      = "system"
	hookName    = "validation.gatekeeper.sh"
)

func TestRouteCondition(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("request", cel.DynType), cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType))
	require.NoError(t, err)
	for _, kinds := range [][]string{{}, {serviceKind, podKind, podKind}} {
		expr := expression(kinds)
		ast, issues := env.Compile(expr)
		require.NoError(t, issues.Err())
		program, err := env.Program(ast)
		require.NoError(t, err)
		for _, tc := range []struct {
			op, group, kind, sub, object, old string
			want                              bool
		}{
			{"CREATE", "", podKind, "", podKind, "", len(kinds) > 0},
			{"UPDATE", "", serviceKind, "", serviceKind, serviceKind, len(kinds) > 0},
			{"CREATE", "", "Secret", "", "Secret", "", false},
			{"UPDATE", "", "Secret", "", "Secret", podKind, true},
			{"CREATE", "", "Secret", "", podKind, "", true},
			{"CREATE", "constraints.gatekeeper.sh", "Test", "", "Test", "", true},
			{"UPDATE", "autoscaling", "Scale", "scale", "Scale", "Scale", true},
			{"DELETE", "", "Secret", "", "", "Secret", true},
			{"CONNECT", "", "Exec", "exec", "", "", true},
		} {
			request := map[string]any{"operation": tc.op, "kind": map[string]any{"group": tc.group, "kind": tc.kind}}
			if tc.sub != "" {
				request["subResource"] = tc.sub
			}
			object := func(kind string) any {
				if kind == "" {
					return nil
				}
				return map[string]any{"kind": kind}
			}
			got, _, err := program.Eval(map[string]any{"request": request, "object": object(tc.object), "oldObject": object(tc.old)})
			require.NoError(t, err)
			require.Equal(t, tc.want, got.Value(), "%+v", tc)
		}
	}
	for _, kinds := range [][]string{nil, {"*"}, {"bad\"kind"}, {""}, {strings.Repeat("a", 254)}, make([]string, 257)} {
		require.Empty(t, expression(kinds))
	}
}

func newReplicaTest(t *testing.T) (client.Client, *Registration, *Registration) {
	t.Helper()
	labels := map[string]string{"app": "webhook"}
	cfg := &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: configName, Annotations: map[string]string{enabledAnnotation: "automatic"}},
		Webhooks: []admissionv1.ValidatingWebhook{
			{Name: "check-ignore-label.gatekeeper.sh"},
			{Name: hookName, MatchPolicy: ptr.To(admissionv1.Exact), ClientConfig: admissionv1.WebhookClientConfig{Service: &admissionv1.ServiceReference{Namespace: testNS, Name: configName}}},
		},
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: configName, Namespace: testNS}, Spec: corev1.ServiceSpec{Selector: labels}}
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, UID: types.UID(name), Labels: labels}}
	}
	c := fake.NewClientBuilder().WithObjects(cfg, svc, pod("a"), pod("b")).Build()
	replica := func(name string) *Registration {
		return New(c, c, client.ObjectKeyFromObject(pod(name)), configName, hookName, true, func(context.Context) []string { return []string{podKind} })
	}
	return c, replica("a"), replica("b")
}

func readConfig(t *testing.T, c client.Reader) *admissionv1.ValidatingWebhookConfiguration {
	t.Helper()
	cfg := &admissionv1.ValidatingWebhookConfiguration{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Name: configName}, cfg))
	require.Empty(t, cfg.Webhooks[0].MatchConditions)
	return cfg
}

func TestReplicaAgreement(t *testing.T) {
	c, a, b := newReplicaTest(t)
	ctx := t.Context()
	check := func(n int) { t.Helper(); require.Len(t, readConfig(t, c).Webhooks[1].MatchConditions, n) }
	require.NoError(t, a.refresh(ctx))
	check(0)
	b.kinds = func(context.Context) []string { return []string{serviceKind} }
	require.NoError(t, b.refresh(ctx))
	check(0)
	b.kinds = a.kinds
	require.NoError(t, b.refresh(ctx))
	check(1)
	cfg := readConfig(t, c)
	require.Empty(t, PolicyConditions(cfg.Webhooks[1].MatchConditions))
	require.NoError(t, a.refresh(ctx))
	require.Equal(t, cfg.ResourceVersion, readConfig(t, c).ResourceVersion, "unchanged vote must not write")
	release, err := a.BeforeChange(ctx)
	require.NoError(t, err)
	check(0)
	require.NoError(t, b.refresh(ctx))
	check(0)
	a.kinds = func(context.Context) []string { return nil }
	release()
	require.NoError(t, a.refresh(ctx))
	check(0)
	require.Empty(t, readConfig(t, c).Annotations[votesAnnotation])
}

type failingWriter struct{ client.Writer }

type forbiddenReader struct{ client.Reader }

func (forbiddenReader) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	return apierrors.NewForbidden(admissionv1.SchemeGroupVersion.WithResource("mutatingwebhookconfigurations").GroupResource(), key.Name, errors.New("externally managed"))
}

func TestRouteReadPermission(t *testing.T) {
	ctx := t.Context()
	c, a, b := newReplicaTest(t)
	require.NoError(t, a.refresh(ctx))
	require.NoError(t, b.refresh(ctx))
	a.reader = forbiddenReader{c}
	require.Error(t, a.refresh(ctx))
	release, err := a.BeforeChange(ctx)
	require.Error(t, err)
	require.Nil(t, release)
	require.Len(t, readConfig(t, c).Webhooks[1].MatchConditions, 1)

	// A container restart keeps the same Pod UID. Its first policy
	// change must clear the previous process's vote.
	restarted := New(forbiddenReader{c}, c, a.pod, configName, hookName, true, a.kinds)
	require.Error(t, restarted.refresh(ctx))
	release, err = restarted.BeforeChange(ctx)
	require.Error(t, err)
	require.Nil(t, release)
	require.Len(t, readConfig(t, c).Webhooks[1].MatchConditions, 1)
	restarted.reader = c
	release, err = restarted.BeforeChange(ctx)
	require.NoError(t, err)
	release()
	require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
}

func (failingWriter) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return errors.New("update failed")
}

func TestFailedWithdrawalAndOptOut(t *testing.T) {
	c, a, b := newReplicaTest(t)
	ctx := t.Context()
	require.NoError(t, a.refresh(ctx))
	require.NoError(t, b.refresh(ctx))
	a.writer = failingWriter{c}
	for range 2 {
		release, err := a.BeforeChange(ctx)
		require.Error(t, err)
		require.Nil(t, release)
	}
	cfg := readConfig(t, c)
	require.Len(t, cfg.Webhooks[1].MatchConditions, 1)
	user := admissionv1.MatchCondition{Name: "user", Expression: "true"}
	cfg.Webhooks[1].MatchConditions = append(cfg.Webhooks[1].MatchConditions, user)
	require.Equal(t, []admissionv1.MatchCondition{user}, PolicyConditions(cfg.Webhooks[1].MatchConditions))
	delete(cfg.Annotations, enabledAnnotation)
	require.NoError(t, c.Update(ctx, cfg))
	require.NoError(t, b.refresh(ctx))
	cfg = readConfig(t, c)
	require.Empty(t, cfg.Annotations[votesAnnotation])
	require.Equal(t, []admissionv1.MatchCondition{user}, cfg.Webhooks[1].MatchConditions)
}

func TestOperatorOwnedWebhook(t *testing.T) {
	c, a, b := newReplicaTest(t)
	ctx := t.Context()
	config := readConfig(t, c)
	config.Webhooks[1].MatchConditions = []admissionv1.MatchCondition{{Name: conditionName, Expression: "true"}}
	require.NoError(t, c.Update(ctx, config))
	require.NoError(t, a.refresh(ctx))
	require.NoError(t, b.refresh(ctx))
	require.Equal(t, config.Webhooks, readConfig(t, c).Webhooks)
	require.Empty(t, readConfig(t, c).Annotations[votesAnnotation])
}

type delayedWriter struct {
	client.Writer
	beforePatch func()
}

func (w delayedWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	w.beforePatch()
	return w.Writer.Patch(ctx, obj, patch, opts...)
}

// One replica may be just about to install the last vote while another
// replica is loading a wider policy. The previous resourceVersion must fail.
func TestStaleVoteCannotRestoreFilter(t *testing.T) {
	c, a, b := newReplicaTest(t)
	ctx := t.Context()
	require.NoError(t, a.refresh(ctx))
	b.writer = delayedWriter{c, func() {
		release, err := a.BeforeChange(ctx)
		require.NoError(t, err)
		a.kinds = func(context.Context) []string { return []string{serviceKind} }
		release()
	}}
	require.Error(t, b.refresh(ctx))
	require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
	b.writer = c
	require.NoError(t, b.refresh(ctx))
	require.NoError(t, a.refresh(ctx))
	require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
}

func TestJoiningReplicaInvalidatesPendingFilter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refresh bool
	}{
		{name: "before first refresh"},
		{name: "after broad refresh", refresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, a, b := newReplicaTest(t)
			ctx := t.Context()
			pod := &corev1.Pod{}
			require.NoError(t, c.Get(ctx, b.pod, pod))
			require.NoError(t, c.Delete(ctx, pod))
			a.writer = delayedWriter{c, func() {
				// A has listed only itself. B starts before A commits its vote.
				pod.ResourceVersion = ""
				require.NoError(t, c.Create(ctx, pod))
				if tc.refresh {
					b.kinds = func(context.Context) []string { return nil }
					require.NoError(t, b.refresh(ctx))
				}
				release, err := b.BeforeChange(ctx)
				require.NoError(t, err)
				b.kinds = func(context.Context) []string { return []string{serviceKind} }
				release()
			}}
			require.True(t, apierrors.IsConflict(a.refresh(ctx)))
			require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
			a.writer = c
			require.NoError(t, a.refresh(ctx))
			require.NoError(t, b.refresh(ctx))
			require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
			b.kinds = a.kinds
			require.NoError(t, b.refresh(ctx))
			require.Len(t, readConfig(t, c).Webhooks[1].MatchConditions, 1)
		})
	}
}

func TestJoiningReplicaRetriesWithdrawal(t *testing.T) {
	c, _, b := newReplicaTest(t)
	ctx := t.Context()
	b.kinds = func(context.Context) []string { return nil }
	b.writer = failingWriter{c}
	require.Error(t, b.refresh(ctx))
	release, err := b.BeforeChange(ctx)
	require.Error(t, err)
	require.Nil(t, release)

	b.writer = c
	initial := readConfig(t, c)
	release, err = b.BeforeChange(ctx)
	require.NoError(t, err)
	release()
	withdrawn := readConfig(t, c)
	require.NotEqual(t, initial.ResourceVersion, withdrawn.ResourceVersion)
	require.Empty(t, withdrawn.Webhooks[1].MatchConditions)
	// Subsequent policy changes can share the withdrawal until B votes.
	release, err = b.BeforeChange(ctx)
	require.NoError(t, err)
	release()
	require.Equal(t, withdrawn.ResourceVersion, readConfig(t, c).ResourceVersion)
	require.NoError(t, b.refresh(ctx))
	stable := readConfig(t, c)
	require.NoError(t, b.refresh(ctx))
	require.Equal(t, stable.ResourceVersion, readConfig(t, c).ResourceVersion)
}

func TestNewPodCannotReuseVote(t *testing.T) {
	c, a, b := newReplicaTest(t)
	ctx := t.Context()
	require.NoError(t, a.refresh(ctx))
	require.NoError(t, b.refresh(ctx))
	require.Len(t, readConfig(t, c).Webhooks[1].MatchConditions, 1)
	pod := &corev1.Pod{}
	require.NoError(t, c.Get(ctx, b.pod, pod))
	require.NoError(t, c.Delete(ctx, pod))
	pod.UID = "replacement"
	pod.ResourceVersion = ""
	require.NoError(t, c.Create(ctx, pod))
	require.NoError(t, a.refresh(ctx))
	require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
	require.NoError(t, b.refresh(ctx))
	require.Empty(t, readConfig(t, c).Webhooks[1].MatchConditions)
}
