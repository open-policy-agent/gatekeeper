package mutation

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sync"

	"github.com/google/uuid"
	"github.com/open-policy-agent/frameworks/constraint/pkg/externaldata"
	"github.com/open-policy-agent/gatekeeper/v3/apis/mutations/unversioned"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assignmeta"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/pkg/errors"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	runtimeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
)

// ErrNotConverging reports that applying all Mutators isn't converging.
var ErrNotConverging = errors.New("mutation not converging")

// ErrNotRemoved reports that we were unable to remove a Mutator properly as
// System was in an inconsistent state.
var ErrNotRemoved = errors.New("failed to find mutator on sorted list")

// System keeps the list of mutators and provides an interface to apply mutations.
type System struct {
	schemaDB                          schema.DB
	orderedMutators                   orderedIDs
	candidateMutators                 candidateIndex
	mutatorsMap                       map[types.ID]types.Mutator
	mustTerminateMutators             int
	mux                               sync.RWMutex
	reporter                          StatsReporter
	newUUID                           func() uuid.UUID
	providerCache                     *externaldata.ProviderCache
	providerResponseCache             *externaldata.ProviderResponseCache
	sendRequestToExternalDataProvider externaldata.SendRequestToProvider
	clientCertWatcher                 *certwatcher.CertWatcher
}

// SystemOpts allows for optional dependencies to be passed into the mutation System.
type SystemOpts struct {
	Reporter                          StatsReporter
	NewUUID                           func() uuid.UUID
	ProviderCache                     *externaldata.ProviderCache
	ProviderResponseCache             *externaldata.ProviderResponseCache
	SendRequestToExternalDataProvider externaldata.SendRequestToProvider
	ClientCertWatcher                 *certwatcher.CertWatcher
}

// NewSystem initializes an empty mutation system.
func NewSystem(options SystemOpts) *System {
	if options.NewUUID == nil {
		options.NewUUID = uuid.New
	}

	return &System{
		schemaDB:                          *schema.New(),
		orderedMutators:                   orderedIDs{},
		candidateMutators:                 newCandidateIndex(),
		mutatorsMap:                       make(map[types.ID]types.Mutator),
		reporter:                          options.Reporter,
		newUUID:                           options.NewUUID,
		providerCache:                     options.ProviderCache,
		providerResponseCache:             options.ProviderResponseCache,
		sendRequestToExternalDataProvider: options.SendRequestToExternalDataProvider,
		clientCertWatcher:                 options.ClientCertWatcher,
	}
}

// Get mutator for given id.
func (s *System) Get(id types.ID) types.Mutator {
	s.mux.RLock()
	defer s.mux.RUnlock()

	mutator, found := s.mutatorsMap[id]
	if !found {
		return nil
	}
	return mutator.DeepCopy()
}

// Upsert updates or inserts the given object. Returns an error in case of
// schema conflicts.
func (s *System) Upsert(m types.Mutator) error {
	if m == nil {
		return schema.ErrNilMutator
	}

	s.mux.Lock()
	defer s.mux.Unlock()

	id := m.ID()
	if current, ok := s.mutatorsMap[id]; ok && !m.HasDiff(current) {
		// Handle the case where a previous reconcile successfully updated System,
		// but the update to PodStatus failed.
		conflicts := s.schemaDB.GetConflicts(id)
		if len(conflicts) == 0 {
			return nil
		}
		return schema.NewErrConflictingSchema(conflicts)
	}

	toAdd := m.DeepCopy()

	// Check schema consistency only if the mutator has schema.
	var err error
	if withSchema, ok := toAdd.(schema.MutatorWithSchema); ok {
		err = s.schemaDB.Upsert(withSchema)

		if err != nil && !errors.As(err, &schema.ErrConflictingSchema{}) {
			// This means the error is not due to a schema conflict, and is most likely
			// a bug.
			s.schemaDB.Remove(id)
			return errors.Wrapf(err, "Schema upsert caused non-conflict error: %v", m.ID())
		}
	}

	if current, ok := s.mutatorsMap[id]; ok {
		s.candidateMutators.remove(current)
		if current.MustTerminate() {
			s.mustTerminateMutators--
		}
	}
	s.mutatorsMap[id] = toAdd
	s.candidateMutators.add(toAdd)
	if toAdd.MustTerminate() {
		s.mustTerminateMutators++
	}

	s.orderedMutators.insert(id)
	return err
}

// Remove removes the mutator from the mutation system.
func (s *System) Remove(id types.ID) error {
	s.mux.Lock()
	defer s.mux.Unlock()

	if _, ok := s.mutatorsMap[id]; !ok {
		return nil
	}

	mutator := s.mutatorsMap[id]
	s.schemaDB.Remove(id)
	s.candidateMutators.remove(mutator)
	if mutator.MustTerminate() {
		s.mustTerminateMutators--
	}

	delete(s.mutatorsMap, id)

	removed := s.orderedMutators.remove(id)
	if !removed {
		return fmt.Errorf("%w: ID %v", ErrNotRemoved, id)
	}
	return nil
}

func (s *System) GetConflicts(id types.ID) map[types.ID]bool {
	return s.schemaDB.GetConflicts(id)
}

// HasCandidates checks whether a mutation could apply before the webhook
// resolves the namespace. Unknown mutators still go through normal matching.
func (s *System) HasCandidates(mutable *types.Mutable) bool {
	if mutable == nil || mutable.Object == nil {
		return true
	}
	return s.HasCandidatesForKind(mutable.Object.GroupVersionKind(), mutable.Operation)
}

// HasCandidatesForKind performs the same check before decoding the payload.
func (s *System) HasCandidatesForKind(gvk runtimeschema.GroupVersionKind, operation admissionv1.Operation) bool {
	s.mux.RLock()
	defer s.mux.RUnlock()

	if s.candidateMutators.hasGVKChangingMutators() {
		return true
	}
	if gvk.Kind == "" || gvk.Version == "" {
		return true
	}
	for _, id := range s.candidatesForOperation(gvk, operation) {
		m, ok := s.mutatorsMap[id].(interface {
			MatchesKind(runtimeschema.GroupVersionKind) bool
		})
		if !ok || m.MatchesKind(gvk) {
			return true
		}
	}
	return false
}

// Mutate applies the mutation in place to the given object. Returns
// true if applying Mutators caused any changes to the object.
func (s *System) Mutate(ctx context.Context, mutable *types.Mutable) (bool, error) {
	changed, _, err := s.MutateWithMetadata(ctx, mutable)
	return changed, err
}

// MetadataSnapshot holds the original keys when mutation can only add
// labels and annotations. Existing values will never be modified.
type MetadataSnapshot struct {
	Labels, Annotations map[string]any
}

// MutateWithMetadata applies the same mutations as Mutate and returns an
// optional snapshot for building a patch. A nil snapshot requires a full diff.
func (s *System) MutateWithMetadata(ctx context.Context, mutable *types.Mutable) (bool, *MetadataSnapshot, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.mux.RLock()
	defer s.mux.RUnlock()

	convergence := SystemConvergenceFalse

	iterations, before, merr := s.mutate(ctx, mutable)
	if merr == nil {
		convergence = SystemConvergenceTrue
	}

	if s.reporter != nil {
		err := s.reporter.ReportIterationConvergence(convergence, iterations)
		if err != nil {
			log.Error(err, "failed to report mutator ingestion request")
		}
	}

	mutated := iterations != 0 && merr == nil
	return mutated, before, merr
}

// Only AssignMetadata can take this path. It requires the target key to be
// absent, so no later rule can undo the addition. Decide while holding the
// mutation lock and still iterate, since a new label may enable other rules.
func (s *System) metadataSnapshot(mutable *types.Mutable, candidates []types.ID) *MetadataSnapshot {
	if len(candidates) == 0 || s.mustTerminateMutators != 0 || *MutationAnnotationsEnabled {
		return nil
	}
	for _, id := range candidates {
		if _, ok := s.mutatorsMap[id].(*assignmeta.Mutator); !ok {
			return nil
		}
	}
	meta, ok := mutable.Object.Object["metadata"].(map[string]any)
	if !ok {
		return nil
	}
	labels, _ := meta["labels"].(map[string]any)
	annotations, _ := meta["annotations"].(map[string]any)
	return &MetadataSnapshot{Labels: maps.Clone(labels), Annotations: maps.Clone(annotations)}
}

// mutate runs all Mutators on obj until convergence.
func (s *System) mutate(ctx context.Context, mutable *types.Mutable) (int, *MetadataSnapshot, error) {
	maxIterations := len(s.orderedMutators.ids) + 1
	if maxIterations == 1 {
		return 0, nil, nil
	}

	var mutationUUID uuid.UUID
	var mutationUUIDSet bool
	getMutationUUID := func() uuid.UUID {
		if !mutationUUIDSet {
			mutationUUID = s.newUUID()
			mutationUUIDSet = true
		}
		return mutationUUID
	}

	trackAppliedMutations := *MutationLoggingEnabled || *MutationAnnotationsEnabled
	var original *unstructured.Unstructured
	if *MutationLoggingEnabled {
		original = unversioned.DeepCopyWithPlaceholders(mutable.Object)
	}
	var allAppliedMutations [][]types.Mutator

	candidateIDs := s.mutationCandidateIDs(mutable)
	before := s.metadataSnapshot(mutable, candidateIDs)
	for iteration := 1; iteration <= maxIterations; iteration++ {
		if iteration > 1 && before == nil {
			candidateIDs = s.mutationCandidateIDs(mutable)
		}
		var appliedMutations []types.Mutator
		var old *unstructured.Unstructured

		for _, id := range candidateIDs {
			if s.schemaDB.HasConflicts(id) {
				// Don't try to apply Mutators which have conflicts.
				continue
			}

			mutator := s.mutatorsMap[id]
			matches, err := mutator.Matches(mutable)
			if err != nil {
				return iteration, nil, matchesErr(err, mutator.ID(), mutable.Object)
			}

			if matches {
				if before == nil && old == nil {
					old = unversioned.DeepCopyWithPlaceholders(mutable.Object)
				}
				mutated, err := mutator.Mutate(mutable)
				if mutated {
					appliedMutations = append(appliedMutations, mutator)
				}
				if err != nil {
					return iteration, nil, mutateErr(err, getMutationUUID(), mutator.ID(), mutable.Object)
				}
			}
		}

		if len(appliedMutations) == 0 || (before == nil && mutationObjectEqual(old, mutable.Object)) {
			// If no mutations were applied, we can safely assume the object is
			// identical to before.
			if iteration == 1 {
				return 0, nil, nil
			}

			if s.mustTerminateMutators > 0 {
				err := s.resolvePlaceholders(ctx, mutable.Object)
				if err != nil {
					return iteration, nil, fmt.Errorf("failed to resolve external data placeholders: %w", err)
				}
			}

			if *MutationLoggingEnabled {
				logAppliedMutations("Mutation applied", getMutationUUID(), original, allAppliedMutations, mutable.Source)
			}

			if *MutationAnnotationsEnabled {
				mutationAnnotations(mutable.Object, allAppliedMutations, getMutationUUID())
			}

			return iteration, before, nil
		}

		if trackAppliedMutations {
			allAppliedMutations = append(allAppliedMutations, appliedMutations)
		}
	}

	if *MutationLoggingEnabled {
		logAppliedMutations("Mutation not converging", getMutationUUID(), original, allAppliedMutations, mutable.Source)
	}

	return maxIterations, nil, fmt.Errorf("%w: mutation %s not converging for %s %s %s %s",
		ErrNotConverging,
		getMutationUUID(),
		mutable.Object.GroupVersionKind().Group,
		mutable.Object.GroupVersionKind().Kind,
		mutable.Object.GetNamespace(),
		getNameOrGenerateName(mutable.Object))
}

func mutationObjectEqual(old, current *unstructured.Unstructured) bool {
	if old == nil || current == nil {
		return old == current
	}

	// Mutators operate on the unstructured Object map. Avoid go-cmp here: this
	// convergence check is on the admission hot path and can run once per
	// matching-mutator iteration over large objects. reflect.DeepEqual preserves
	// the relevant JSON/placeholder equality semantics without go-cmp's option and
	// reporter machinery.
	return reflect.DeepEqual(old.Object, current.Object)
}

func (s *System) mutationCandidateIDs(mutable *types.Mutable) []types.ID {
	if mutable == nil || mutable.Object == nil {
		return s.orderedMutators.ids
	}

	if s.candidateMutators.hasGVKChangingMutators() {
		return s.orderedMutators.ids
	}

	gvk := mutable.Object.GroupVersionKind()
	if gvk.Empty() {
		// Without a request GVK, schema bindings cannot safely prove a mutator
		// is inapplicable. Preserve legacy behavior by checking every mutator.
		return s.orderedMutators.ids
	}

	return s.candidatesForOperation(gvk, mutable.Operation)
}

func (s *System) candidatesForOperation(gvk runtimeschema.GroupVersionKind, operation admissionv1.Operation) []types.ID {
	if operation == "" {
		// Empty operation is used by non-admission mutation callers. The exact
		// empty-operation semantics live in each mutator's Matches method, so the
		// index only filters by GVK here.
		return s.candidateMutators.candidatesForGVK(gvk)
	}

	return s.candidateMutators.candidates(schema.Binding{
		GVK:       gvk,
		Operation: operation,
	})
}

func mutateErr(err error, uid uuid.UUID, mID types.ID, obj *unstructured.Unstructured) error {
	return errors.Wrapf(err, "mutation %s for mutator %v failed for %s %s %s %s",
		uid,
		mID,
		obj.GroupVersionKind().Group,
		obj.GroupVersionKind().Kind,
		obj.GetNamespace(),
		getNameOrGenerateName(obj))
}

func matchesErr(err error, mID types.ID, obj *unstructured.Unstructured) error {
	return errors.Wrapf(err, "matching for mutator %v failed for %s %s %s %s",
		mID,
		obj.GroupVersionKind().Group,
		obj.GroupVersionKind().Kind,
		obj.GetNamespace(),
		getNameOrGenerateName(obj))
}

// KindNames returns candidate names for admission across all operations,
// versions and groups. Unknown or wildcard bindings require broad routing.
func (s *System) KindNames() []string {
	s.mux.RLock()
	defer s.mux.RUnlock()
	idx := &s.candidateMutators
	if idx.hasGVKChangingMutators() {
		return nil
	}
	names := make([]string, 0, len(idx.byGVK))
	for gvk := range idx.byGVK {
		if gvk.Kind == "" || gvk.Kind == applyToWildcard {
			return nil
		}
		names = append(names, gvk.Kind)
	}
	for _, id := range idx.unindexed.ids {
		m, ok := s.mutatorsMap[id].(*assignmeta.Mutator)
		if !ok {
			return nil
		}
		kinds := m.KindNames()
		if len(kinds) == 0 {
			return nil
		}
		names = append(names, kinds...)
	}
	return names
}
