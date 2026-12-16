package audit

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"hash"
	"io"
	"os"
	"sync"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// Retain only SHA-256 digests and namespace versions across scans. Uniform
// passing batches take one entry, with object-level reuse for mixed batches.
const maxCachedPasses = 250000

type namespaceStamp struct {
	name    string
	uid     types.UID
	version string
}

func sameNamespace(a, b *namespaceStamp) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

type passKey [sha256.Size]byte

type passEntry struct {
	stamp *namespaceStamp
	count int
}

type passCache struct {
	revision         uint64
	mu               sync.Mutex
	passes           map[passKey]passEntry
	kinds            map[schema.GroupVersionKind]*kindPass
	hits             int
	unchanged        int
	bookmarkCooldown int
	hasBatches       bool
}

func (p *passCache) record(gvk schema.GroupVersionKind, key passKey, entry passEntry, hits int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hits += hits
	if len(p.passes) < maxCachedPasses {
		p.passes[key] = entry
		p.hasBatches = p.hasBatches || entry.count > 1
		if kind := p.kinds[gvk]; kind != nil {
			kind.keys = append(kind.keys, key)
			kind.objects += entry.count
		}
	}
}

const (
	objectInput byte = iota
	batchInput
	informerInput
)

// The input domains are distinct. LIST items can omit their own GVK.
func passHash(gvk schema.GroupVersionKind, domain byte) hash.Hash {
	h := sha256.New()
	h.Write([]byte{domain})
	h.Write([]byte(gvk.String()))
	h.Write([]byte{0})
	return h
}

func digest(h hash.Hash) (key passKey) {
	h.Sum(key[:0])
	return key
}

func objectDigest(gvk schema.GroupVersionKind, domain byte, raw []byte) passKey {
	h := passHash(gvk, domain)
	h.Write(raw)
	return digest(h)
}

type recordPass func(passKey, passEntry, int)

func (p *passCache) recorder(gvk schema.GroupVersionKind) recordPass {
	return func(key passKey, entry passEntry, hits int) { p.record(gvk, key, entry, hits) }
}

func (r *reviewRun) reuse(ctx context.Context, am *Manager, gvk schema.GroupVersionKind, key passKey, record recordPass) (reviewOutcome, bool) {
	if r.previous == nil {
		return reviewOutcome{}, false
	}
	entry, found := r.previous.passes[key]
	if !found {
		return reviewOutcome{}, false
	}
	if stamp := entry.stamp; stamp != nil {
		ns, err := r.namespace(ctx, am, stamp.name)
		if err != nil {
			return am.namespaceFailure(stamp.name, err), true
		}
		if !sameNamespace(ns.stamp, stamp) {
			return reviewOutcome{}, false
		}
		entry.stamp = ns.stamp
	}
	if am.expansionSystem.HasTemplatesForGVK(gvk) || !am.opa.PolicyRevisionCurrent(r.previous.revision) {
		return reviewOutcome{}, false
	}
	record(key, entry, entry.count)
	return reviewOutcome{reviewed: true}, true
}

// Review the exact bytes written after namespace exclusions. Hash the framing
// as well as the objects so item boundaries, ordering and deletions matter.
func (am *Manager) reviewFile(ctx context.Context, run *reviewRun, gvk schema.GroupVersionKind, file string, emit func(reviewOutcome)) error {
	if run.next == nil {
		return readSpool(ctx, file, func(raw json.RawMessage) {
			emit(am.reviewItem(ctx, run, gvk, raw, nil))
		})
	}
	f, err := os.Open(file) // #nosec G304
	if err != nil {
		return err
	}
	defer f.Close()
	store := run.next.recorder(gvk)
	if run.previous != nil && run.previous.hasBatches {
		h := passHash(gvk, batchInput)
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		if result, ok := run.reuse(ctx, am, gvk, digest(h), store); ok {
			emit(result)
			return ctx.Err()
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}

	// Delay recording at most one review batch. A violation, an error,
	// or multiple namespace inputs preclude caching the entire batch.
	type passed struct {
		key   passKey
		stamp *namespaceStamp
		hits  int
	}
	var passes []passed
	count, hits := 0, 0
	uniform := true
	record := func(key passKey, entry passEntry, reused int) {
		if len(passes) == defaultListLimit {
			uniform = false
			store(key, entry, reused)
			return
		}
		if len(passes) > 0 && passes[0].stamp != entry.stamp {
			uniform = false
		}
		passes = append(passes, passed{key, entry.stamp, reused})
		hits += reused
	}
	h := passHash(gvk, batchInput)
	err = readSpoolReader(ctx, io.TeeReader(f, h), func(raw json.RawMessage) {
		count++
		emit(am.reviewItem(ctx, run, gvk, raw, record))
	})
	if err != nil {
		return err
	}
	if uniform && count > 1 && count == len(passes) {
		store(digest(h), passEntry{passes[0].stamp, count}, hits)
	} else {
		for _, p := range passes {
			store(p.key, passEntry{p.stamp, 1}, p.hits)
		}
	}
	return nil
}
