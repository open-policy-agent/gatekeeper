package audit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http/httptrace"
	"path"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"weak"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Some API servers send a bookmark shortly before a watch times out.
// Bound the total wait across kinds, even on servers that send none.
const (
	unchangedWatchSeconds = 3
	bookmarkBudget        = 5 * time.Second
	minKindPassObjects    = defaultListLimit + 1
)

// A new API server can serve requests before publishing its identity lease.
// Only reuse a snapshot over the same TLS connection that served all its
// pages. A reconnect, a retry on a different server, or a transport that
// cannot provide the connection disables reuse. Don't retain closed sockets.
type listConnection struct {
	first   atomic.Pointer[tls.Conn]
	changed atomic.Bool
}

func (c *listConnection) observe(info httptrace.GotConnInfo) {
	conn, ok := info.Conn.(*tls.Conn)
	if !ok || (!c.first.CompareAndSwap(nil, conn) && c.first.Load() != conn) {
		c.changed.Store(true)
	}
}

func (c *listConnection) identity() weak.Pointer[tls.Conn] {
	if c.changed.Load() {
		return weak.Pointer[tls.Conn]{}
	}
	return weak.Make(c.first.Load())
}

// The first identity GET establishes the connection. Require a verified
// leaf certificate before tying a snapshot to a control-plane Pod.
func (c *listConnection) peer() *x509.Certificate {
	conn := c.identity().Value()
	if conn == nil {
		return nil
	}
	state := conn.ConnectionState()
	if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return nil
	}
	return state.PeerCertificates[0]
}

// kindPass describes a complete LIST of a kind in which every reviewed
// object passed. It holds digests and versions only, never the objects.
type kindPass struct {
	keys    []passKey
	objects int
	// version is the LIST resourceVersion, or a later one proven identical.
	version string
	// Inputs that can change independently of the collection version.
	connection weak.Pointer[tls.Conn]
	serving    string
	excluder   uint64

	// Back off after two consecutive watches find changes. A cooldown
	// always requires ordinary LISTs, never reuse of a stale snapshot.
	changed  bool
	cooldown int
}

func (p *passCache) begin(gvk schema.GroupVersionKind) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.kinds[gvk] = &kindPass{}
}

// finish retains a kind only when its passes cover every listed object.
func (p *passCache) finish(pages *kindPages, previous *passCache, complete bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	kind := p.kinds[pages.gvk]
	delete(p.kinds, pages.gvk)
	switch kept := pages.kept; {
	case !complete:
	case kept != nil:
		if len(p.passes)+len(kept.keys) > maxCachedPasses {
			return
		}
		for _, key := range kept.keys {
			entry := previous.passes[key]
			p.passes[key] = entry
			p.hasBatches = p.hasBatches || entry.count > 1
		}
		p.hits += kept.objects
		p.unchanged++
		p.kinds[pages.gvk] = kept
	// The metadata, identity and watch requests can cost more than a
	// small LIST. Require at least one target page of object JSON.
	case kind != nil && pages.version != "" && pages.objects >= minKindPassObjects &&
		pages.listBytes >= targetListBytes && kind.objects == pages.objects:
		kind.version, kind.serving, kind.excluder = pages.version, pages.serving, pages.excluder
		kind.connection = pages.connection.identity()
		kind.changed = pages.changed
		if previous != nil {
			if prior := previous.kinds[pages.gvk]; prior != nil {
				switch {
				case prior.cooldown > 0:
					kind.cooldown = prior.cooldown - 1
				case prior.changed && kind.changed:
					kind.cooldown = 5
				}
			}
		}
		p.kinds[pages.gvk] = kind
	}
}

// probeMapper is local to this scan. Dynamic mapping can start new
// discovery requests that do not respect the probe deadline. Missing
// mappings here simply disable reuse, leaving the ordinary client intact.
func probeMapper(lists []*metav1.APIResourceList) meta.RESTMapper {
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for i := range list.APIResources {
			resource := &list.APIResources[i]
			if strings.Contains(resource.Name, "/") {
				continue
			}
			scope := meta.RESTScopeRoot
			if resource.Namespaced {
				scope = meta.RESTScopeNamespace
			}
			mapper.AddSpecific(gv.WithKind(resource.Kind), gv.WithResource(resource.Name), gv.WithResource(resource.SingularName), scope)
		}
	}
	return mapper
}

// kindUnchanged reports whether a LIST would return exactly the objects that
// passed the previous scan, and that they would still pass. It never decides
// from silence or elapsed time. Every other outcome means a regular LIST.
func (am *Manager) kindUnchanged(ctx context.Context, run *reviewRun, p *kindPages) bool {
	if run.probes == nil || run.unproven.Load() || ctx.Err() != nil {
		return false
	}
	prior := run.previous.kinds[p.gvk]
	if prior.cooldown > 0 || p.excluder != prior.excluder ||
		(prior.serving != "" && prior.connection.Value() == nil) ||
		am.expansionSystem.HasTemplatesForGVK(p.gvk) {
		return false
	}
	// Start the shared deadline at the first eligible kind. A full
	// LIST for a kind in cooldown can itself take longer than the budget.
	run.bookmarkOnce.Do(func() { run.bookmarkDeadline = time.Now().Add(bookmarkBudget) })
	ctx, cancel := context.WithDeadline(ctx, run.bookmarkDeadline)
	defer cancel()
	if ctx.Err() != nil {
		return false
	}
	p.serving = run.servingIdentity(ctx, p.gvk, p.connection.peer)
	if p.serving == "" || p.serving != prior.serving || p.connection.identity() != prior.connection || run.unproven.Load() {
		return false
	}
	version, ok := run.unchangedSince(ctx, p, prior.version)
	if !ok || ctx.Err() != nil {
		return false
	}
	// Bracket the collection snapshot with fresh server and schema reads.
	// A new default can change the LIST result without generating any object event.
	if run.servingIdentity(ctx, p.gvk, p.connection.peer) != prior.serving || p.connection.identity() != prior.connection {
		p.serving = ""
		return false
	}
	kept := *prior
	kept.version = version
	kept.changed = false
	p.kept = &kept
	return true
}

// A prefetched result can wait behind a slow review of another kind.
// Expansion templates and process exclusions have their own lifecycles,
// independent of the policy revision checked at the end of the scan.
func (am *Manager) canKeep(ctx context.Context, run *reviewRun, p *kindPages) bool {
	// Resolve namespaces in review order. A lister can run well before a
	// namespace would first be read by the normal review path.
	seen := make(map[*namespaceStamp]struct{})
	for _, key := range p.kept.keys {
		stamp := run.previous.passes[key].stamp
		if _, checked := seen[stamp]; stamp == nil || checked {
			continue
		}
		seen[stamp] = struct{}{}
		if ns, err := run.namespace(ctx, am, stamp.name); err != nil || !sameNamespace(ns.stamp, stamp) {
			return false
		}
	}
	return !am.expansionSystem.HasTemplatesForGVK(p.gvk) &&
		(am.processExcluder == nil || am.processExcluder.Generation() == p.kept.excluder)
}

// servingIdentity rules out aggregated APIs, webhook conversions and
// changes to the servers or schema that could change the representation
// of stored objects without changing the collection resourceVersion.
func (run *reviewRun) servingIdentity(ctx context.Context, gvk schema.GroupVersionKind, peer func() *x509.Certificate) string {
	if run.unproven.Load() {
		return ""
	}
	local := localAPIIdentity(ctx, run.probes, gvk)
	if local == "" {
		return ""
	}
	servers := apiServers(ctx, run.probes, peer())
	if servers == "" {
		// Missing or unverifiable control-plane identity affects every
		// kind. Share only the failure, never a successful identity.
		run.unproven.Store(true)
		return ""
	}
	return servers + " " + local
}

// Check eligibility before listing control-plane Pods and Leases. An
// APIService may still be switching from an aggregated backend to local
// storage. Require local availability and invalidate on registration edits.
func localAPIIdentity(ctx context.Context, c client.Client, gvk schema.GroupVersionKind) string {
	service := &unstructured.Unstructured{}
	service.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"})
	if err := c.Get(ctx, client.ObjectKey{Name: gvk.Version + "." + gvk.Group}, service); err != nil {
		return ""
	}
	if _, aggregated, err := unstructured.NestedMap(service.Object, "spec", "service"); err != nil || aggregated {
		return ""
	}
	if service.GetUID() == "" || service.GetResourceVersion() == "" || service.GetDeletionTimestamp() != nil {
		return ""
	}
	conditions, _, err := unstructured.NestedSlice(service.Object, "status", "conditions")
	if err != nil || !locallyAvailable(conditions) {
		return ""
	}
	registration := string(service.GetUID()) + "/" + service.GetResourceVersion()
	mapping, err := c.RESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		return ""
	}
	crd := &unstructured.Unstructured{}
	crd.SetGroupVersionKind(apiextensionsv1.SchemeGroupVersion.WithKind("CustomResourceDefinition"))
	switch err := c.Get(ctx, client.ObjectKey{Name: mapping.Resource.Resource + "." + gvk.Group}, crd); {
	case apierrors.IsNotFound(err):
		if !scheme.Scheme.Recognizes(gvk) {
			return ""
		}
		return registration
	case err != nil:
		return ""
	}
	// A CRD update can be visible here before its serving handler has
	// installed the schema. Even two reads of the new generation can't
	// prove which defaults a LIST used. Only trust the initial schema.
	if crd.GetUID() == "" || crd.GetGeneration() != 1 {
		return ""
	}
	if strategy, _, err := unstructured.NestedString(crd.Object, "spec", "conversion", "strategy"); err != nil || (strategy != "" && strategy != string(apiextensionsv1.NoneConverter)) {
		return ""
	}
	return registration + " " + string(crd.GetUID())
}

func locallyAvailable(conditions []any) bool {
	for _, entry := range conditions {
		condition, _ := entry.(map[string]any)
		if condition["type"] == "Available" {
			return condition["status"] == "True" && condition["reason"] == "Local"
		}
	}
	return false
}

// A TLS-terminating proxy may change backends without changing the
// connection. Only use this shortcut when each advertised API server has
// a matching Ready control-plane Pod and all run the same image. During
// a rollout, or on managed clusters that hide these Pods, list normally.
func apiServers(ctx context.Context, c client.Reader, peer *x509.Certificate) string {
	if peer == nil {
		return ""
	}
	leases := &unstructured.UnstructuredList{}
	leases.SetGroupVersionKind(schema.GroupVersionKind{Group: "coordination.k8s.io", Version: "v1", Kind: "LeaseList"})
	if err := c.List(ctx, leases, client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{"apiserver.kubernetes.io/identity": "kube-apiserver"}); err != nil || len(leases.Items) == 0 {
		return ""
	}
	hosts := make(map[string]string, len(leases.Items))
	for i := range leases.Items {
		host := leases.Items[i].GetLabels()[corev1.LabelHostname]
		holder, _, _ := unstructured.NestedString(leases.Items[i].Object, "spec", "holderIdentity")
		if host == "" || holder == "" || hosts[host] != "" {
			return ""
		}
		hosts[host] = holder
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{"component": "kube-apiserver"}); err != nil || len(pods.Items) != len(hosts) {
		return ""
	}
	// A shared frontend certificate cannot identify a particular backend.
	// Require a single Ready API server Pod IP in the verified certificate.
	matched := 0
	var image, settings string
	identities := make([]string, 0, len(hosts))
	for i := range pods.Items {
		pod := &pods.Items[i]
		host := pod.Spec.NodeName
		if hosts[host] == "" || pod.DeletionTimestamp != nil || pod.Status.PodIP == "" {
			return ""
		}
		for _, ip := range peer.IPAddresses {
			if ip.String() == pod.Status.PodIP {
				matched++
				break
			}
		}
		index := slices.IndexFunc(pod.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool {
			return s.Name == "kube-apiserver" && s.Ready
		})
		if index == -1 {
			return ""
		}
		id := pod.Status.ContainerStatuses[index].ImageID
		if id == "" || (image != "" && id != image) {
			return ""
		}
		flags, ok := representationFlags(pod)
		if !ok || (image != "" && flags != settings) {
			return ""
		}
		image, settings = id, flags
		identities = append(identities, hosts[host]+"/"+string(pod.UID))
		delete(hosts, host)
	}
	if matched != 1 {
		return ""
	}
	slices.Sort(identities)
	return image + settings + " " + strings.Join(identities, ",")
}

// Even with the same binary, feature gates and version emulation can
// change defaults applied to stored objects on read. Compare the flags
// across replicas and across scans. Reject ambiguous split flag values.
func representationFlags(pod *corev1.Pod) (string, bool) {
	for i := range pod.Spec.Containers {
		container := &pod.Spec.Containers[i]
		if container.Name != "kube-apiserver" {
			continue
		}
		// A shell, wrapper or implicit image entrypoint can supply flags
		// that are not visible as arguments in the mirror Pod.
		if len(container.Command) == 0 || path.Base(container.Command[0]) != container.Name {
			return "", false
		}
		var settings strings.Builder
		for _, args := range [][]string{container.Command, container.Args} {
			for _, arg := range args {
				// Kubelet expands variables in either the flag value or
				// the entire argument. The Pod spec only has the template.
				if strings.Contains(arg, "$(") {
					return "", false
				}
				key, _, assigned := strings.Cut(arg, "=")
				switch strings.ReplaceAll(key, "_", "-") {
				case "--etcd-servers-overrides":
					// Independent stores can have overlapping resource versions.
					return "", false
				case "--encryption-provider-config", "--encryption-provider-config-automatic-reload":
					// A key change can make an object unreadable without
					// changing its version or the first item of the LIST.
					return "", false
				case "--feature-gates", "--emulated-version", "--runtime-config":
					if !assigned {
						return "", false
					}
					settings.WriteByte(0)
					settings.WriteString(arg)
				}
			}
		}
		return settings.String(), true
	}
	return "", false
}

// unchangedSince proves that no object of this kind was created, changed or deleted
// after the given resourceVersion, and returns a newer one for the same
// state. A consistent read first bounds every write that precedes it and
// keeps the LIST authorization check. A watch from the old version then has
// to reach that bound with a bookmark and without delivering any event.
func (run *reviewRun) unchangedSince(ctx context.Context, p *kindPages, since string) (string, bool) {
	gvk := p.gvk
	list := &metav1.PartialObjectMetadataList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := run.probes.List(ctx, list, client.Limit(1)); err != nil {
		return "", false
	}
	current := list.ResourceVersion
	switch newer, err := resourceversion.CompareResourceVersion(current, since); {
	case err != nil || newer < 0:
		return "", false
	case newer == 0:
		return since, true
	}

	events, err := run.probes.Watch(ctx, list, &client.ListOptions{Raw: &metav1.ListOptions{
		ResourceVersion:     since,
		AllowWatchBookmarks: true,
		TimeoutSeconds:      ptr.To[int64](unchangedWatchSeconds),
	}})
	if err != nil {
		run.inconclusive(err)
		return "", false
	}
	defer events.Stop()
	for event := range events.ResultChan() {
		switch event.Type {
		case watch.Bookmark:
			object, err := meta.Accessor(event.Object)
			if err != nil {
				return "", false
			}
			reached, err := resourceversion.CompareResourceVersion(object.GetResourceVersion(), current)
			if err != nil {
				return "", false
			}
			if reached >= 0 {
				return object.GetResourceVersion(), true
			}
		case watch.Added, watch.Modified, watch.Deleted:
			p.changed = true
			return "", false
		case watch.Error:
			run.inconclusive(apierrors.FromObject(event.Object))
			return "", false
		default:
			return "", false
		}
	}
	// A later probe may have only a fraction of the shared budget left.
	// Our own cancellation says nothing about server bookmark support.
	if ctx.Err() != nil {
		return "", false
	}
	// A server may never provide timely bookmarks. Avoid waiting for
	// its timeout on every audit, then retry after a few normal scans.
	run.silent.Store(true)
	run.inconclusive(nil)
	return "", false
}

// An expired version only concerns one kind. Otherwise this server didn't
// confirm how current its watch is, and the remaining kinds of this scan
// shouldn't each wait for the same outcome.
func (r *reviewRun) inconclusive(err error) {
	if !apierrors.IsResourceExpired(err) {
		r.unproven.Store(true)
	}
}
