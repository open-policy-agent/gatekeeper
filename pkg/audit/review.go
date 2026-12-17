package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/logging"
	mutationtypes "github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	revision       uint64
	previous, next *passCache
	allCacheable   bool

	// Shared by the listers that check kinds for changes.
	probes           client.WithWatch
	bookmarkOnce     sync.Once
	bookmarkDeadline time.Time
	unproven         atomic.Bool
	silent           atomic.Bool
}

// Serialize loads of the same namespace without blocking workers reviewing
// other namespaces. Failed reads can be retried by subsequent objects.
type namespaceEntry struct {
	mu     sync.Mutex
	review namespaceReview
}

func (am *Manager) newReviewRun() *reviewRun {
	r := &reviewRun{namespaces: map[string]*namespaceEntry{"": {review: am.namespaceReview(nil)}}}
	if am.opa != nil {
		state := am.opa.PolicyState()
		r.revision = state.Revision
		r.allCacheable = state.AllCacheable
		if state.Ready && !*logStatsAudit {
			r.next = &passCache{revision: state.Revision, passes: make(map[passKey]passEntry), kinds: make(map[schema.GroupVersionKind]*kindPass)}
			if am.passes != nil && am.passes.revision == state.Revision {
				r.previous = am.passes
			}
		}
	}
	am.passes = nil
	return r
}

func (am *Manager) checkReviewPolicy(run *reviewRun) error {
	if am.opa != nil && !am.opa.PolicyRevisionCurrent(run.revision) {
		return errors.New("audit policy changed during review")
	}
	return nil
}

func (am *Manager) finishReviewRun(run *reviewRun, keepPasses bool) error {
	// Never publish constraint status from a mix of policy revisions.
	if err := am.checkReviewPolicy(run); err != nil {
		return err
	}
	if next := run.next; keepPasses && next != nil {
		if run.silent.Load() {
			next.bookmarkCooldown = 5
		} else if run.previous != nil && run.previous.bookmarkCooldown > 0 {
			next.bookmarkCooldown = run.previous.bookmarkCooldown - 1
		}
		am.passes = next
		am.log.V(logging.DebugLevel).Info("Incremental audit complete", "reused", next.hits, "cached", len(next.passes))
	}
	return nil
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

func (am *Manager) reviewItem(ctx context.Context, run *reviewRun, gvk schema.GroupVersionKind, raw json.RawMessage, record recordPass) reviewOutcome {
	var key passKey
	if run.next != nil {
		key = objectDigest(gvk, objectInput, raw)
		if outcome, done := run.reuse(ctx, am, gvk, key, record); done {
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
		record(key, passEntry{ns.stamp, 1}, 0)
	}
	return reviewOutcome{reviewed: true, results: results, err: errors.Join(errs...)}
}

func (am *Manager) reviewPage(ctx context.Context, run *reviewRun, p *kindPages, page int, emit func(reviewOutcome)) {
	dir := p.batchDir(page)
	gvk := p.gvk
	files, err := am.getFilesFromDir(dir, *auditChunkSize)
	if err != nil {
		emit(reviewOutcome{err: fmt.Errorf("reading audit spool directory: %w", err)})
		return
	}
	reviewed := false
	for _, name := range files {
		file := path.Join(dir, name)
		err := am.reviewFile(ctx, run, gvk, file, func(result reviewOutcome) {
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

const maxReviewWorkers = 8

// Bound in-flight reviews on large nodes, including concurrent requests to
// external data providers. Recheck the Go CPU budget as each kind starts.
func reviewWorkerCount(pages int) int {
	return min(pages, runtime.GOMAXPROCS(0), maxReviewWorkers)
}

func (am *Manager) reviewStream(ctx context.Context, p *kindPages, run *reviewRun, coverage *objectReviewCoverage,
	updateLists map[util.KindVersionName]*LimitQueue,
	totalViolationsPerConstraint map[util.KindVersionName]int64,
	totalViolationsPerEnforcementAction map[util.EnforcementAction]int64,
	timestamp string,
	auditExportPublishingState *auditExportPublishingState,
) error {
	gvk := p.gvk
	var errs []error
	var policyErr error
	collect := func(result reviewOutcome) {
		// Only commit violations or errors once the complete kind snapshot
		// is available. The lister can finish while worker queues are full.
		if result.err != nil || result.deniedNamespace != nil || len(result.results) > 0 {
			<-p.done
			if p.err != nil || policyErr != nil {
				return
			}
			// Check after the wait, before emitting logs, events or exports.
			// Keep draining workers even when we discard their results.
			if policyErr = am.checkReviewPolicy(run); policyErr != nil {
				errs = appendAuditError(errs, policyErr)
				return
			}
		}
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
	workers := reviewWorkerCount(maxReviewWorkers)
	select {
	case <-p.done:
		if p.err != nil {
			return nil
		}
		workers = reviewWorkerCount(p.count)
	default:
	}
	if workers <= 1 {
		for page := 0; ctx.Err() == nil && p.reviewable(page); page++ {
			am.reviewPage(ctx, run, p, page, collect)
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
				for page := worker; ctx.Err() == nil && p.reviewable(page); page += workers {
					am.reviewPage(ctx, run, p, page, func(result reviewOutcome) { out <- result })
					out <- reviewOutcome{pageDone: true}
				}
			})
		}
		for page := 0; p.available(page); page++ {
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
