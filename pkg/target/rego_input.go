package target

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// RegoReviewInput reuses the objects decoded for matching. Let the standard
// encoder handle the AdmissionRequest envelope, including omitempty and
// options. Only the returned top-level map is owned by the Rego driver.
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

	req := g.AdmissionRequest
	req.Object, req.OldObject = runtime.RawExtension{}, runtime.RawExtension{}
	data, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}
	var review map[string]any
	if err := json.Unmarshal(data, &review); err != nil {
		return nil, err
	}
	review["object"], review["oldObject"] = current, previous
	return review, nil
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
