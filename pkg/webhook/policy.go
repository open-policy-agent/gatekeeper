/*

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package webhook

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/open-policy-agent/cert-controller/pkg/rotator"
	externaldataUnversioned "github.com/open-policy-agent/frameworks/constraint/pkg/apis/externaldata/unversioned"
	constraintclient "github.com/open-policy-agent/frameworks/constraint/pkg/client"
	"github.com/open-policy-agent/frameworks/constraint/pkg/client/reviews"
	"github.com/open-policy-agent/frameworks/constraint/pkg/core/templates"
	"github.com/open-policy-agent/frameworks/constraint/pkg/externaldata"
	rtypes "github.com/open-policy-agent/frameworks/constraint/pkg/types"
	"github.com/open-policy-agent/gatekeeper/v3/apis"
	expansionunversioned "github.com/open-policy-agent/gatekeeper/v3/apis/expansion/unversioned"
	mutationsunversioned "github.com/open-policy-agent/gatekeeper/v3/apis/mutations/unversioned"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/expansion"
	exportutil "github.com/open-policy-agent/gatekeeper/v3/pkg/export/util"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/keys"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/logging"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assign"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assignimage"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/assignmeta"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/mutators/modifyset"
	mutationtypes "github.com/open-policy-agent/gatekeeper/v3/pkg/mutation/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/operations"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/target"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	clientcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// httpStatusWarning is the HTTP return code for displaying warning messages in admission webhook (supported in Kubernetes v1.19+)
// https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#response
const httpStatusWarning = 299

const (
	lastAppliedConfigurationAnnKey = "kubectl.kubernetes.io/last-applied-configuration"
)

var maxServingThreads = flag.Int("max-serving-threads", -1, "cap the number of threads handling non-trivial requests, -1 caps the number of threads to GOMAXPROCS. Defaults to -1.")

func init() {
	AddToManagerFuncs = append(AddToManagerFuncs, AddPolicyWebhook)
	if err := apis.AddToScheme(runtimeScheme); err != nil {
		log.Error(err, "unable to add to scheme")
		panic(err)
	}
}

// Explicitly list known subresources except "status" and "namespaces/finalize".
// Status updates increase load, and intercepting namespace finalization can prevent namespace deletion.
// Include "services/status" for constraints that mitigate CVE-2020-8554.
// You can find the current list of subresources in the Kubernetes API discovery data.
// +kubebuilder:webhook:verbs=create;update,path=/v1/admit,mutating=false,failurePolicy=ignore,groups=*,resources=*;pods/ephemeralcontainers;pods/exec;pods/log;pods/eviction;pods/portforward;pods/proxy;pods/attach;pods/binding;pods/resize;deployments/scale;replicasets/scale;statefulsets/scale;replicationcontrollers/scale;serviceaccounts/token;services/proxy;nodes/proxy;certificatesigningrequests/approval;services/status,versions=*,name=validation.gatekeeper.sh,sideEffects=None,admissionReviewVersions=v1;v1beta1,matchPolicy=Exact
// +kubebuilder:rbac:groups=*,resources=*,verbs=get;list;watch

// AddPolicyWebhook registers the policy webhook server with the manager.
func AddPolicyWebhook(mgr manager.Manager, deps Dependencies) error {
	if !operations.IsAssigned(operations.Webhook) {
		return nil
	}
	reporter, err := newStatsReporter()
	if err != nil {
		return err
	}
	log := log.WithValues("hookType", "validation")
	eventBroadcaster := record.NewBroadcaster()
	kubeClient := kubernetes.NewForConfigOrDie(mgr.GetConfig())
	eventBroadcaster.StartRecordingToSink(&clientcorev1.EventSinkImpl{Interface: kubeClient.CoreV1().Events("")})
	recorder := eventBroadcaster.NewRecorder(
		scheme.Scheme,
		corev1.EventSource{Component: "gatekeeper-webhook"})
	var admissionExporter admissionViolationExporter
	if exportutil.AdmissionExportEnabledForProcess() {
		if deps.ExportSystem == nil {
			return errors.New("admission violation export requires an export system")
		}
		if deps.GetPod == nil {
			return errors.New("admission violation export requires a pod getter")
		}
		statusReporter := &connectionStatusReporter{
			reader: mgr.GetAPIReader(),
			writer: mgr.GetClient(),
			scheme: mgr.GetScheme(),
			getPod: deps.GetPod,
		}
		queuedExporter := newQueuedAdmissionViolationExporter(deps.ExportSystem, exportutil.AdmissionConnectionName(), exportutil.AdmissionChannelName(), log, reporter, statusReporter)
		if err := mgr.Add(queuedExporter); err != nil {
			return err
		}
		admissionExporter = queuedExporter
	}
	handler := &validationHandler{
		opa:                                     deps.OpaClient,
		mutationSystem:                          deps.MutationSystem,
		expansionSystem:                         deps.ExpansionSystem,
		admissionExporter:                       admissionExporter,
		emitAdmissionAuditAnnotations:           util.GetEmitAdmissionAuditAnnotations(),
		admissionAuditAnnotationsIncludeSuccess: util.GetAdmissionAuditAnnotationsIncludeSuccess(),
		webhookHandler: webhookHandler{
			client:          mgr.GetClient(),
			reader:          mgr.GetAPIReader(),
			reporter:        reporter,
			processExcluder: deps.ProcessExcluder,
			eventRecorder:   recorder,
			gkNamespace:     util.GetNamespace(),
		},
		log: log,
	}
	threadCount := *maxServingThreads
	if threadCount < 1 {
		threadCount = runtime.GOMAXPROCS(-1)
	}
	handler.semaphore = make(chan struct{}, threadCount)
	wh := &admission.Webhook{Handler: handler}
	mgr.GetWebhookServer().Register("/v1/admit", wh)
	return nil
}

var _ admission.Handler = &validationHandler{}

type validationHandler struct {
	webhookHandler
	opa                                     *constraintclient.Client
	scope                                   atomic.Pointer[target.KindScope]
	lastNamespace                           atomic.Pointer[namespaceOption]
	mutationSystem                          *mutation.System
	expansionSystem                         *expansion.System
	admissionExporter                       admissionViolationExporter
	emitAdmissionAuditAnnotations           bool
	admissionAuditAnnotationsIncludeSuccess bool
	semaphore                               chan struct{}
	log                                     logr.Logger
}

// Handle the validation request
// nolint: gocritic // Must accept admission.Request as a struct to satisfy Handler interface.
func (h *validationHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	timeStart := time.Now()

	if isGkServiceAccount(req.UserInfo) {
		return admission.Allowed("Gatekeeper does not self-manage")
	}

	if userErr, err := h.validateGatekeeperResources(ctx, &req); err != nil {
		var code int32
		if userErr {
			code = http.StatusUnprocessableEntity
		} else {
			code = http.StatusInternalServerError
		}
		return admission.Errored(code, err)
	}

	requestResponse := unknownResponse
	defer func() {
		if h.reporter != nil {
			isDryRun := "false"
			if req.DryRun != nil && *req.DryRun {
				isDryRun = "true"
			}
			if err := h.reporter.ReportValidationRequest(ctx, requestResponse, isDryRun, time.Since(timeStart)); err != nil {
				h.log.Error(err, "failed to report request")
			}
		}
	}()

	// namespace is excluded from webhook using config
	isExcludedNamespace, err := h.skipExcludedNamespace(&req.AdmissionRequest, process.Webhook)
	if err != nil {
		h.log.Error(err, "error while excluding namespace")
	}

	if isExcludedNamespace {
		requestResponse = allowResponse
		return admission.Allowed("Namespace is set to be ignored by Gatekeeper config")
	}

	resp, err := h.reviewRequest(ctx, &req)
	if err != nil {
		h.log.Error(err, "error executing query")
		requestResponse = errorResponse
		return admission.Errored(http.StatusInternalServerError, err)
	}

	if *logStatsAdmission {
		logging.LogStatsEntries(
			h.opa,
			h.log.WithValues(
				logging.Semantic, true,
				logging.Process, "admission",
				logging.EventType, "review_response_stats",
				logging.ResourceGroup, req.Kind.Group,
				logging.ResourceAPIVersion, req.Kind.Version,
				logging.ResourceKind, req.Kind.Kind,
				logging.ResourceNamespace, req.Namespace,
				logging.RequestUsername, req.UserInfo.Username,
			),
			resp.StatsEntries, "admission review request stats",
		)
	}

	res := resp.Results()
	denyMsgs, warnMsgs, auditResults := h.processValidationResults(res, &req)
	var auditAnnotations map[string]string
	if h.emitAdmissionAuditAnnotations && (h.admissionAuditAnnotationsIncludeSuccess || auditResults.totalViolations > 0) {
		auditAnnotations, err = buildAdmissionAuditAnnotations(len(denyMsgs) == 0, auditResults)
		if err != nil {
			h.log.Error(err, "failed to build admission audit annotation")
		}
	}

	if len(denyMsgs) > 0 {
		requestResponse = denyResponse
		return admission.Response{
			AdmissionResponse: admissionv1.AdmissionResponse{
				Allowed: false,
				Result: &metav1.Status{
					Reason:  metav1.StatusReasonForbidden,
					Code:    http.StatusForbidden,
					Message: strings.Join(denyMsgs, "\n"),
				},
				Warnings:         warnMsgs,
				AuditAnnotations: auditAnnotations,
			},
		}
	}

	requestResponse = allowResponse
	vResp := admission.Response{
		AdmissionResponse: admissionv1.AdmissionResponse{
			Allowed: true,
			Result: &metav1.Status{
				Code: http.StatusOK,
			},
			Warnings:         warnMsgs,
			AuditAnnotations: auditAnnotations,
		},
	}
	if len(warnMsgs) > 0 {
		vResp.Result.Code = httpStatusWarning
	}
	return vResp
}

func (h *validationHandler) processValidationResults(res []*rtypes.Result, req *admission.Request) ([]string, []string, admissionAuditResults) {
	var denyMsgs, warnMsgs []string
	var auditResults admissionAuditResults
	resourceName := req.Name
	obj := &unstructured.Unstructured{}
	objectDecoded := false
	decodeObject := func(export bool) {
		if objectDecoded {
			return
		}
		objectDecoded = true
		rawObj := getReqObject(req)
		if len(rawObj) > 0 {
			decodedObj := &unstructured.Unstructured{}
			if _, _, err := deserializer.Decode(rawObj, nil, decodedObj); err != nil {
				if export {
					h.log.Error(err, "failed to decode admission request object for violation export")
				}
			} else {
				obj = decodedObj
			}
		}
		// On a CREATE operation, the client may omit name and rely on the
		// server to generate the name.
		if resourceName == "" {
			resourceName = obj.GetName()
		}
	}
	if len(res) > 0 && (*logDenies || *emitAdmissionEvents) {
		decodeObject(h.admissionExporter != nil)
	}

	var exportMessage exportutil.ExportMsg
	exportMessageInitialized := false
	baseExportMessage := func() *exportutil.ExportMsg {
		if !exportMessageInitialized {
			decodeObject(true)
			exportMessage = newAdmissionViolationExportMessage(req, obj)
			exportMessageInitialized = true
		}
		return &exportMessage
	}
	for _, result := range res {
		if result == nil || result.Constraint == nil {
			if h.admissionExporter != nil || h.emitAdmissionAuditAnnotations {
				h.log.Error(errors.New("constraint is nil"), "skipping invalid admission violation result")
			}
			continue
		}
		actions, valid := h.validatedEnforcementActions(result)
		if !valid {
			continue
		}
		if h.emitAdmissionAuditAnnotations {
			auditResults.add(result, actions)
		}
		if h.admissionExporter != nil {
			h.exportAdmissionViolation(result, actions, baseExportMessage)
		}
		if len(actions) == 0 && !*logDenies && !*emitAdmissionEvents {
			switch result.EnforcementAction {
			case string(util.Deny):
				denyMsgs = append(denyMsgs, validationMessage(result.Constraint.GetName(), result.Msg))
			case string(util.Warn):
				warnMsgs = append(warnMsgs, validationMessage(result.Constraint.GetName(), result.Msg))
			}
			continue
		}

		if *logDenies {
			h.log.WithValues(
				logging.Semantic, true,
				logging.Process, "admission",
				logging.Details, result.Metadata["details"],
				logging.EventType, "violation",
				logging.ConstraintName, result.Constraint.GetName(),
				logging.ConstraintGroup, result.Constraint.GroupVersionKind().Group,
				logging.ConstraintAPIVersion, result.Constraint.GroupVersionKind().Version,
				logging.ConstraintKind, result.Constraint.GetKind(),
				logging.ConstraintAction, result.EnforcementAction,
				logging.ConstraintEnforcementActions, actions,
				logging.ResourceGroup, req.AdmissionRequest.Kind.Group,
				logging.ResourceAPIVersion, req.AdmissionRequest.Kind.Version,
				logging.ResourceKind, req.AdmissionRequest.Kind.Kind,
				logging.ResourceNamespace, req.AdmissionRequest.Namespace,
				logging.ResourceName, resourceName,
				logging.RequestUsername, req.AdmissionRequest.UserInfo.Username,
			).Info(
				fmt.Sprintf("denied admission: %s", result.Msg))
		}
		if *emitAdmissionEvents {
			annotations := map[string]string{
				logging.Process:                      "admission",
				logging.EventType:                    "violation",
				logging.ConstraintName:               result.Constraint.GetName(),
				logging.ConstraintGroup:              result.Constraint.GroupVersionKind().Group,
				logging.ConstraintAPIVersion:         result.Constraint.GroupVersionKind().Version,
				logging.ConstraintKind:               result.Constraint.GetKind(),
				logging.ConstraintAction:             result.EnforcementAction,
				logging.ConstraintEnforcementActions: strings.Join(actions, ","),
				logging.ResourceGroup:                req.Kind.Group,
				logging.ResourceAPIVersion:           req.Kind.Version,
				logging.ResourceKind:                 req.Kind.Kind,
				logging.ResourceNamespace:            req.Namespace,
				logging.ResourceName:                 resourceName,
				logging.RequestUsername:              req.UserInfo.Username,
			}

			if len(actions) == 0 {
				actions = append(actions, result.EnforcementAction)
			}
			for _, action := range actions {
				var eventMsg, reason string
				switch action {
				case string(util.Dryrun):
					eventMsg = "Dryrun violation"
					reason = "DryrunViolation"
				case string(util.Warn):
					eventMsg = "Admission webhook \"validation.gatekeeper.sh\" raised a warning for this request"
					reason = "WarningAdmission"
				default:
					eventMsg = "Admission webhook \"validation.gatekeeper.sh\" denied request"
					reason = "FailedAdmission"
				}

				ref := getViolationRef(h.gkNamespace, req.Kind.Kind, resourceName, obj.GetNamespace(), obj.GetResourceVersion(), obj.GetUID(), result.Constraint.GetKind(), result.Constraint.GetName(), result.Constraint.GetNamespace(), *admissionEventsInvolvedNamespace)

				if *admissionEventsInvolvedNamespace {
					h.eventRecorder.AnnotatedEventf(ref, annotations, corev1.EventTypeWarning, reason, "%s, Constraint: %s, Message: %s", eventMsg, result.Constraint.GetName(), result.Msg)
				} else {
					h.eventRecorder.AnnotatedEventf(ref, annotations, corev1.EventTypeWarning, reason, "%s, Resource Namespace: %s, Constraint: %s, Message: %s", eventMsg, req.Namespace, result.Constraint.GetName(), result.Msg)
				}
			}
		}
		if len(actions) == 0 {
			actions = append(actions, result.EnforcementAction)
		}
		for _, action := range actions {
			if action == string(util.Deny) {
				denyMsgs = append(denyMsgs, validationMessage(result.Constraint.GetName(), result.Msg))
			}

			if action == string(util.Warn) {
				warnMsgs = append(warnMsgs, validationMessage(result.Constraint.GetName(), result.Msg))
			}
		}
	}
	return denyMsgs, warnMsgs, auditResults
}

func validationMessage(constraintName, msg string) string {
	return "[" + constraintName + "] " + msg
}

// newAdmissionViolationExportMessage prepares the fields shared by all
// violation records emitted for an admission request.
func newAdmissionViolationExportMessage(req *admission.Request, obj *unstructured.Unstructured) exportutil.ExportMsg {
	timestamp := time.Now().UTC().Format(time.RFC3339Nano)
	requestID := string(req.UID)
	if requestID == "" {
		requestID = timestamp
	}
	// Prefer the resource and subresource from the original API request. These may
	// differ from Resource and SubResource when equivalent matching performs conversion.
	requestResource := req.Resource.Resource
	requestSubresource := req.SubResource
	if req.RequestResource != nil {
		requestResource = req.RequestResource.Resource
		requestSubresource = req.RequestSubResource
	}
	dryRun := req.DryRun != nil && *req.DryRun
	resourceNamespace := req.Namespace
	if resourceNamespace == "" {
		resourceNamespace = obj.GetNamespace()
	}
	resourceName := req.Name
	if resourceName == "" {
		resourceName = obj.GetName()
	}

	return exportutil.ExportMsg{
		ID:                 requestID,
		EventType:          exportutil.AdmissionViolationEventType,
		ResourceGroup:      req.Kind.Group,
		ResourceAPIVersion: req.Kind.Version,
		ResourceKind:       req.Kind.Kind,
		ResourceNamespace:  resourceNamespace,
		ResourceName:       resourceName,
		ResourceLabels:     obj.GetLabels(),
		Timestamp:          timestamp,
		Operation:          string(req.Operation),
		RequestResource:    requestResource,
		RequestSubresource: requestSubresource,
		RequestUsername:    req.UserInfo.Username,
		RequestUserUID:     req.UserInfo.UID,
		RequestUserGroups:  req.UserInfo.Groups,
		DryRun:             &dryRun,
	}
}

// exportAdmissionViolation emits one best-effort record for an already
// validated result. Export remains asynchronous and cannot change the response.
func (h *validationHandler) exportAdmissionViolation(result *rtypes.Result, actions []string, baseMessage func() *exportutil.ExportMsg) {
	h.admissionExporter.TryExport(func() *exportutil.ExportMsg {
		base := baseMessage()
		scopedActions := result.ScopedEnforcementActions
		if result.EnforcementAction == string(util.Scoped) {
			scopedActions = actions
		}
		var details interface{}
		if result.Metadata != nil {
			details = result.Metadata["details"]
		}

		message := *base
		message.Details = details
		message.Group = result.Constraint.GroupVersionKind().Group
		message.Version = result.Constraint.GroupVersionKind().Version
		message.Kind = result.Constraint.GetKind()
		message.Name = result.Constraint.GetName()
		message.Namespace = result.Constraint.GetNamespace()
		message.Message = result.Msg
		message.EnforcementAction = result.EnforcementAction
		message.EnforcementActions = scopedActions
		message.ConstraintAnnotations = constraintAnnotations(result.Constraint)
		return &message
	})
}

// validatedEnforcementActions returns the actions shared by response handling
// and export so all result processing uses the same validated values.
func (h *validationHandler) validatedEnforcementActions(result *rtypes.Result) ([]string, bool) {
	if result == nil || result.Constraint == nil {
		return nil, false
	}
	var actions []string
	switch result.EnforcementAction {
	case string(util.Scoped):
		for _, action := range result.ScopedEnforcementActions {
			if err := util.ValidateEnforcementAction(util.EnforcementAction(action), result.Constraint.Object); err != nil {
				h.log.Error(err, "error validating enforcement action", "skipping enforcement action", action, "constraint", result.Constraint.GetName())
				continue
			}
			actions = append(actions, action)
		}
		return actions, len(actions) > 0
	default:
		if err := util.ValidateEnforcementAction(util.EnforcementAction(result.EnforcementAction), result.Constraint.Object); err != nil {
			h.log.Error(err, "error validating enforcement action", "skipping enforcement action", result.EnforcementAction, "constraint", result.Constraint.GetName())
			return nil, false
		}
		return nil, true
	}
}

// constraintAnnotations omits kubectl's potentially large serialized object
// while preserving policy and provider annotations useful to consumers.
func constraintAnnotations(constraint *unstructured.Unstructured) map[string]string {
	annotations := constraint.GetAnnotations()
	if len(annotations) == 0 {
		return nil
	}
	filtered := make(map[string]string, len(annotations))
	for key, value := range annotations {
		if key == lastAppliedConfigurationAnnKey {
			continue
		}
		filtered[key] = value
	}
	return filtered
}

// validateGatekeeperResources returns whether an issue is user error (vs internal) and any errors
// validating internal resources.
func (h *validationHandler) validateGatekeeperResources(ctx context.Context, req *admission.Request) (bool, error) {
	if !h.isGatekeeperResource(req) {
		return false, nil
	}

	if req.Operation == admissionv1.Delete && req.Name == "" {
		// Allow the general DELETE of resources like "/apis/config.gatekeeper.sh/v1alpha1/namespaces/<ns>/configs"
		return true, nil
	}

	// Status resource names are generated from the controller pod name plus the
	// backing object identity (for example, template or constraint name), so
	// valid status object names can exceed 63 characters.
	if req.Kind.Group != "status.gatekeeper.sh" && len(req.Name) > 63 {
		return false, fmt.Errorf("resource cannot have metadata.name larger than 63 char; length: %d", len(req.Name))
	}

	gvk := req.Kind
	switch {
	case gvk.Group == "templates.gatekeeper.sh" && gvk.Kind == "ConstraintTemplate":
		return h.validateTemplate(ctx, req)
	case gvk.Group == "expansion.gatekeeper.sh" && gvk.Kind == "ExpansionTemplate":
		return h.validateExpansionTemplate(req)
	case gvk.Group == "constraints.gatekeeper.sh":
		return h.validateConstraint(req)
	case gvk.Group == "config.gatekeeper.sh" && gvk.Kind == "Config":
		if err := h.validateConfigResource(req); err != nil {
			return true, err
		}
	case gvk.Group == mutationsGroup && gvk.Kind == "AssignMetadata":
		return h.validateAssignMetadata(req)
	case gvk.Group == mutationsGroup && gvk.Kind == "Assign":
		return h.validateAssign(req)
	case gvk.Group == mutationsGroup && gvk.Kind == "ModifySet":
		return h.validateModifySet(req)
	case gvk.Group == mutationsGroup && gvk.Kind == "AssignImage":
		return h.validateAssignImage(req)
	case gvk.Group == externalDataGroup && gvk.Kind == "Provider":
		return h.validateProvider(req)
	}

	return false, nil
}

// validateTemplate validates the ConstraintTemplate in the Request.
// Returns an error if the ConstraintTemplate fails validation.
// The returned boolean is only true if error is non-nil and is a result of user
// error.
func (h *validationHandler) validateTemplate(ctx context.Context, req *admission.Request) (bool, error) {
	templ, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}

	unversioned := &templates.ConstraintTemplate{}
	err = runtimeScheme.Convert(templ, unversioned, nil)
	if err != nil {
		return false, err
	}

	for _, target := range unversioned.Spec.Targets {
		if target.Operations != nil {
			for _, op := range target.Operations {
				if string(op) == "*" && len(target.Operations) > 1 {
					return false, fmt.Errorf("if '*' is present, must not specify other operations")
				}
			}
		}
	}

	// Ensure that it is possible to generate a CRD for this ConstraintTemplate.
	_, err = h.opa.CreateCRD(ctx, unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func getReqObject(req *admission.Request) []byte {
	if req.Operation == admissionv1.Delete {
		return req.OldObject.Raw
	}
	return req.Object.Raw
}

func (h *validationHandler) validateConstraint(req *admission.Request) (bool, error) {
	obj := &unstructured.Unstructured{}
	if _, _, err := deserializer.Decode(getReqObject(req), nil, obj); err != nil {
		return false, err
	}
	if err := h.opa.ValidateConstraint(obj); err != nil {
		return true, err
	}

	enforcementActionString, found, err := unstructured.NestedString(obj.Object, "spec", "enforcementAction")
	if err != nil {
		return false, err
	}
	enforcementAction := util.EnforcementAction(enforcementActionString)
	if found && enforcementAction != "" {
		if !*disableEnforcementActionValidation {
			err = util.ValidateEnforcementAction(enforcementAction, obj.Object)
			if err != nil {
				return false, err
			}
		}
	} else {
		return true, nil
	}
	return false, nil
}

func (h *validationHandler) validateExpansionTemplate(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	unversioned := &expansionunversioned.ExpansionTemplate{}
	if err := runtimeScheme.Convert(obj, unversioned, nil); err != nil {
		return false, err
	}
	err = expansion.ValidateTemplate(unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func (h *validationHandler) validateConfigResource(req *admission.Request) error {
	if req.Name != keys.Config.Name {
		return fmt.Errorf("config resource must have name 'config'")
	}
	return nil
}

func (h *validationHandler) validateAssignMetadata(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	unversioned := &mutationsunversioned.AssignMetadata{}
	if err := runtimeScheme.Convert(obj, unversioned, nil); err != nil {
		return false, err
	}
	err = assignmeta.IsValidAssignMetadata(unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func (h *validationHandler) validateAssign(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	unversioned := &mutationsunversioned.Assign{}
	if err := runtimeScheme.Convert(obj, unversioned, nil); err != nil {
		return false, err
	}
	err = assign.IsValidAssign(unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func (h *validationHandler) validateAssignImage(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	unversioned := &mutationsunversioned.AssignImage{}
	if err := runtimeScheme.Convert(obj, unversioned, nil); err != nil {
		return false, err
	}
	err = assignimage.IsValidAssignImage(unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func (h *validationHandler) validateModifySet(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	unversioned := &mutationsunversioned.ModifySet{}
	if err := runtimeScheme.Convert(obj, unversioned, nil); err != nil {
		return false, err
	}
	err = modifyset.IsValidModifySet(unversioned)
	if err != nil {
		return true, err
	}

	return false, nil
}

func (h *validationHandler) validateProvider(req *admission.Request) (bool, error) {
	obj, _, err := deserializer.Decode(getReqObject(req), nil, nil)
	if err != nil {
		return false, err
	}
	provider := &externaldataUnversioned.Provider{}
	if err := runtimeScheme.Convert(obj, provider, nil); err != nil {
		return false, err
	}

	// Ensure that it is possible to insert the Provider into the cache.
	cache := externaldata.NewCache()
	if err := cache.Upsert(provider); err != nil {
		return true, err
	}
	return false, nil
}

func (h *validationHandler) reviewRequest(ctx context.Context, req *admission.Request) (*rtypes.Responses, error) {
	// if we have a maximum number of concurrent serving goroutines, try to acquire
	// a lock and block until we succeed
	if h.semaphore != nil {
		select {
		case h.semaphore <- struct{}{}:
			defer func() {
				<-h.semaphore
			}()
		case <-ctx.Done():
			return nil, errors.New("serving context canceled, aborting request")
		}
	}

	trace, dump := h.tracingLevel(ctx, req)
	if !trace && !*logStatsAdmission && h.skipUnmatchedReview(ctx, req) {
		return rtypes.NewResponses(), nil
	}

	review, err := h.createReviewForRequest(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create augmentedReview: %w", err)
	}

	resultants, err := h.expandRequest(req, review)
	if err != nil {
		return nil, err
	}

	resp, err := h.review(ctx, review, review.Namespace, trace, dump)
	if err != nil {
		return nil, fmt.Errorf("error reviewing resource %s: %w", req.Name, err)
	}

	for _, res := range resultants {
		resultantResp, err := h.review(ctx, createReviewForResultant(res.Obj, review.Namespace, req.Operation), review.Namespace, trace, dump)
		if err != nil {
			return nil, fmt.Errorf("error reviewing resultant resource: %w", err)
		}
		expansion.OverrideEnforcementAction(res.EnforcementAction, resultantResp)
		expansion.AggregateResponses(res.TemplateName, resp, resultantResp)
		expansion.AggregateStats(res.TemplateName, resp, resultantResp)
	}

	return resp, nil
}

// Exclude only kinds outside the installed webhook policies. A generated VAP
// does not imply the webhook is redundant: an unscoped constraint applies to both.
func (h *validationHandler) skipUnmatchedReview(ctx context.Context, req *admission.Request) bool {
	if (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) ||
		req.Kind.Kind == "" || req.Kind.Version == "" || h.isGatekeeperResource(req) || h.expansionSystem == nil {
		return false
	}
	scope := h.scope.Load()
	if !scope.IsCurrent(h.opa) {
		scope = target.InspectKindScope(ctx, h.opa, util.WebhookEnforcementPoint)
		if scope == nil {
			return false
		}
		h.scope.Store(scope)
	}
	gvk := schema.GroupVersionKind(req.Kind)
	if scope.Matches(gvk) || h.expansionSystem.HasTemplatesForGVK(gvk) {
		return false
	}
	if !scope.IsEmpty() {
		// Matchers use either payload's actual kind, which can differ from
		// req.Kind. Let normal review handle ambiguous or malformed input.
		if len(req.Object.Raw) == 0 {
			return false
		}
		for _, raw := range [][]byte{req.Object.Raw, req.OldObject.Raw} {
			if raw == nil {
				continue
			}
			obj := &unstructured.Unstructured{}
			if err := obj.UnmarshalJSON(raw); err != nil || obj.GroupVersionKind() != gvk {
				return false
			}
		}
	}
	return scope.IsCurrent(h.opa)
}

func (h *validationHandler) expandRequest(req *admission.Request, review *target.AugmentedReview) ([]*expansion.Resultant, error) {
	resultants := []*expansion.Resultant{}
	// Skip the expansion if admissionRequest.Obj is nil.
	rawObj := getReqObject(req)
	if rawObj == nil {
		return resultants, nil
	}

	gvk := schema.GroupVersionKind{
		Group:   req.Kind.Group,
		Version: req.Kind.Version,
		Kind:    req.Kind.Kind,
	}
	if !h.expansionSystem.HasTemplatesForGVK(gvk) {
		return resultants, nil
	}

	// Convert the request's generator resource to unstructured for expansion.
	obj := &unstructured.Unstructured{}
	if _, _, err := deserializer.Decode(rawObj, nil, obj); err != nil {
		return nil, fmt.Errorf("error decoding generator resource %s: %w", req.Name, err)
	}
	obj.SetNamespace(req.Namespace)
	obj.SetGroupVersionKind(gvk)

	// Expand the generator and apply mutators to the resultant resources.
	// The base object is not mutated, so we do not need to specify its source.
	base := &mutationtypes.Mutable{
		Object:    obj,
		Namespace: review.Namespace,
		Username:  req.UserInfo.Username,
	}
	resultants, err := h.expansionSystem.Expand(base)
	if err != nil {
		return nil, fmt.Errorf("unable to expand object: %w", err)
	}

	return resultants, nil
}

// Both drivers read the namespace map without modifying it. Keep only the
// last conversion so the cache stays bounded even on multi-tenant clusters.
// Each request still reads the current Namespace before looking here.
type namespaceOption struct {
	name     string
	uid      types.UID
	version  string
	typeMeta metav1.TypeMeta
	opt      reviews.ReviewOpt
}

func (h *validationHandler) namespaceOpt(ns *corev1.Namespace) reviews.ReviewOpt {
	if ns == nil || ns.UID == "" || ns.ResourceVersion == "" {
		return util.NamespaceReviewOpt(ns, h.log)
	}
	if last := h.lastNamespace.Load(); last != nil && last.uid == ns.UID && last.version == ns.ResourceVersion && last.name == ns.Name && last.typeMeta == ns.TypeMeta {
		return last.opt
	}
	opt := util.NamespaceReviewOpt(ns, h.log)
	if opt != nil {
		h.lastNamespace.Store(&namespaceOption{name: ns.Name, uid: ns.UID, version: ns.ResourceVersion, typeMeta: ns.TypeMeta, opt: opt})
	}
	return opt
}

func (h *validationHandler) review(ctx context.Context, review interface{}, namespace *corev1.Namespace, trace bool, dump bool) (*rtypes.Responses, error) {
	// Build review options
	opts := []reviews.ReviewOpt{
		reviews.EnforcementPoint(util.WebhookEnforcementPoint),
		reviews.Tracing(trace),
		reviews.Stats(*logStatsAdmission),
	}

	// Add namespace option if available for CEL namespaceObject and Rego input.review.namespaceObject support
	if opt := h.namespaceOpt(namespace); opt != nil {
		opts = append(opts, opt)
	}

	resp, err := h.opa.Review(ctx, review, opts...)
	if resp != nil && trace {
		h.log.Info(resp.TraceDump())
	}
	if dump {
		dump, err := h.opa.Dump(ctx)
		if err != nil {
			h.log.Error(err, "dump error")
		} else {
			h.log.Info(dump)
		}
	}

	return resp, err
}

func (h *validationHandler) createReviewForRequest(ctx context.Context, req *admission.Request) (*target.AugmentedReview, error) {
	// Coerce server-side apply admission requests into treating namespaces
	// the same way as older admission requests. See
	// https://github.com/open-policy-agent/gatekeeper/issues/792
	if req.Kind.Kind == namespaceKind && req.Kind.Group == "" {
		req.Namespace = ""
	}
	review := &target.AugmentedReview{
		AdmissionRequest: &req.AdmissionRequest,
		Source:           mutationtypes.SourceTypeOriginal,
		IsAdmission:      true,
	}
	if req.Namespace != "" {
		ns := &corev1.Namespace{}
		if err := h.client.Get(ctx, types.NamespacedName{Name: req.Namespace}, ns); err != nil {
			if !k8serrors.IsNotFound(err) {
				return nil, err
			}
			// bypass cached client and ask api-server directly
			err = h.reader.Get(ctx, types.NamespacedName{Name: req.Namespace}, ns)
			if err != nil {
				return nil, err
			}
		}
		review.Namespace = ns
	}

	return review, nil
}

func createReviewForResultant(obj *unstructured.Unstructured, ns *corev1.Namespace, operation admissionv1.Operation) *target.AugmentedUnstructured {
	return &target.AugmentedUnstructured{
		Object:    *obj,
		Namespace: ns,
		Operation: operation,
		Source:    mutationtypes.SourceTypeGenerated,
	}
}

func getViolationRef(gkNamespace, rkind, rname, rnamespace, rrv string, ruid types.UID, ckind, cname, cnamespace string, emitInvolvedNamespace bool) *corev1.ObjectReference {
	enamespace := gkNamespace
	if emitInvolvedNamespace && len(rnamespace) > 0 {
		enamespace = rnamespace
	}
	ref := &corev1.ObjectReference{
		Kind:      rkind,
		Name:      rname,
		Namespace: enamespace,
	}
	if emitInvolvedNamespace && len(ruid) > 0 && len(rrv) > 0 {
		ref.UID = ruid
		ref.ResourceVersion = rrv
	} else if !emitInvolvedNamespace {
		ref.UID = types.UID(rkind + "/" + rnamespace + "/" + rname + "/" + ckind + "/" + cnamespace + "/" + cname)
	}
	return ref
}

func AppendValidationWebhookIfEnabled(webhooks []rotator.WebhookInfo) []rotator.WebhookInfo {
	if operations.IsAssigned(operations.Webhook) {
		if *VwhName != "" {
			webhooks = append(webhooks, rotator.WebhookInfo{
				Name: *VwhName,
				Type: rotator.Validating,
			})
		}
		for _, addlVwh := range strings.Split(*AdditionalVwhNamesToRotateCerts, ",") {
			if addlVwh != *VwhName && addlVwh != "" {
				webhooks = append(webhooks, rotator.WebhookInfo{
					Name: addlVwh,
					Type: rotator.Validating,
				})
			}
		}
	}
	return webhooks
}
