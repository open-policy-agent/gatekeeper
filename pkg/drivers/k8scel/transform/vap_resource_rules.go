package transform

import (
	"slices"

	admissionregistrationv1beta1 "k8s.io/api/admissionregistration/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Only use fixed core API mappings. A CRD can be removed and re-created with
// a different plural while the generated policy is still in effect.
var coreResources = map[string]corev1.ResourceName{
	"Endpoints":             "endpoints",
	"Event":                 "events",
	"LimitRange":            "limitranges",
	"Namespace":             "namespaces",
	"Node":                  "nodes",
	"PersistentVolume":      "persistentvolumes",
	"PodTemplate":           "podtemplates",
	"ServiceAccount":        "serviceaccounts",
	"ConfigMap":             corev1.ResourceConfigMaps,
	"PersistentVolumeClaim": corev1.ResourcePersistentVolumeClaims,
	"Pod":                   corev1.ResourcePods,
	"ReplicationController": corev1.ResourceReplicationControllers,
	"ResourceQuota":         corev1.ResourceQuotas,
	"Secret":                corev1.ResourceSecrets,
	"Service":               corev1.ResourceServices,
}

// specializeResourceRules lets the API server skip CEL for unrelated requests.
// Keep the kind condition as the authoritative check. Only specialize the
// chart's wildcard rule shape and leave custom routing and conversions intact.
func specializeResourceRules(match *admissionregistrationv1beta1.MatchResources, constraint *unstructured.Unstructured) {
	if match.MatchPolicy == nil || *match.MatchPolicy != admissionregistrationv1beta1.Exact || len(match.ResourceRules) != 1 {
		return
	}
	rule := match.ResourceRules[0]
	if !slices.Equal(rule.APIGroups, []string{"*"}) {
		return
	}
	index := slices.Index(rule.Resources, "*")
	if index < 0 {
		return
	}
	groups, resources := constraintResourceFilter(constraint)
	if len(groups) == 0 {
		return
	}
	match.ResourceRules[0].APIGroups = groups
	match.ResourceRules[0].Resources = resources

	// Subresource kinds can belong to a different group than their parent
	// resource (e.g. policy/Eviction on core pods/eviction). Preserve their
	// original scope without changing the cached webhook's resources.
	if len(rule.Resources) > 1 {
		rule.Resources = slices.Delete(slices.Clone(rule.Resources), index, index+1)
		match.ResourceRules = append(match.ResourceRules, rule)
	}
}

func constraintResourceFilter(constraint *unstructured.Unstructured) ([]string, []string) {
	entries, _, err := unstructured.NestedSlice(constraint.Object, "spec", "match", "kinds")
	if err != nil || len(entries) == 0 {
		return nil, nil
	}
	groups := sets.New[string]()
	resources := sets.New[string]()
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			return nil, nil
		}
		apiGroups, _, err := unstructured.NestedStringSlice(entry, "apiGroups")
		if err != nil || len(apiGroups) == 0 {
			return nil, nil
		}
		for _, group := range apiGroups {
			if group == "*" || (group != "" && len(validation.IsDNS1123Subdomain(group)) > 0) {
				return nil, nil
			}
			groups.Insert(group)
		}
		kinds, _, err := unstructured.NestedStringSlice(entry, "kinds")
		if err != nil {
			return nil, nil
		}
		if len(kinds) == 0 {
			resources.Insert("*")
		}
		for _, kind := range kinds {
			if resource, found := coreResources[kind]; found {
				resources.Insert(string(resource))
			} else {
				resources.Insert("*")
			}
		}
	}
	if groups.Len() != 1 || !groups.Has("") || resources.Has("*") {
		return sets.List(groups), []string{"*"}
	}
	return sets.List(groups), sets.List(resources)
}
