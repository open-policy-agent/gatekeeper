package k8scel

import (
	"sync/atomic"

	"github.com/google/cel-go/common/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/cel/common"
)

// constraintParams lets the CEL evaluator reuse its own JSON conversion of
// a Constraint, including its normalization of whole floats to integers.
type constraintParams struct {
	*unstructured.Unstructured
	content map[string]any
}

// ToUnstructured implements the direct conversion used by structured-merge-diff.
// The evaluator only reads this map.
func (p *constraintParams) ToUnstructured() any {
	return p.content
}

// Each registered Constraint has one slot. The framework passes Query an
// immutable stored copy, distinct from the object it passes AddConstraint.
// Populate the slot lazily and reuse it only for that exact stored object.
type paramsCache struct {
	last atomic.Pointer[constraintParams]
}

func (c *paramsCache) get(constraint *unstructured.Unstructured) runtime.Object {
	if c == nil || constraint == nil {
		return constraint
	}
	if params := c.last.Load(); params != nil && params.Unstructured == constraint {
		return params
	}

	// Leave conversion failures to the evaluator and its failure policy.
	converted := common.SchemalessTypedToVal(constraint)
	if converted == nil || types.IsError(converted) {
		return constraint
	}
	content, ok := converted.Value().(map[string]any)
	if !ok {
		return constraint
	}
	params := &constraintParams{Unstructured: constraint, content: content}
	c.last.Store(params)
	return params
}
