package webhook

import (
	"context"
	"os"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	configv1alpha1 "github.com/open-policy-agent/gatekeeper/v3/apis/config/v1alpha1"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/keys"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/operations"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/readiness"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/webhook/routing"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// Helm mirrors the opt-in annotation into the pod so that losing read
// access on restart cannot be mistaken for an externally managed webhook.
const (
	validationRoutingEnv = "GATEKEEPER_VALIDATING_WEBHOOK_ROUTING"
	mutationRoutingEnv   = "GATEKEEPER_MUTATING_WEBHOOK_ROUTING"
)

// SetupRouting shares each registration between its policy controllers and
// the background reconciler. Only serving replicas can vote to narrow scope.
func SetupRouting(mgr manager.Manager, tracker *readiness.Tracker, cf *constraintclient.Client, mutations *mutation.System, expansions *expansion.System) (routing.Webhooks, error) {
	var routes routing.Webhooks
	pod := types.NamespacedName{Namespace: util.GetNamespace(), Name: util.GetPodName()}
	if pod.Name == "" || pod.Namespace == "" {
		return routes, nil
	}
	if os.Getenv(validationRoutingEnv) == "automatic" && operations.IsAssigned(operations.Webhook) && *VwhName != "" {
		routes.Validation = routing.New(mgr.GetAPIReader(), mgr.GetClient(), pod, *VwhName, ValidatingWebhookName, true, func(ctx context.Context) []string {
			if !tracker.Satisfied() || expansions == nil || expansions.HasTemplates() || *logStatsAdmission || (util.GetEmitAdmissionAuditAnnotations() && util.GetAdmissionAuditAnnotationsIncludeSuccess()) {
				return nil
			}
			cfg := &configv1alpha1.Config{}
			if err := mgr.GetAPIReader().Get(ctx, keys.Config, cfg); err != nil && !apierrors.IsNotFound(err) {
				return nil
			}
			if len(cfg.Spec.Validation.Traces) > 0 {
				return nil
			}
			return target.InspectKindScope(ctx, cf, util.WebhookEnforcementPoint).KindNames()
		})
		if err := mgr.Add(routes.Validation); err != nil {
			return routes, err
		}
	}
	if os.Getenv(mutationRoutingEnv) == "automatic" && operations.IsAssigned(operations.MutationWebhook) && *MwhName != "" {
		routes.Mutation = routing.New(mgr.GetAPIReader(), mgr.GetClient(), pod, *MwhName, "mutation.gatekeeper.sh", false, func(context.Context) []string {
			if !tracker.Satisfied() || mutations == nil {
				return nil
			}
			return mutations.KindNames()
		})
		if err := mgr.Add(routes.Mutation); err != nil {
			return routes, err
		}
	}
	return routes, nil
}
