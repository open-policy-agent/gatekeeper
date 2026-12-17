package target_test

import (
	"testing"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers/rego"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/fakes"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestInspectKindScope(t *testing.T) {
	ctx := t.Context()
	newClient := func() *constraintclient.Client {
		driver, err := rego.New()
		require.NoError(t, err)
		c, err := constraintclient.NewClient(constraintclient.Driver(driver), constraintclient.Targets(&target.K8sValidationTarget{}),
			constraintclient.EnforcementPoints(util.AuditEnforcementPoint, util.WebhookEnforcementPoint))
		require.NoError(t, err)
		template := fakes.DenyAllRegoTemplate()
		template.Spec.Targets[0].Operations = []admissionv1.OperationType{admissionv1.Create}
		_, err = c.AddTemplate(ctx, template)
		require.NoError(t, err)
		_, err = c.AddConstraint(ctx, fakes.ScopedConstraintFor(util.AuditEnforcementPoint))
		require.NoError(t, err)
		return c
	}
	c := newClient()
	secret := schema.GroupVersionKind{Version: "v1", Kind: "Secret"}
	audit := target.InspectKindScope(ctx, c, util.AuditEnforcementPoint)
	require.True(t, audit.IsCurrent(c))
	require.False(t, audit.IsCurrent(newClient()), "matching revision numbers across clients are insufficient")
	require.False(t, audit.IsEmpty())
	require.True(t, audit.Matches(secret))

	hook := target.InspectKindScope(ctx, c, util.WebhookEnforcementPoint)
	require.True(t, hook.IsEmpty(), "audit-only constraints should not trigger webhook reviews")
	require.False(t, hook.Matches(secret))
	_, err := c.AddConstraint(ctx, fakes.ScopedConstraintFor(util.WebhookEnforcementPoint))
	require.NoError(t, err)
	require.False(t, hook.IsCurrent(c))
	hook = target.InspectKindScope(ctx, c, util.WebhookEnforcementPoint)
	require.True(t, hook.IsCurrent(c))
	require.False(t, hook.IsEmpty(), "operation-specific templates must contribute to the scope")
	require.True(t, hook.Matches(secret))
}
