package audit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/open-policy-agent/gatekeeper/v3/pkg/controller/config/process"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kjson "k8s.io/apimachinery/pkg/util/json"
)

// auditPage uses the uncached unstructured client's REST mapping and pagination.
// Keep each object's JSON until review instead of decoding every item into
// maps and serializing it again on the serial LIST path.
type auditPage struct {
	unstructured.UnstructuredList
	rawItems []json.RawMessage
}

func (p *auditPage) UnmarshalJSON(data []byte) error {
	var list struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        metav1.ListMeta   `json:"metadata"`
		Items           []json.RawMessage `json:"items"`
	}
	if err := kjson.Unmarshal(data, &list); err != nil {
		return err
	}
	// Kubernetes encodes a nil slice as "items": null on empty pages.
	if list.Kind == "" || list.APIVersion == "" {
		return errors.New("invalid audit list response")
	}
	p.SetGroupVersionKind(list.GroupVersionKind())
	p.SetContinue(list.Metadata.Continue)
	p.rawItems = list.Items
	return nil
}

// Check exclusions before writing any resource to disk. When configured,
// decode only the identity fields needed by the process excluder.
func (am *Manager) writePage(directory string, gvk schema.GroupVersionKind, page *auditPage) (err error) {
	// Non-JSON serializers such as CBOR use SetUnstructuredContent instead
	// of UnmarshalJSON, populating the embedded list directly.
	items := page.rawItems
	if len(page.Items) != 0 {
		items = make([]json.RawMessage, len(page.Items))
		for i := range page.Items {
			data, err := page.Items[i].MarshalJSON()
			if err != nil {
				return err
			}
			items[i] = data
		}
	}
	if len(items) == 0 {
		return nil
	}
	file, err := os.OpenFile(path.Join(directory, auditObjectsFile), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	w := bufio.NewWriter(file)
	if err := w.WriteByte('['); err != nil {
		return err
	}
	excluded := am.processExcluder != nil && am.processExcluder.HasExclusions(process.Audit)
	first := true
	for _, raw := range items {
		if excluded {
			var id struct {
				metav1.TypeMeta `json:",inline"`
				Metadata        struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"metadata"`
			}
			if err := kjson.Unmarshal(raw, &id); err != nil {
				return err
			}
			obj := &metav1.PartialObjectMetadata{TypeMeta: id.TypeMeta, ObjectMeta: metav1.ObjectMeta{Name: id.Metadata.Name, Namespace: id.Metadata.Namespace}}
			if obj.Kind == "" && obj.APIVersion == "" {
				obj.SetGroupVersionKind(gvk)
			}
			skip, err := am.processExcluder.IsNamespaceExcluded(process.Audit, obj)
			if err != nil {
				return fmt.Errorf("checking excluded namespace: %w", err)
			}
			if skip {
				continue
			}
		}
		if !first {
			if err := w.WriteByte(','); err != nil {
				return err
			}
		}
		if _, err := w.Write(raw); err != nil {
			return err
		}
		first = false
	}
	if err := w.WriteByte(']'); err != nil {
		return err
	}
	return w.Flush()
}

// Read one item per worker at a time, including when the chunk size is unlimited.
// Accept legacy single-object spool files in addition to page arrays.
func readSpool(ctx context.Context, filePath string, handle func(json.RawMessage)) error {
	file, err := os.Open(filePath) // #nosec G304
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	first, err := firstNonSpaceByte(reader)
	if err != nil {
		return err
	}
	if err := reader.UnreadByte(); err != nil {
		return err
	}
	decoder := json.NewDecoder(reader)
	if first == '[' {
		if _, err := decoder.Token(); err != nil {
			return err
		}
	}
	for first != '[' || decoder.More() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return err
		}
		handle(raw)
		if first != '[' {
			break
		}
	}
	if first == '[' {
		if _, err := decoder.Token(); err != nil {
			return err
		}
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data in audit spool")
	}
	return nil
}

func firstNonSpaceByte(reader *bufio.Reader) (byte, error) {
	for {
		b, err := reader.ReadByte()
		if err != nil {
			return 0, err
		}
		switch b {
		case ' ', '\n', '\r', '\t':
			continue
		default:
			return b, nil
		}
	}
}

func decodeItem(raw json.RawMessage, gvk schema.GroupVersionKind) (*unstructured.Unstructured, []byte, error) {
	obj := &unstructured.Unstructured{}
	if err := kjson.Unmarshal(raw, &obj.Object); err != nil {
		return nil, nil, err
	}
	if obj.Object == nil {
		return nil, nil, errors.New("empty audit object")
	}
	// Typed Kubernetes LISTs omit both fields. Match the unstructured list
	// decoder and have the target encode the object with its restored type.
	if obj.GetKind() == "" && obj.GetAPIVersion() == "" {
		obj.SetGroupVersionKind(gvk)
		raw = nil
	}
	if obj.GetKind() == "" || obj.GetAPIVersion() == "" {
		return nil, nil, errors.New("incomplete audit object type")
	}
	return obj, raw, nil
}
