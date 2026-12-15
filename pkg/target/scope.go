package target

import (
	"context"

	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/match"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// KindScope is a snapshot of the group and kind selectors of constraints
// active at one enforcement point. Call IsCurrent before excluding a kind.
type KindScope struct {
	client   *constraintclient.Client
	revision uint64
	kinds    []match.Kinds
	all      bool
}

type kindScopeQuery struct {
	KindScope
	handled bool
}

// InspectKindScope visits the installed matchers under the framework's review
// lock. Each matcher contributes its kind criteria and declines evaluation.
// The query deliberately has no admission operation, so operation-specific
// templates are included too. Inconclusive inspections return nil.
func InspectKindScope(ctx context.Context, client *constraintclient.Client, enforcementPoint string) *KindScope {
	if client == nil {
		return nil
	}
	revision, ok := client.CacheablePolicyRevision()
	if !ok {
		return nil
	}
	query := kindScopeQuery{KindScope: KindScope{client: client, revision: revision}}
	responses, err := client.Review(ctx, &query, reviews.EnforcementPoint(enforcementPoint))
	if err != nil || !query.handled || len(responses.ByTarget) != 1 || !query.IsCurrent(client) {
		return nil
	}
	if response := responses.ByTarget[Name]; response == nil || len(response.Results) != 0 {
		return nil
	}
	return &query.KindScope
}

func (s *kindScopeQuery) include(m *match.Match) {
	if m == nil || len(m.Kinds) == 0 {
		s.all = true
		return
	}
	if !s.all {
		s.kinds = append(s.kinds, m.Kinds...)
	}
}

// IsCurrent checks that the same client still has the inspected policies.
func (s *KindScope) IsCurrent(client *constraintclient.Client) bool {
	return s != nil && client != nil && s.client == client && client.PolicyRevisionCurrent(s.revision)
}

// IsEmpty reports that no constraint is active at this enforcement point.
func (s *KindScope) IsEmpty() bool {
	return s != nil && !s.all && len(s.kinds) == 0
}

// Matches reports whether an active constraint may match this kind.
func (s *KindScope) Matches(gvk schema.GroupVersionKind) bool {
	return s == nil || s.all || gvk.Kind == "" || (!s.IsEmpty() && match.KindsMatch(s.kinds, gvk))
}
