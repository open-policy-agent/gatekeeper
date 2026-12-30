package audit

import (
	"context"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// automaticScope uses the constraints actually loaded by the policy engine.
// Their API objects can be ahead of the controller's view during reconciliation.
func (am *Manager) automaticScope(ctx context.Context) func(schema.GroupVersionKind) bool {
	all := func(schema.GroupVersionKind) bool { return true }
	if am.expansionSystem == nil || *logStatsAudit {
		return all
	}
	scope := target.InspectKindScope(ctx, am.opa, util.AuditEnforcementPoint)
	if scope == nil || scope.IsEmpty() {
		return all
	}
	return func(gvk schema.GroupVersionKind) bool {
		// A generator may expand into a matching kind even when its own
		// kind isn't selected by any constraint.
		return scope.Matches(gvk) || am.expansionSystem.HasTemplatesForGVK(gvk) || !scope.IsCurrent(am.opa)
	}
}
