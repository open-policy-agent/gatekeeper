package k8scel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	celast "github.com/google/cel-go/common/ast"
	"github.com/google/cel-go/common/operators"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/drivers"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	"github.com/open-policy-agent/frameworks/constraint/pkg/instrumentation"
	"github.com/open-policy-agent/frameworks/constraint/pkg/types"
	pSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/transform"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/logging"
	"github.com/open-policy-agent/opa/storage"
	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celAPI "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/cel/environment"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// NOTE: This is a PROTOTYPE driver. Do not use this for any critical work
// and be aware that its behavior may change at any time.

// Friction log:
//   there is no way to re-use the matcher interface here, as it requires an informer... not sure we need to use
//   the matchers, as match Criteria should take care of things.

//   "Expression" is a bit confusing, since it doesn't tell me whether "true" implies violation or not: "requirement", "mustSatisfy"?
//
//
//   From the Validation help text:
//      Equality on arrays with list type of 'set' or 'map' ignores element order, i.e. [1, 2] == [2, 1].
//      Concatenation on arrays with x-kubernetes-list-type use the semantics of the list type:
//   Is this type metadata available shift-left? Likely not. Can the expectation be built into the operators?
//
//   Other friction points are commented with the keyword FRICTION.

const (
	runTimeNS            = "runTimeNS"
	runTimeNSDescription = "the number of nanoseconds it took to evaluate the constraint"
)

var (
	_   drivers.Driver = &Driver{}
	log                = logf.Log.WithName("k8scel-driver").WithValues(logging.Process, "k8scel")
)

type Driver struct {
	mux         sync.RWMutex
	validators  map[string]*validatorWrapper
	gatherStats bool
}

type validatorWrapper struct {
	validator validating.Validator
	cacheable bool
	listPaths [][]string
	params    map[string]*paramsCache
}

func (d *Driver) Name() string {
	return pSchema.Name
}

// IsQueryCacheable reports whether a pass can be reused for unchanged inputs
// and policy. Ignore can turn a transient evaluation error into a pass.
func (d *Driver) IsQueryCacheable(_, kind string) bool {
	d.mux.RLock()
	defer d.mux.RUnlock()
	v := d.validators[strings.ToLower(kind)]
	return !d.gatherStats && v != nil && v.validator != nil && v.cacheable
}

// Map iteration order can change between evaluations of identical inputs.
// Admit a single all() per expression over a direct object field, and check
// its dynamic type at review time. Nested scopes can shadow the object name.
func stableInputs(source *pSchema.Source) ([][]string, bool) {
	env := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()).StoredExpressionsEnv()
	var paths [][]string
	stable := func(expression string) bool {
		parsed, issues := env.Parse(expression)
		if issues.Err() != nil {
			return false
		}
		var loop celast.ComprehensionExpr
		multiple := false
		celast.PreOrderVisit(parsed.NativeRep().Expr(), celast.NewExprVisitor(func(e celast.Expr) {
			if e.Kind() == celast.ComprehensionKind {
				multiple = loop != nil
				loop = e.AsComprehension()
			}
		}))
		if loop == nil {
			return true
		}
		step := loop.LoopStep()
		if multiple || step.Kind() != celast.CallKind || step.AsCall().FunctionName() != operators.LogicalAnd {
			return false
		}
		var path []string
		e := loop.IterRange()
		for e.Kind() == celast.SelectKind {
			path = append(path, e.AsSelect().FieldName())
			e = e.AsSelect().Operand()
		}
		if len(path) == 0 || e.Kind() != celast.IdentKind || e.AsIdent() != "object" {
			return false
		}
		slices.Reverse(path)
		paths = append(paths, path)
		return true
	}
	for _, variable := range source.Variables {
		if !stable(variable.Expression) {
			return nil, false
		}
	}
	for _, condition := range source.MatchConditions {
		if !stable(condition.Expression) {
			return nil, false
		}
	}
	for _, validation := range source.Validations {
		if !stable(validation.Expression) || (validation.MessageExpression != "" && !stable(validation.MessageExpression)) {
			return nil, false
		}
	}
	return paths, true
}

func (d *Driver) AddTemplate(_ context.Context, ct *templates.ConstraintTemplate) error {
	source, err := pSchema.GetSourceFromTemplate(ct)
	if err != nil {
		return err
	}

	// FRICTION: Note that compilation errors are possible, but we cannot introspect to see whether any
	// occurred
	celVars := cel.OptionalVariableDeclarations{}

	// We don't want to have access to parameters for anything other than driver-defined logic, so we
	// can keep the user from accessing the full constraint schema.
	celVarsWithParameters := cel.OptionalVariableDeclarations{HasParams: true}

	vapVars := transform.AllVariablesCEL()
	vapVarsSuffix, err := source.GetVariables()
	if err != nil {
		return err
	}
	vapVars = append(vapVars, vapVarsSuffix...)
	// StrictCost is now enabled by default in MustBaseEnvSet (via StrictCostOpt in baseOpts).
	filterCompiler, err := cel.NewCompositedCompiler(environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()))
	if err != nil {
		return err
	}
	filterCompiler.CompileAndStoreVariables(vapVars, celVarsWithParameters, environment.StoredExpressions)

	failurePolicy, err := source.GetFailurePolicy()
	if err != nil {
		return err
	}

	matchAccessors, err := source.GetMatchConditions()
	if err != nil {
		return err
	}
	var matcher matchconditions.Matcher
	if len(matchAccessors) > 0 {
		matcher = matchconditions.NewMatcher(filterCompiler.CompileCondition(matchAccessors, celVars, environment.StoredExpressions), failurePolicy, "validatingadmissionpolicy", "vap-matcher", ct.GetName())
	}

	validationAccessors, err := source.GetValidations()
	if err != nil {
		return err
	}

	messageAccessors, err := source.GetMessageExpressions()
	if err != nil {
		return err
	}
	// A nil accessor reserves a validation's position. Drop the whole slice
	// only when CEL can skip message evaluation for every validation.
	if !slices.ContainsFunc(messageAccessors, func(a cel.ExpressionAccessor) bool { return a != nil }) {
		messageAccessors = nil
	}

	validator := validating.NewValidator(
		filterCompiler.CompileCondition(validationAccessors, celVars, environment.StoredExpressions),
		matcher,
		filterCompiler.CompileCondition(nil, celVars, environment.StoredExpressions),
		filterCompiler.CompileCondition(messageAccessors, celVars, environment.StoredExpressions),
		failurePolicy,
		nil,
	)

	listPaths, stable := stableInputs(source)
	d.mux.Lock()
	defer d.mux.Unlock()
	// Updates to the same template do not replay its Constraints.
	params := make(map[string]*paramsCache)
	if old := d.validators[ct.GetName()]; old != nil {
		params = old.params
	}
	d.validators[ct.GetName()] = &validatorWrapper{
		params:    params,
		validator: validator,
		cacheable: *failurePolicy == admissionregistrationv1.Fail && stable,
		listPaths: listPaths,
	}
	return nil
}

func (d *Driver) RemoveTemplate(_ context.Context, ct *templates.ConstraintTemplate) error {
	d.mux.Lock()
	defer d.mux.Unlock()
	delete(d.validators, ct.GetName())
	return nil
}

func (d *Driver) AddConstraint(_ context.Context, constraint *unstructured.Unstructured) error {
	if constraint == nil {
		return nil
	}
	d.mux.Lock()
	defer d.mux.Unlock()
	if v := d.validators[strings.ToLower(constraint.GetKind())]; v != nil {
		v.params[constraint.GetName()] = &paramsCache{}
	}
	return nil
}

func (d *Driver) RemoveConstraint(_ context.Context, constraint *unstructured.Unstructured) error {
	if constraint == nil {
		return nil
	}
	d.mux.Lock()
	defer d.mux.Unlock()
	if v := d.validators[strings.ToLower(constraint.GetKind())]; v != nil {
		delete(v.params, constraint.GetName())
	}
	return nil
}

func (d *Driver) AddData(_ context.Context, _ string, _ storage.Path, _ interface{}) error {
	return nil
}

func (d *Driver) RemoveData(_ context.Context, _ string, _ storage.Path) error {
	return nil
}

func (d *Driver) Query(ctx context.Context, target string, constraints []*unstructured.Unstructured, review interface{}, opts ...reviews.ReviewOpt) (*drivers.QueryResponse, error) {
	cfg := &reviews.ReviewCfg{}
	for _, opt := range opts {
		opt(cfg)
	}

	d.mux.RLock()
	defer d.mux.RUnlock()

	var statsEntries []*instrumentation.StatsEntry

	arGetter, ok := review.(ARGetter)
	if !ok {
		return nil, errors.New("cannot convert review to ARGetter")
	}
	aRequest := arGetter.GetAdmissionRequest()
	audit, _ := review.(auditObjectGetter)
	var object, oldObject *unstructured.Unstructured
	var namespace *corev1.Namespace
	if audit != nil {
		object, namespace = audit.GetAuditObject()
	}
	if object == nil {
		audit = nil
		if admission, ok := review.(admissionObjectGetter); ok {
			object, oldObject, namespace = admission.GetAdmissionObjects()
		}
	}
	// Gatekeeper sets Object to oldObject on DELETE requests
	// however, Kubernetes does not do this for ValidatingAdmissionPolicy.
	// in order for evaluation in both environments to behave identically,
	// we must be sure that Object is unset on DELETE. Users who need
	// the "if DELETE Object == OldObject" behavior should use the
	// `variables.anyObject` variable instead.
	if aRequest.Operation == admissionv1.Delete {
		// Other drivers may still need the target's original delete review.
		request := *aRequest
		aRequest = &request
		aRequest.Object = runtime.RawExtension{}
		object = nil
	}
	versionedAttr, err := transform.RequestToVersionedAttributesWithObjects(aRequest, object, oldObject)
	if err != nil {
		return nil, err
	}

	// The review option controls namespaceObject visibility even when audit
	// supplied a typed namespace for matching.
	if cfg.Namespace == nil {
		namespace = nil
	} else if namespace == nil {
		namespace, err = mapToNamespace(cfg.Namespace)
		if err != nil {
			log.Error(err, "failed to convert namespace to corev1.Namespace, continuing without namespace")
			namespace = nil
		}
	}

	results := []*types.Result{}

	for _, constraint := range constraints {
		evalStartTime := time.Now()
		// template name is the lowercase of its kind
		wrappedValidator := d.validators[strings.ToLower(constraint.GetKind())]
		if wrappedValidator == nil {
			return nil, fmt.Errorf("unknown constraint template validator: %s", constraint.GetKind())
		}

		validator := wrappedValidator.validator

		// this should never happen, but best not to panic if the pointer is ever nil.
		if validator == nil {
			return nil, fmt.Errorf("nil validator for constraint template %v", strings.ToLower(constraint.GetKind()))
		}

		if audit != nil && object != nil {
			for _, path := range wrappedValidator.listPaths {
				value, _, _ := unstructured.NestedFieldNoCopy(object.Object, path...)
				if _, ok := value.([]any); !ok {
					audit.DisableAuditCache()
					break
				}
			}
		}
		params := wrappedValidator.params[constraint.GetName()].get(constraint)
		response := validator.Validate(ctx, versionedAttr.GetResource(), versionedAttr, params, namespace, celAPI.PerCallLimit, nil)

		for _, decision := range response.Decisions {
			if decision.Action == validating.ActionDeny {
				results = append(results, &types.Result{
					Target:     target,
					Msg:        decision.Message,
					Constraint: constraint,
				})
			}
		}
		evalElapsedTime := time.Since(evalStartTime)
		if d.gatherStats || (cfg != nil && cfg.StatsEnabled) {
			statsEntries = append(statsEntries,
				&instrumentation.StatsEntry{
					Scope:    instrumentation.ConstraintScope,
					StatsFor: fmt.Sprintf("%s/%s", constraint.GetKind(), constraint.GetName()),
					Stats: []*instrumentation.Stat{
						{
							Name:  runTimeNS,
							Value: evalElapsedTime.Nanoseconds(),
							Source: instrumentation.Source{
								Type:  instrumentation.EngineSourceType,
								Value: pSchema.Name,
							},
						},
					},
				})
		}
	}
	return &drivers.QueryResponse{Results: results, StatsEntries: statsEntries}, nil
}

func (d *Driver) Dump(_ context.Context) (string, error) {
	return "", nil
}

func (d *Driver) GetDescriptionForStat(statName string) (string, error) {
	switch statName {
	case runTimeNS:
		return runTimeNSDescription, nil
	default:
		return "", fmt.Errorf("unknown stat name for K8sNativeValidation: %s", statName)
	}
}

type ARGetter interface {
	GetAdmissionRequest() *admissionv1.AdmissionRequest
}

type auditObjectGetter interface {
	GetAuditObject() (*unstructured.Unstructured, *corev1.Namespace)
	DisableAuditCache()
}

type admissionObjectGetter interface {
	GetAdmissionObjects() (*unstructured.Unstructured, *unstructured.Unstructured, *corev1.Namespace)
}

type IsAdmissionGetter interface {
	IsAdmissionRequest() bool
}

// mapToNamespace converts a map[string]interface{} representation of a namespace
// to a *corev1.Namespace. This is used to pass the namespace object to the CEL
// validator for namespaceObject support.
func mapToNamespace(ns map[string]interface{}) (*corev1.Namespace, error) {
	if ns == nil {
		return nil, nil
	}

	data, err := json.Marshal(ns)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal namespace: %w", err)
	}

	namespace := &corev1.Namespace{}
	if err := json.Unmarshal(data, namespace); err != nil {
		return nil, fmt.Errorf("failed to unmarshal namespace: %w", err)
	}

	return namespace, nil
}
