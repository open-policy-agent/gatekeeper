package audit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/logging"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const targetListBytes = 4 << 20

// A sample of small objects can be followed by much larger ones. Bound the
// response before client-go buffers it. Only cap the enlarged LIST requests.
type enlargedPage struct{}

type auditTransport struct{ http.RoundTripper }

func (t auditTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK && req.Context().Value(enlargedPage{}) == true {
		resp.Body = http.MaxBytesReader(nil, resp.Body, 2*targetListBytes)
	}
	return resp, err
}

// Grow only the default paginated LIST. Estimate the next response from
// actual JSON bytes, retaining small review batches even for very small items.
// Non-default limits, including an unpaginated LIST, are operator overrides.
func sampledListLimit(page *auditPage) int64 {
	const maxItems = 5000
	size := page.rawSize()
	if size == 0 || page.GetRemainingItemCount() == nil || *page.GetRemainingItemCount() <= defaultListLimit {
		return defaultListLimit
	}
	n := int64(targetListBytes) * int64(page.itemCount()) / int64(size)
	return max(defaultListLimit, min(maxItems, n/defaultListLimit*defaultListLimit))
}

// A kind has one writer. Only closed batches are visible to readers. A
// watermark rather than a channel of pages keeps pagination independent of
// slow policy calls, without an unbounded queue of objects in memory.
type kindPages struct {
	gvk     schema.GroupVersionKind
	dir     string
	ready   *sync.Cond
	count   int
	done    chan struct{}
	err     error
	denied  bool
	skipped bool
	fixed   bool
	retry   bool

	// Set by the lister and read once it is done. A kept kind has no
	// batches. Otherwise the rest describes the LIST that was spooled.
	kept       *kindPass
	changed    bool
	objects    int
	listBytes  int64
	version    string
	serving    string
	connection listConnection
	excluder   uint64
}

func newKindPages(gvk schema.GroupVersionKind, dir string) *kindPages {
	return &kindPages{gvk: gvk, dir: dir, ready: sync.NewCond(&sync.Mutex{}), done: make(chan struct{})}
}

func (p *kindPages) batchDir(index int) string {
	return path.Join(p.dir, fmt.Sprintf("%s_%d", path.Base(p.gvk.Kind), index))
}

func (p *kindPages) publish() {
	p.ready.L.Lock()
	p.count++
	p.ready.Broadcast()
	p.ready.L.Unlock()
}

func (p *kindPages) finish(err error) {
	p.ready.L.Lock()
	p.err = err
	close(p.done)
	p.ready.Broadcast()
	p.ready.L.Unlock()
}

func (p *kindPages) available(index int) bool {
	p.ready.L.Lock()
	defer p.ready.L.Unlock()
	for index >= p.count {
		select {
		case <-p.done:
			return false
		default:
			p.ready.Wait()
		}
	}
	return true
}

// Workers stop taking new work on a failed LIST. The collector still uses
// available to drain output from every worker that already started a batch.
func (p *kindPages) reviewable(index int) bool {
	if !p.available(index) {
		return false
	}
	select {
	case <-p.done:
		return p.err == nil
	default:
		return true
	}
}

func (am *Manager) listKind(ctx context.Context, run *reviewRun, p *kindPages, matches func(schema.GroupVersionKind) bool) error {
	gvk := p.gvk
	logger := am.log.V(logging.DebugLevel).WithValues("group", gvk.Group, "version", gvk.Version, "kind", gvk.Kind)
	logger.Info("Listing objects for GVK")
	adaptive := !p.fixed && *auditChunkSize == defaultListLimit
	probe := !matches(gvk)
	if am.processExcluder != nil {
		p.excluder = am.processExcluder.Generation()
	}
	if !probe && adaptive && run != nil && run.previous != nil && run.previous.kinds[gvk] != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: p.connection.observe})
		if am.kindUnchanged(ctx, run, p) {
			return nil
		}
	}
	opts := &client.ListOptions{Limit: int64(*auditChunkSize)}
	if probe {
		// Preserve discovery, REST mapping and LIST authorization failures
		// even when no active policy needs this kind.
		opts.Limit = 1
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page := &auditPage{}
		page.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		listCtx := ctx
		if adaptive && opts.Limit > defaultListLimit {
			listCtx = context.WithValue(ctx, enlargedPage{}, true)
		}
		if err := am.client.List(listCtx, page, opts); err != nil {
			var tooLarge *http.MaxBytesError
			if adaptive && opts.Limit > defaultListLimit && errors.As(err, &tooLarge) {
				p.retry = true
				return err
			}
			am.log.Error(err, "Unable to list objects for gvk", "group", gvk.Group, "version", gvk.Version, "kind", gvk.Kind)
			p.denied = opts.Continue == "" && isForbiddenResourceRead(err)
			return fmt.Errorf("listing resources for %s, Kind=%s: %w", gvk.GroupVersion(), gvk.Kind, err)
		}
		if probe {
			if !matches(gvk) {
				p.skipped = true
				logger.Info("No matching audit constraints or expansion templates")
				return nil
			}
			// The scope changed during the probe. Start a fresh snapshot.
			probe = false
			opts.Limit = int64(*auditChunkSize)
			continue
		}
		// Continue tokens require identical query parameters. If the sample
		// warrants a larger page, discard it and start a new snapshot.
		if adaptive && opts.Continue == "" && opts.Limit == defaultListLimit && page.GetContinue() != "" {
			if limit := sampledListLimit(page); limit > defaultListLimit {
				logger.Info("Restarting LIST after sampling object sizes", "limit", limit)
				opts = &client.ListOptions{Limit: limit}
				continue
			}
		}
		// Only count the retained snapshot, not a discarded sample.
		if adaptive && run != nil && run.next != nil {
			p.listBytes += int64(page.rawSize())
		}
		// Pages of one snapshot share its resourceVersion.
		if opts.Continue == "" {
			p.version = page.GetResourceVersion()
		} else if p.version != page.GetResourceVersion() {
			p.version = ""
		}
		for lo := 0; lo < page.itemCount(); lo += defaultListLimit {
			dir := p.batchDir(p.count)
			if p.count == 0 {
				if err := os.Mkdir(p.dir, 0o700); err != nil {
					return fmt.Errorf("creating audit kind directory: %w", err)
				}
			}
			if err := os.Mkdir(dir, 0o700); err != nil {
				return fmt.Errorf("creating audit spool directory: %w", err)
			}
			batch := page.batch(lo, min(lo+defaultListLimit, page.itemCount()))
			written, err := am.writePage(dir, gvk, batch)
			if err != nil {
				return fmt.Errorf("writing audit spool: %w", err)
			}
			p.objects += written
			p.publish()
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			logger.Info("Finished listing objects for GVK", "batches", p.count)
			return nil
		}
		logger.Info("Requesting next chunk of objects for GVK", "limit", opts.Limit)
	}
}

// List at most two kinds ahead of the ordered collector. Each kind owns a
// separate directory until its last worker exits. Only one kind at a time
// consumes the review CPU budget or publishes results.
func (am *Manager) scanKinds(ctx context.Context, run *reviewRun, kinds []schema.GroupVersionKind, matches func(schema.GroupVersionKind) bool, consume func(*kindPages)) {
	// Put probes last so a small, unmatched kind can't block prefetch of
	// the next expensive LIST. The live scope is checked again by listKind.
	slices.SortFunc(kinds, func(a, b schema.GroupVersionKind) int {
		return strings.Compare(a.String(), b.String())
	})
	var probes []schema.GroupVersionKind
	ordered := kinds[:0]
	for _, gvk := range kinds {
		if matches(gvk) {
			ordered = append(ordered, gvk)
		} else {
			probes = append(probes, gvk)
		}
	}
	ordered = append(ordered, probes...)
	window := min(2, runtime.GOMAXPROCS(0))
	// Avoid holding two unbounded or explicitly enlarged pages in memory.
	if *auditChunkSize <= 0 || *auditChunkSize > defaultListLimit {
		window = 1
	}
	// The collector drains workers and removes the spool before a retry.
	// Neither a retry nor a rescan needs another scope probe.
	full := func(schema.GroupVersionKind) bool { return true }
	collect := func(p *kindPages) {
		// The first available batch rules out a skip. Otherwise the lister
		// has finished and we can safely inspect its reuse decision.
		if !p.available(0) && p.kept != nil && !am.canKeep(ctx, run, p) && ctx.Err() == nil {
			p = newKindPages(p.gvk, p.dir)
			go func() { p.finish(am.listKind(ctx, nil, p, full)) }()
		}
		consume(p)
		if p.retry && ctx.Err() == nil {
			retry := newKindPages(p.gvk, p.dir)
			retry.fixed = true
			go func() { retry.finish(am.listKind(ctx, run, retry, full)) }()
			consume(retry)
		}
	}
	var skipped []*kindPages
	pending := make([]*kindPages, 0, window)
	for i := 0; len(pending) > 0 || i < len(ordered); {
		for len(pending) < window && i < len(ordered) {
			p := newKindPages(ordered[i], path.Join(*apiCacheDir, fmt.Sprintf("list-%d", i)))
			pending = append(pending, p)
			i++
			go func() { p.finish(am.listKind(ctx, run, p, matches)) }()
		}
		p := pending[0]
		collect(p)
		if p.skipped {
			skipped = append(skipped, p)
		}
		pending = pending[1:]
		if ctx.Err() != nil {
			i = len(ordered)
		}
	}

	// A probe may have finished long before earlier kinds were reviewed.
	// Recheck skipped kinds before publication, including after any rescan.
	// Each rescan removes a kind, so continuous changes cannot cause a loop.
	for len(skipped) > 0 && ctx.Err() == nil {
		remaining := skipped[:0]
		for _, prior := range skipped {
			if !matches(prior.gvk) {
				remaining = append(remaining, prior)
				continue
			}
			p := newKindPages(prior.gvk, prior.dir)
			go func() { p.finish(am.listKind(ctx, run, p, full)) }()
			collect(p)
		}
		if len(remaining) == len(skipped) {
			break
		}
		skipped = remaining
	}
}
