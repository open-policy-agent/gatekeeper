// Package routing limits API server calls to Gatekeeper webhooks. The original
// rules remain the source of truth for both the webhook and generated VAPs.
package routing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	enabledAnnotation = "gatekeeper.sh/webhook-routing"
	votesAnnotation   = "gatekeeper.sh/webhook-routing-votes"
	conditionName     = "gatekeeper.sh/route-kinds"
	// Match the payload kind as well as the request. Subresources, operations
	// other than create/update, and Gatekeeper's own APIs always go through.
	prefix = `!(request.operation in ["CREATE","UPDATE"]) || ` +
		`(has(request.subResource) && request.subResource != "") || ` +
		`request.kind.group.endsWith(".gatekeeper.sh") || ` +
		`object == null || !has(object.kind) || object.kind != request.kind.kind || ` +
		`(oldObject != null && (!has(oldObject.kind) || oldObject.kind != request.kind.kind)) || ` +
		`request.kind.kind in `
)

var kindName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// A nil result means all kinds. An empty, non-nil result means no policy
// needs the webhook for ordinary workload requests.
type Kinds func(context.Context) []string

type Webhooks struct {
	Validation, Mutation *Registration
}

// Registration is shared by a webhook's policy ingestion controllers.
type Registration struct {
	reader       client.Reader
	writer       client.Writer
	pod          types.NamespacedName
	config, hook string
	validation   bool
	kinds        Kinds
	mu           sync.Mutex
	// A new process must invalidate votes based on an earlier pod list,
	// including when it inherits the previous process's Pod UID.
	confirmedBroad bool
	podUID         types.UID
}

func New(reader client.Reader, writer client.Writer, pod types.NamespacedName, config, hook string, validation bool, kinds Kinds) *Registration {
	return &Registration{reader: reader, writer: writer, pod: pod, config: config, hook: hook, validation: validation, kinds: kinds}
}

func (r *Registration) Start(ctx context.Context) error {
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		if err := r.refresh(ctx); err != nil && ctx.Err() == nil {
			log.FromContext(ctx).Error(err, "Cannot reconcile webhook routing", "webhook", r.hook)
		}
	}, 15*time.Second)
	return nil
}

func (r *Registration) refresh(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sync(ctx, true)
}

// BeforeChange withdraws this replica's agreement and removes any filter
// before a policy can expand the local scope. Keep the lock through the
// installation so a concurrent refresh cannot republish the old scope.
// On write failure the controller must retry without activating the policy.
func (r *Registration) BeforeChange(ctx context.Context) (release func(), err error) {
	if r == nil {
		return func() {}, nil
	}
	r.mu.Lock()
	if !r.confirmedBroad {
		if err := r.sync(ctx, false); err != nil {
			r.mu.Unlock()
			return nil, err
		}
	}
	return r.mu.Unlock, nil
}

// PolicyConditions returns only the conditions to inherit in generated VAPs.
func PolicyConditions(conditions []admissionv1.MatchCondition) []admissionv1.MatchCondition {
	for i := range conditions {
		if managed(conditions[i]) {
			if len(conditions) == 1 {
				return nil
			}
			return slices.Delete(slices.Clone(conditions), i, i+1)
		}
	}
	return conditions
}

func managed(c admissionv1.MatchCondition) bool {
	if c.Name != conditionName || !strings.HasPrefix(c.Expression, prefix) {
		return false
	}
	// A user expression that extends or edits the generated predicate is
	// no longer ours to remove.
	var kinds []string
	return json.Unmarshal([]byte(strings.TrimPrefix(c.Expression, prefix)), &kinds) == nil && expression(kinds) == c.Expression
}

func expression(kinds []string) string {
	if kinds == nil {
		return ""
	}
	slices.Sort(kinds)
	kinds = slices.Compact(kinds)
	if len(kinds) > 256 {
		return ""
	}
	for _, kind := range kinds {
		if len(kind) > 253 || !kindName.MatchString(kind) {
			return ""
		}
	}
	literal, err := json.Marshal(kinds)
	if err != nil || len(literal) > 4096 {
		return ""
	}
	return prefix + string(literal)
}

type registration struct {
	client.Object
	conditions *[]admissionv1.MatchCondition
	service    *admissionv1.ServiceReference
	exact      bool
}

func (r *Registration) read(ctx context.Context) (*registration, error) {
	key := client.ObjectKey{Name: r.config}
	if r.validation {
		obj := &admissionv1.ValidatingWebhookConfiguration{}
		if err := r.reader.Get(ctx, key, obj); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		for i := range obj.Webhooks {
			h := &obj.Webhooks[i]
			if h.Name == r.hook {
				return &registration{obj, &h.MatchConditions, h.ClientConfig.Service, h.MatchPolicy != nil && *h.MatchPolicy == admissionv1.Exact}, nil
			}
		}
	} else {
		obj := &admissionv1.MutatingWebhookConfiguration{}
		if err := r.reader.Get(ctx, key, obj); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		for i := range obj.Webhooks {
			h := &obj.Webhooks[i]
			if h.Name == r.hook {
				return &registration{obj, &h.MatchConditions, h.ClientConfig.Service, h.MatchPolicy != nil && *h.MatchPolicy == admissionv1.Exact}, nil
			}
		}
	}
	return nil, nil
}

func (r *Registration) sync(ctx context.Context, publish bool) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cfg, err := r.read(ctx)
	if err != nil {
		return err
	}
	if cfg == nil {
		r.confirmedBroad = true
		return nil
	}
	annotations := cfg.GetAnnotations()
	conditions := *cfg.conditions
	original := PolicyConditions(conditions)
	enabled := annotations[enabledAnnotation] == "automatic" && cfg.exact && len(original) == 0 && cfg.service != nil && cfg.service.Namespace == r.pod.Namespace
	var expr, votes string
	if enabled && publish {
		expr = expression(r.kinds(ctx))
		if expr != "" {
			// A missing or disagreeing replica is a vote for broad routing.
			votes, expr, err = r.agree(ctx, cfg.service, annotations[votesAnnotation], expr)
		}
	}
	// A policy change must invalidate outstanding votes even when no
	// condition is installed yet. A new vote requires a fresh snapshot.
	desired := original
	if expr != "" {
		desired = []admissionv1.MatchCondition{{Name: conditionName, Expression: expr}}
	}
	// A peer may have listed pods before this replica joined and still be
	// about to install a filter. Even if there is nothing to withdraw, write
	// an empty vote set once to invalidate that peer's resourceVersion.
	broad := votes == ""
	if enabled && broad && !r.confirmedBroad && annotations[votesAnnotation] == "" && slices.Equal(desired, conditions) {
		votes = "{}"
	}
	if votes != annotations[votesAnnotation] || !slices.Equal(desired, conditions) {
		previous, ok := cfg.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("cannot copy webhook configuration %T", cfg.Object)
		}
		patch := client.StrategicMergeFrom(previous, client.MergeFromWithOptimisticLock{})
		if votes == "" {
			delete(annotations, votesAnnotation)
		} else {
			annotations[votesAnnotation] = votes
		}
		*cfg.conditions = desired
		// The live resourceVersion fences both concurrent votes and changes
		// by the certificate rotator. Never retry using a previous snapshot.
		r.confirmedBroad = false
		if updateErr := r.writer.Patch(ctx, cfg.Object, patch); updateErr != nil {
			return updateErr
		}
	}
	r.confirmedBroad = broad
	return err
}

// agree stores only hashes, never executable expressions from peer replicas.
// All pods selected by the Service, including starting pods, must agree.
func (r *Registration) agree(ctx context.Context, ref *admissionv1.ServiceReference, previous, expr string) (string, string, error) {
	service := &corev1.Service{}
	if err := r.reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, service); err != nil {
		return "", "", client.IgnoreNotFound(err)
	}
	if len(service.Spec.Selector) == 0 {
		return "", "", nil
	}
	pods := &metav1.PartialObjectMetadataList{}
	pods.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("PodList"))
	if err := r.reader.List(ctx, pods, client.InNamespace(ref.Namespace), client.MatchingLabels(service.Spec.Selector)); err != nil {
		return "", "", err
	}
	var old map[types.UID]string
	if previous != "" && json.Unmarshal([]byte(previous), &old) != nil {
		return "", "", nil
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(expr)))
	votes := make(map[types.UID]string)
	found, unanimous := false, true
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.UID == "" {
			return "", "", nil
		}
		vote := old[p.UID]
		if p.Name == r.pod.Name {
			// A replacement with the same name needs its own vote.
			if r.podUID != "" && r.podUID != p.UID {
				return "", "", nil
			}
			r.podUID = p.UID
			found = true
			vote = digest
		}
		if vote != "" {
			votes[p.UID] = vote
		}
		unanimous = unanimous && vote == digest
	}
	if !found {
		return "", "", nil
	}
	if !unanimous {
		expr = ""
	}
	b, err := json.Marshal(votes)
	return string(b), expr, err
}
