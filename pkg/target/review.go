package target

import (
	"sync"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type AugmentedReview struct {
	AdmissionRequest *admissionv1.AdmissionRequest
	Namespace        *corev1.Namespace
	Source           types.SourceType
	// IsAdmission marks webhook requests. When set, the namespace review
	// option must describe Namespace, as both are used for policy evaluation.
	IsAdmission bool
}

// AuditReview carries an already decoded resource from the audit manager.
type AuditReview struct {
	object      *unstructured.Unstructured
	raw         []byte
	namespace   *corev1.Namespace
	source      types.SourceType
	uncacheable bool
}

// NewAuditReview borrows obj, raw and ns for the duration of Review. Callers
// must keep them read-only. If supplied, raw must be the JSON encoding of obj,
// and the namespace review option must describe ns.
func NewAuditReview(obj *unstructured.Unstructured, raw []byte, ns *corev1.Namespace, source types.SourceType) *AuditReview {
	return &AuditReview{object: obj, raw: raw, namespace: ns, source: source}
}

// DisableAuditCache prevents reuse when a matching policy depends on
// changing data outside this object's review.
func (a *AuditReview) DisableAuditCache() { a.uncacheable = true }

// Cacheable reports whether any driver ruled out reusing this review's pass.
// The caller must also check the policy revision and other audit inputs.
func (a *AuditReview) Cacheable() bool { return !a.uncacheable }

type gkReview struct {
	admissionv1.AdmissionRequest
	auditReview *AuditReview
	namespace   *corev1.Namespace
	source      types.SourceType
	isAdmission bool

	// parsedObjects is request-local state shared by per-constraint Match calls.
	// It avoids repeatedly unmarshalling the same AdmissionReview payload while
	// keeping the raw AdmissionRequest immutable from the matcher's perspective.
	parsedObjectsOnce sync.Once
	parsedObjects     parsedReviewObjects

	// cachedNamespace stores the namespace cache lookup for this request.
	// namespace remains the explicit namespace supplied by AugmentedReview.
	cachedNamespaceOnce sync.Once
	cachedNamespace     *corev1.Namespace
}

type parsedReviewObjects struct {
	object, oldObject reviewObject
	err               error
}

// reviewObject is a read-only view used only during matching. GetLabels
// on Unstructured copies the map, so share that copy for this object
// across the index and all selectors. Keep the two UPDATE versions separate.
type reviewObject struct {
	*unstructured.Unstructured
	labelsOnce sync.Once
	labels     map[string]string
}

func (o *reviewObject) GetLabels() map[string]string {
	if o.Unstructured == nil {
		return nil
	}
	o.labelsOnce.Do(func() { o.labels = o.Unstructured.GetLabels() })
	return o.labels
}

func (g *gkReview) GetAdmissionRequest() *admissionv1.AdmissionRequest {
	return &g.AdmissionRequest
}

// GetAdmissionObjects lets CEL borrow the matcher's request-local inputs.
// Return no objects on failure so the driver uses its normal decoding errors.
func (g *gkReview) GetAdmissionObjects() (*unstructured.Unstructured, *unstructured.Unstructured, *corev1.Namespace) {
	if !g.isAdmission {
		return nil, nil, nil
	}
	obj, old, ns, err := gkReviewToObject(g)
	if err != nil {
		return nil, nil, nil
	}
	return obj, old, ns
}

// GetAuditObject lets CEL reuse the decoded audit inputs.
func (g *gkReview) GetAuditObject() (*unstructured.Unstructured, *corev1.Namespace) {
	if g.auditReview == nil {
		return nil, nil
	}
	return g.auditReview.object, g.namespace
}

// DisableAuditCache marks this object's review as dependent on unstable inputs.
func (g *gkReview) DisableAuditCache() {
	if g.auditReview != nil {
		g.auditReview.DisableAuditCache()
	}
}

func (g *gkReview) IsAdmissionRequest() bool {
	return g.isAdmission
}
