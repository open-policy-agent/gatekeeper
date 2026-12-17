package target

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// RegoReviewInput reuses the objects decoded for matching. The Rego driver
// owns the top-level map and falls back to JSON if we cannot reproduce it.
func (g *gkReview) RegoReviewInput() (map[string]any, error) {
	if !g.isAdmission && g.auditReview == nil {
		return nil, nil
	}
	obj, old, _, err := gkReviewToObject(g)
	if err != nil {
		return nil, nil // preserve the normal conversion and its errors
	}
	current, ok := regoObject(obj, g.Object)
	if !ok {
		return nil, nil
	}
	previous, ok := regoObject(old, g.OldObject)
	if !ok {
		return nil, nil
	}

	review := g.regoEnvelope()
	if review == nil {
		return nil, nil
	}
	review["object"], review["oldObject"] = current, previous
	return review, nil
}

// regoEnvelope mirrors admissionv1.AdmissionRequest's JSON fields. Keep
// omitted fields distinct from explicit false, empty arrays and null.
func (g *gkReview) regoEnvelope() map[string]any {
	var options any
	if g.Options.Raw != nil || g.Options.Object != nil {
		raw, err := g.Options.MarshalJSON()
		if err != nil || json.Unmarshal(raw, &options) != nil {
			return nil
		}
	}

	review := make(map[string]any, 15)
	review["uid"] = string(g.UID)
	review["kind"] = regoKind(g.Kind)
	review["resource"] = regoResource(g.Resource)
	review["operation"] = string(g.Operation)
	review["userInfo"] = regoUserInfo(g.UserInfo)
	review["options"] = options
	if g.RequestKind != nil {
		review["requestKind"] = regoKind(*g.RequestKind)
	}
	if g.RequestResource != nil {
		review["requestResource"] = regoResource(*g.RequestResource)
	}
	if g.SubResource != "" {
		review["subResource"] = g.SubResource
	}
	if g.RequestSubResource != "" {
		review["requestSubResource"] = g.RequestSubResource
	}
	if g.Name != "" {
		review["name"] = g.Name
	}
	if g.Namespace != "" {
		review["namespace"] = g.Namespace
	}
	if g.DryRun != nil {
		review["dryRun"] = *g.DryRun
	}

	// JSON replaces invalid UTF-8. Defer to it if any string would change.
	if _, _, ok := regoValue(review); !ok {
		return nil
	}
	return review
}

func regoKind(k metav1.GroupVersionKind) map[string]any {
	return map[string]any{"group": k.Group, "version": k.Version, "kind": k.Kind}
}

func regoResource(r metav1.GroupVersionResource) map[string]any {
	return map[string]any{"group": r.Group, "version": r.Version, "resource": r.Resource}
}

func regoUserInfo(info authenticationv1.UserInfo) map[string]any {
	user := map[string]any{}
	if info.Username != "" {
		user["username"] = info.Username
	}
	if info.UID != "" {
		user["uid"] = info.UID
	}
	if len(info.Groups) != 0 {
		user["groups"] = regoStrings(info.Groups)
	}
	if len(info.Extra) != 0 {
		extra := make(map[string]any, len(info.Extra))
		for k, values := range info.Extra {
			extra[k] = regoStrings(values)
		}
		user["extra"] = extra
	}
	return user
}

func regoStrings(values []string) any {
	if values == nil {
		return nil
	}
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func regoObject(obj *unstructured.Unstructured, ext runtime.RawExtension) (any, bool) {
	if obj == nil {
		return nil, ext.Raw == nil && ext.Object == nil
	}
	if obj.Object == nil || len(ext.Raw) == 0 || ext.Raw[0] != '{' || hasNegativeZero(ext.Raw) {
		return nil, false
	}
	value, _, ok := regoValue(obj.Object)
	return value, ok
}

// The Kubernetes integer decoder loses the sign of -0. Fall back for
// possible numeric tokens, without penalizing names such as "web-0".
func hasNegativeZero(raw []byte) bool {
	for {
		i := bytes.Index(raw, []byte("-0"))
		if i < 0 {
			return false
		}
		if i > 0 && i+2 < len(raw) && bytes.IndexByte([]byte(":[, \t\r\n"), raw[i-1]) >= 0 &&
			bytes.IndexByte([]byte(",]} \t\r\n"), raw[i+2]) >= 0 {
			return true
		}
		raw = raw[i+2:]
	}
}

// Rego historically sees JSON numbers as float64, including integers beyond
// 2^53. Copy only ancestors of changed values, leaving matcher and CEL inputs
// untouched. Unknown representations require the normal JSON round trip.
func regoValue(value any) (normalized any, changed, ok bool) {
	switch v := value.(type) {
	case int64:
		return float64(v), true, true
	case float64, bool, nil:
		return v, false, true
	case string:
		return v, false, utf8.ValidString(v)
	case map[string]any:
		if v == nil {
			return nil, true, true
		}
		out := v
		for k, item := range v {
			n, replace, valid := regoValue(item)
			if !valid || !utf8.ValidString(k) {
				return nil, false, false
			}
			if replace {
				if !changed {
					out = maps.Clone(v)
					changed = true
				}
				out[k] = n
			}
		}
		return out, changed, true
	case []any:
		if v == nil {
			return nil, true, true
		}
		out := v
		for i, item := range v {
			n, replace, valid := regoValue(item)
			if !valid {
				return nil, false, false
			}
			if replace {
				if !changed {
					out = slices.Clone(v)
					changed = true
				}
				out[i] = n
			}
		}
		return out, changed, true
	default:
		return nil, false, false
	}
}
