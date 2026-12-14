package audit

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"runtime"
	"sync"

	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/logging"
	mutationtypes "github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

type namespaceReview struct {
	object *corev1.Namespace
	opts   []reviews.ReviewOpt
	stamp  *namespaceStamp
}

func (am *Manager) namespaceReview(ns *corev1.Namespace) namespaceReview {
	review := namespaceReview{object: ns, opts: []reviews.ReviewOpt{
		reviews.EnforcementPoint(util.AuditEnforcementPoint), reviews.Stats(*logStatsAudit),
	}}
	if opt := util.NamespaceReviewOpt(ns, am.log); opt != nil {
		review.opts = append(review.opts, opt)
		if ns.UID != "" && ns.ResourceVersion != "" {
			review.stamp = &namespaceStamp{ns.Name, ns.UID, ns.ResourceVersion}
		}
	}
	return review
}

// reviewRun is shared by the workers for a single API scan. Namespace inputs
// are immutable after publication. The previous pass cache is read-only.
type reviewRun struct {
	mu             sync.Mutex
	namespaces     map[string]*namespaceEntry
	previous, next *passCache
}

// Serialize loads of the same namespace without blocking workers reviewing
// other namespaces. Failed reads can be retried by subsequent objects.
type namespaceEntry struct {
	mu     sync.Mutex
	review namespaceReview
}

func (am *Manager) newReviewRun() *reviewRun {
	r := &reviewRun{namespaces: map[string]*namespaceEntry{"": {review: am.namespaceReview(nil)}}}
	if am.opa != nil && !*logStatsAudit {
		if rev, ok := am.opa.CacheablePolicyRevision(); ok {
			r.next = &passCache{revision: rev, passes: make(map[passKey]*namespaceStamp)}
			if am.passes != nil && am.passes.revision == rev {
				r.previous = am.passes
			}
		}
	}
	am.passes = nil
	return r
}

func (r *reviewRun) namespace(ctx context.Context, am *Manager, name string) (namespaceReview, error) {
	r.mu.Lock()
	entry := r.namespaces[name]
	if entry == nil {
		entry = &namespaceEntry{}
		r.namespaces[name] = entry
	}
	r.mu.Unlock()

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if name == "" || entry.review.object != nil {
		return entry.review, nil
	}
	ns := &corev1.Namespace{}
	if err := am.client.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		return namespaceReview{}, err
	}
	entry.review = am.namespaceReview(ns)
	return entry.review, nil
}

// A cache holds only exact JSON digests and namespace versions. Never keep
// resource bodies, violations or review errors across scans.
const maxCachedPasses = 250000

type namespaceStamp struct {
	name    string
	uid     types.UID
	version string
}

type passKey [sha256.Size]byte

type passCache struct {
	revision uint64
	mu       sync.Mutex
	passes   map[passKey]*namespaceStamp
	hits     int
}

func (p *passCache) record(key passKey, stamp *namespaceStamp, reused bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if reused {
		p.hits++
	}
	if len(p.passes) < maxCachedPasses {
		p.passes[key] = stamp
	}
}

// Include the LIST type because built-in resources can omit their own GVK.
func objectDigest(gvk schema.GroupVersionKind, raw []byte) passKey {
	h := sha256.New()
	h.Write([]byte(gvk.String()))
	h.Write([]byte{0})
	h.Write(raw)
	var key passKey
	h.Sum(key[:0])
	return key
}

func (r *reviewRun) reuse(ctx context.Context, am *Manager, gvk schema.GroupVersionKind, key passKey) (reviewOutcome, bool) {
	if r.previous == nil {
		return reviewOutcome{}, false
	}
	stamp, found := r.previous.passes[key]
	if !found {
		return reviewOutcome{}, false
	}
	if stamp != nil {
		ns, err := r.namespace(ctx, am, stamp.name)
		if err != nil {
			return am.namespaceFailure(stamp.name, err), true
		}
		if ns.stamp == nil || *ns.stamp != *stamp {
			return reviewOutcome{}, false
		}
		stamp = ns.stamp
	}
	if am.expansionSystem.HasTemplatesForGVK(gvk) || !am.opa.PolicyRevisionCurrent(r.previous.revision) {
		return reviewOutcome{}, false
	}
	r.next.record(key, stamp, true)
	return reviewOutcome{reviewed: true}, true
}

type reviewOutcome struct {
	results         []Result
	err             error
	deniedNamespace error
	reviewed        bool
	pageDone        bool
}

func (am *Manager) namespaceFailure(name string, err error) reviewOutcome {
	am.log.Error(err, "Unable to look up object namespace", "objNs", name)
	readErr := fmt.Errorf("reading namespace %q for audit: %w", name, err)
	if !*enableAuditTrigger && isForbiddenResourceRead(err) {
		return reviewOutcome{deniedNamespace: readErr}
	}
	return reviewOutcome{err: readErr}
}

func (am *Manager) reviewItem(ctx context.Context, run *reviewRun, gvk schema.GroupVersionKind, raw json.RawMessage) reviewOutcome {
	var key passKey
	if run.next != nil {
		key = objectDigest(gvk, raw)
		if outcome, done := run.reuse(ctx, am, gvk, key); done {
			return outcome
		}
	}
	obj, data, err := decodeItem(raw, gvk)
	if err != nil {
		return reviewOutcome{err: fmt.Errorf("decoding %s object: %w", gvk, err)}
	}
	name := obj.GetNamespace()
	ns, err := run.namespace(ctx, am, name)
	if err != nil {
		return am.namespaceFailure(name, err)
	}
	review := target.NewAuditReview(obj, data, ns.object, mutationtypes.SourceTypeOriginal)
	resp, err := am.opa.Review(ctx, review, ns.opts...)
	if err != nil {
		return reviewOutcome{err: fmt.Errorf("reviewing object %s %s/%s: %w", obj.GroupVersionKind(), name, obj.GetName(), err)}
	}
	base := &mutationtypes.Mutable{Object: obj, Namespace: ns.object, Source: mutationtypes.SourceTypeOriginal}
	resultants, err := am.expansionSystem.Expand(base)
	if err != nil {
		return reviewOutcome{err: fmt.Errorf("expanding object %s %s/%s: %w", obj.GroupVersionKind(), name, obj.GetName(), err)}
	}
	var errs []error
	for _, resultant := range resultants {
		generated := target.NewAuditReview(resultant.Obj, nil, ns.object, mutationtypes.SourceTypeGenerated)
		expanded, err := am.opa.Review(ctx, generated, ns.opts...)
		if err != nil {
			errs = appendAuditError(errs, fmt.Errorf("reviewing expanded object %s: %w", resultant.Obj.GetName(), err))
			continue
		}
		expansion.OverrideEnforcementAction(resultant.EnforcementAction, expanded)
		expansion.AggregateResponses(resultant.TemplateName, resp, expanded)
		expansion.AggregateStats(resultant.TemplateName, resp, expanded)
	}
	if *logStatsAudit {
		logging.LogStatsEntries(am.opa, am.log.WithValues(logging.EventType, "audit_stats", logging.Semantic, true), resp.StatsEntries, "audit review request stats")
	}
	results := ToResults(obj, resp)
	if run.next != nil && review.Cacheable() && len(results) == 0 && len(resultants) == 0 && len(errs) == 0 &&
		(name == "" || ns.stamp != nil) && obj.GroupVersionKind() == gvk && ctx.Err() == nil {
		run.next.record(key, ns.stamp, false)
	}
	return reviewOutcome{reviewed: true, results: results, err: errors.Join(errs...)}
}

func (am *Manager) reviewPage(ctx context.Context, run *reviewRun, gvk schema.GroupVersionKind, page int, emit func(reviewOutcome)) {
	dir := path.Join(*apiCacheDir, fmt.Sprintf("%s_%d", gvk.Kind, page))
	files, err := am.getFilesFromDir(dir, *auditChunkSize)
	if err != nil {
		emit(reviewOutcome{err: fmt.Errorf("reading audit spool directory: %w", err)})
		return
	}
	reviewed := false
	for _, name := range files {
		file := path.Join(dir, name)
		err := readSpool(ctx, file, func(raw json.RawMessage) {
			result := am.reviewItem(ctx, run, gvk, raw)
			reviewed = reviewed || result.reviewed
			if len(result.results) > 0 || result.err != nil || result.deniedNamespace != nil {
				emit(result)
			}
		})
		if err != nil {
			emit(reviewOutcome{err: fmt.Errorf("reading audit spool file %q: %w", file, err)})
		}
		if ctx.Err() != nil {
			break
		}
	}
	if reviewed {
		emit(reviewOutcome{reviewed: true})
	}
}

// Bound in-flight reviews on large nodes, including concurrent requests to
// external data providers. Recheck the Go CPU budget as each kind starts.
func reviewWorkerCount(pages int) int {
	const maxWorkers = 8
	return min(pages, runtime.GOMAXPROCS(0), maxWorkers)
}

func (am *Manager) reviewObjects(ctx context.Context, gvk schema.GroupVersionKind, folderCount int, run *reviewRun, coverage *objectReviewCoverage,
	updateLists map[util.KindVersionName]*LimitQueue,
	totalViolationsPerConstraint map[util.KindVersionName]int64,
	totalViolationsPerEnforcementAction map[util.EnforcementAction]int64,
	timestamp string,
	auditExportPublishingState *auditExportPublishingState,
) error {
	var errs []error
	collect := func(result reviewOutcome) {
		coverage.reviewed = coverage.reviewed || result.reviewed
		if result.deniedNamespace != nil && coverage.deniedNamespace == nil {
			coverage.deniedNamespace = boundedAuditError(result.deniedNamespace)
		}
		if result.err != nil {
			am.log.Error(result.err, "Unable to audit resource", "kind", gvk.Kind)
			errs = appendAuditError(errs, result.err)
		}
		if len(result.results) > 0 {
			am.addAuditResponsesToUpdateLists(updateLists, result.results, totalViolationsPerConstraint, totalViolationsPerEnforcementAction, timestamp, auditExportPublishingState)
		}
	}
	workers := reviewWorkerCount(folderCount)
	if workers <= 1 {
		for page := 0; page < folderCount && ctx.Err() == nil; page++ {
			am.reviewPage(ctx, run, gvk, page, collect)
		}
	} else {
		// Each worker has a bounded output queue. Drain in spool order so
		// exports, events, status truncation and diagnostics follow serial review.
		streams := make([]chan reviewOutcome, workers)
		var wg sync.WaitGroup
		for worker := range workers {
			out := make(chan reviewOutcome, 8)
			streams[worker] = out
			wg.Go(func() {
				defer close(out)
				for page := worker; page < folderCount && ctx.Err() == nil; page += workers {
					am.reviewPage(ctx, run, gvk, page, func(result reviewOutcome) { out <- result })
					out <- reviewOutcome{pageDone: true}
				}
			})
		}
		for page := range folderCount {
			for result := range streams[page%workers] {
				if result.pageDone {
					break
				}
				collect(result)
			}
		}
		wg.Wait()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(errs...)
}
