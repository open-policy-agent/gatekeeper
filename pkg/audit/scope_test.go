package audit

import (
	"testing"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion/fixtures"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestAutomaticScope(t *testing.T) {
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	pod := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	deployment := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	secret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	require.True(t, am.automaticScope(t.Context())(secret), "unspecified match includes all kinds")

	constraint := fakes.DenyAllConstraint()
	constraint.Object["spec"] = map[string]any{"match": map[string]any{
		"kinds": []any{
			map[string]any{"apiGroups": []any{""}, "kinds": []any{"Pod"}},
			map[string]any{"apiGroups": []any{"example.org"}, "kinds": []any{"*"}},
		},
		"namespaces": []any{"tenant"},
	}}
	_, err := am.opa.AddConstraint(t.Context(), constraint)
	require.NoError(t, err)
	scope := am.automaticScope(t.Context())
	require.True(t, scope(pod))
	require.False(t, scope(secret))
	require.False(t, scope(schema.GroupVersionKind{Group: "other", Version: "v1", Kind: "Pod"}))
	require.True(t, scope(schema.GroupVersionKind{Group: "example.org", Version: "v1", Kind: "Widget"}))
	require.False(t, scope(deployment))

	require.NoError(t, am.expansionSystem.UpsertTemplate(fixtures.LoadTemplate(fixtures.TempExpDeploymentExpandsPods, t)))
	require.True(t, scope(deployment), "expansion generators enter scope immediately")
	require.False(t, scope(secret))

	another := fakes.DenyAllConstraint()
	another.SetName("all")
	_, err = am.opa.AddConstraint(t.Context(), another)
	require.NoError(t, err)
	require.True(t, scope(secret), "changes invalidate a previously narrowed scope")
	require.True(t, am.automaticScope(t.Context())(secret), "one unconstrained policy requires all kinds")
}

func TestAutomaticScopeFallback(t *testing.T) {
	configureReview(t)
	am := newReviewObjectsTestManager(t, "tenant")
	secret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	constraint := fakes.DenyAllConstraint()
	constraint.Object["spec"] = map[string]any{"match": map[string]any{"kinds": []any{
		map[string]any{"apiGroups": []any{""}, "kinds": []any{"Pod"}},
	}}}
	_, err := am.opa.AddConstraint(t.Context(), constraint)
	require.NoError(t, err)
	require.False(t, am.automaticScope(t.Context())(secret))
	*logStatsAudit = true
	require.True(t, am.automaticScope(t.Context())(secret))
	*logStatsAudit = false

	template := fakes.DenyAllRegoTemplate()
	template.Spec.Targets[0].Code[0].Source.Value = map[string]any{"rego": `package example
violation[{"msg":"time"}] { time.now_ns() == 0 }`}
	_, err = am.opa.AddTemplate(t.Context(), template)
	require.NoError(t, err)
	require.False(t, am.automaticScope(t.Context())(secret), "time-dependent evaluation does not change kind selectors")

	am.opa = auditClientWithoutAuditEnforcementPoint(t)
	require.True(t, am.automaticScope(t.Context())(secret), "unsupported audit inspection must not narrow scope")
	am.opa = nil
	require.True(t, am.automaticScope(t.Context())(secret))
}
