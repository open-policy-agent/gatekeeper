package k8scel

import (
	"reflect"
	"sync"
	"testing"

	"github.com/google/cel-go/common/types"
	celSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/cel/common"
)

func constraintWithParameters(name string, parameters map[string]interface{}) *unstructured.Unstructured {
	c := makeSimpleConstraint(name)
	if err := unstructured.SetNestedMap(c.Object, parameters, "spec", "parameters"); err != nil {
		panic(err)
	}
	return c
}

// The evaluator has to see exactly what it built from the Constraint itself,
// including whole numbers stored as floats, which its JSON conversion turns
// into integers.
func TestConstraintParamsMatchEvaluatorConversion(t *testing.T) {
	constraint := constraintWithParameters("check", map[string]interface{}{
		"integer":    int64(3),
		"wholeFloat": float64(3),
		"fraction":   2.5,
		"large":      int64(1) << 60,
		"text":       "a*b",
		"flag":       true,
		"nothing":    nil,
		"list":       []interface{}{"a", int64(1), float64(2), 1.5, nil, map[string]interface{}{"k": []interface{}{}}},
		"nested":     map[string]interface{}{"empty": map[string]interface{}{}, "deep": map[string]interface{}{"n": float64(7)}},
		"emptyList":  []interface{}{},
		"unicodeé":   "☃",
	})
	constraint.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{}}`})
	constraint.SetManagedFields(nil)

	cache := &paramsCache{}
	params := cache.get(constraint)
	if _, ok := params.(*constraintParams); !ok {
		t.Fatalf("got %T, want the converted parameters", params)
	}
	want, got := common.SchemalessTypedToVal(constraint), common.SchemalessTypedToVal(params)
	if types.IsError(want) || types.IsError(got) {
		t.Fatalf("conversion failed: %v, %v", want, got)
	}
	if !reflect.DeepEqual(want.Value(), got.Value()) {
		t.Errorf("parameters differ:\nwant %#v\n got %#v", want.Value(), got.Value())
	}
	if want.Equal(got) != types.True {
		t.Error("CEL does not consider the parameters equal")
	}
	content, ok := got.Value().(map[string]interface{})
	if !ok {
		t.Fatalf("parameters are a %T", got.Value())
	}
	wholeFloat, _, _ := unstructured.NestedFieldNoCopy(content, "spec", "parameters", "wholeFloat")
	if _, ok := wholeFloat.(int64); !ok {
		t.Errorf("a whole float became %T, the evaluator's conversion yields int64", wholeFloat)
	}
	// The conversion is separate from the stored Constraint.
	stored, _, _ := unstructured.NestedFieldNoCopy(constraint.Object, "spec", "parameters", "wholeFloat")
	if _, ok := stored.(float64); !ok {
		t.Errorf("the stored Constraint changed: %T", stored)
	}
}

func TestParamsCacheFollowsStoredConstraint(t *testing.T) {
	cache := &paramsCache{}
	first := constraintWithParameters("check", map[string]interface{}{"value": "a"})
	params := cache.get(first)
	if cache.get(first) != params {
		t.Error("the same stored Constraint was converted twice")
	}

	// The constraint client stores a new object for every change.
	second := constraintWithParameters("check", map[string]interface{}{"value": "b"})
	replaced, ok := cache.get(second).(*constraintParams)
	if !ok || replaced.Unstructured != second {
		t.Fatalf("got %#v, want parameters of the replacement", replaced)
	}
	if value, _, _ := unstructured.NestedString(replaced.content, "spec", "parameters", "value"); value != "b" {
		t.Errorf("parameters = %q, want those of the replacement", value)
	}
	// An object equal to a stored one is still a different stored object.
	if again, ok := cache.get(first).(*constraintParams); !ok || again.Unstructured != first {
		t.Error("parameters of another object were reused")
	}

	if got := cache.get(nil); got != (*unstructured.Unstructured)(nil) {
		t.Errorf("nil Constraint became %#v", got)
	}
}

func TestDriverQueryUsesCurrentParameters(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ct := templateWithSource(t, &celSchema.Source{Validations: []celSchema.Validation{{
		// Integer arithmetic fails on a double. A whole float therefore has
		// to arrive as an integer, as it does without the cache.
		Expression: "object.metadata.name != variables.params.forbidden && variables.params.limit + 1 > 3",
		Message:    "denied",
	}}})
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	query := func(c *unstructured.Unstructured) int {
		t.Helper()
		resp, err := d.Query(t.Context(), target.Name, []*unstructured.Unstructured{c}, makeSimplePodReview(t))
		if err != nil {
			t.Fatal(err)
		}
		return len(resp.Results)
	}

	allowed := constraintWithParameters("check", map[string]interface{}{"forbidden": "other", "limit": float64(3)})
	if err := d.AddConstraint(t.Context(), allowed.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := query(allowed); got != 0 {
			t.Fatalf("got %d violations, want none", got)
		}
	}
	slot := d.validators[ct.GetName()].params[allowed.GetName()]
	if slot == nil || slot.last.Load() == nil || slot.last.Load().Unstructured != allowed {
		t.Fatal("expected the stored constraint to be cached")
	}
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if d.validators[ct.GetName()].params[allowed.GetName()] != slot {
		t.Fatal("a template update lost the constraint registration")
	}
	// Same name, new stored object, as after an update.
	denied := constraintWithParameters("check", map[string]interface{}{"forbidden": "test-pod", "limit": float64(3)})
	if err := d.AddConstraint(t.Context(), denied.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	if next := d.validators[ct.GetName()].params[denied.GetName()]; next == nil || next.last.Load() != nil {
		t.Fatal("constraint update did not invalidate the old conversion")
	}
	if got := query(denied); got != 1 {
		t.Fatalf("got %d violations after the update, want 1", got)
	}
	if got := query(allowed); got != 0 {
		t.Fatalf("got %d violations for the earlier object, want none", got)
	}
	tooLow := constraintWithParameters("check", map[string]interface{}{"forbidden": "other", "limit": int64(2)})
	if got := query(tooLow); got != 1 {
		t.Fatalf("got %d violations for the lower limit, want 1", got)
	}

	if err := d.RemoveConstraint(t.Context(), tooLow); err != nil {
		t.Fatal(err)
	}
	if len(d.validators[ct.GetName()].params) != 0 {
		t.Error("removing the Constraint kept its parameters")
	}
	if got := query(denied); got != 1 {
		t.Fatalf("got %d violations after removal and re-evaluation, want 1", got)
	}
	if len(d.validators[ct.GetName()].params) != 0 {
		t.Fatal("an unregistered constraint was retained")
	}
	if err := d.AddConstraint(t.Context(), denied); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if _, found := d.validators[ct.GetName()]; found {
		t.Error("removing the template kept its parameters")
	}
}

func TestDriverQueryParametersConcurrently(t *testing.T) {
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	ct := templateWithSource(t, &celSchema.Source{Validations: []celSchema.Validation{{
		Expression: "variables.params.allowed == true", Message: "denied",
	}}})
	if err := d.AddTemplate(t.Context(), ct); err != nil {
		t.Fatal(err)
	}
	if err := d.AddConstraint(t.Context(), constraintWithParameters("check", nil)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				// Each update is a new stored object under the same name.
				allowed := (worker+i)%2 == 0
				c := constraintWithParameters("check", map[string]interface{}{"allowed": allowed})
				resp, err := d.Query(t.Context(), target.Name, []*unstructured.Unstructured{c}, makeSimplePodReview(t))
				if err != nil {
					t.Error(err)
					return
				}
				if want := map[bool]int{true: 0, false: 1}[allowed]; len(resp.Results) != want {
					t.Errorf("allowed=%v: got %d violations, want %d", allowed, len(resp.Results), want)
				}
			}
		}()
	}
	wg.Wait()
}
