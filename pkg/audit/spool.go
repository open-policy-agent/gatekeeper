package audit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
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

func (p *auditPage) itemCount() int {
	if len(p.Items) > 0 {
		return len(p.Items)
	}
	return len(p.rawItems)
}

func (p *auditPage) rawSize() int {
	var size int
	for _, raw := range p.rawItems {
		size += len(raw)
	}
	return size
}

// batch shares immutable items with the LIST page until they are spooled.
func (p *auditPage) batch(lo, hi int) *auditPage {
	b := *p
	if len(p.Items) > 0 {
		b.Items = p.Items[lo:hi:hi]
	} else {
		b.rawItems = p.rawItems[lo:hi:hi]
	}
	return &b
}

// Non-JSON serializers such as CBOR populate the embedded list directly.
func (p *auditPage) SetUnstructuredContent(content map[string]interface{}) {
	p.rawItems = nil
	p.UnstructuredList.SetUnstructuredContent(content)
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
	*p = auditPage{rawItems: list.Items}
	p.SetGroupVersionKind(list.GroupVersionKind())
	p.SetResourceVersion(list.Metadata.ResourceVersion)
	p.SetContinue(list.Metadata.Continue)
	p.SetRemainingItemCount(list.Metadata.RemainingItemCount)
	return nil
}

// A non-JSON marker distinguishes framed pages from older JSON files. Each
// item has a varint byte length. A zero length marks a complete page, so
// truncation between objects is also an error.
const spoolMarker byte = 0x1e

// Check exclusions before writing any resource to disk. When configured,
// decode only the identity fields needed by the process excluder. Report
// how many objects remain to be reviewed.
func (am *Manager) writePage(directory string, gvk schema.GroupVersionKind, page *auditPage) (written int, err error) {
	if page.itemCount() == 0 {
		return 0, nil
	}
	file, err := os.OpenFile(path.Join(directory, auditObjectsFile), os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // #nosec G304
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	w := bufio.NewWriterSize(file, 32<<10)
	if err := w.WriteByte(spoolMarker); err != nil {
		return 0, err
	}
	excluded := am.processExcluder != nil && am.processExcluder.HasExclusions(process.Audit)
	for i := range page.itemCount() {
		var raw []byte
		if len(page.Items) != 0 {
			raw, err = page.Items[i].MarshalJSON()
			if err != nil {
				return 0, err
			}
		} else {
			raw = page.rawItems[i]
		}
		if len(raw) == 0 {
			return 0, errors.New("empty audit spool item")
		}
		if excluded {
			var id struct {
				metav1.TypeMeta `json:",inline"`
				Metadata        struct {
					Name      string `json:"name"`
					Namespace string `json:"namespace"`
				} `json:"metadata"`
			}
			if err := kjson.Unmarshal(raw, &id); err != nil {
				return 0, err
			}
			obj := &metav1.PartialObjectMetadata{TypeMeta: id.TypeMeta, ObjectMeta: metav1.ObjectMeta{Name: id.Metadata.Name, Namespace: id.Metadata.Namespace}}
			if obj.Kind == "" && obj.APIVersion == "" {
				obj.SetGroupVersionKind(gvk)
			}
			skip, err := am.processExcluder.IsNamespaceExcluded(process.Audit, obj)
			if err != nil {
				return 0, fmt.Errorf("checking excluded namespace: %w", err)
			}
			if skip {
				continue
			}
		}
		if _, err := w.Write(binary.AppendUvarint(w.AvailableBuffer(), uint64(len(raw)))); err != nil {
			return 0, err
		}
		if _, err := w.Write(raw); err != nil {
			return 0, err
		}
		written++
	}
	if err := w.WriteByte(0); err != nil {
		return 0, err
	}
	return written, w.Flush()
}

// Read one item per worker at a time, including when the chunk size is unlimited.
// The raw bytes are borrowed and only valid until handle returns.
func readSpool(ctx context.Context, filePath string, handle func(json.RawMessage)) error {
	file, err := os.Open(filePath) // #nosec G304
	if err != nil {
		return err
	}
	defer file.Close()
	return readSpoolReader(ctx, file, handle)
}

func readSpoolReader(ctx context.Context, r io.Reader, handle func(json.RawMessage)) error {
	reader := bufio.NewReaderSize(r, 32<<10)
	first, err := firstNonSpaceByte(reader)
	if err != nil {
		return err
	}
	if first == spoolMarker {
		return readFrames(ctx, reader, handle)
	}
	// Legacy spool files contain single JSON objects or page arrays.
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

func readFrames(ctx context.Context, reader *bufio.Reader, handle func(json.RawMessage)) error {
	var item bytes.Buffer
	limited := &io.LimitedReader{R: reader}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := binary.ReadUvarint(reader)
		if err != nil {
			return err
		}
		if size == 0 {
			if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
				return errors.New("unexpected trailing data in audit spool")
			}
			return nil
		}
		// Grow on bytes actually read, never on a potentially corrupt length.
		if size > math.MaxInt64 {
			return errors.New("invalid audit spool item length")
		}
		limited.N = int64(size)
		item.Reset()
		if _, err := item.ReadFrom(limited); err != nil {
			return err
		}
		if limited.N != 0 {
			return io.ErrUnexpectedEOF
		}
		handle(item.Bytes())
	}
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
