package audit

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func BenchmarkAuditPageSpool(b *testing.B) {
	const count = 500
	raw := json.RawMessage(`{"metadata":{"name":"example","namespace":"test","annotations":{"data":"` + string(bytes.Repeat([]byte("x"), 1024)) + `"}},"spec":{"containers":[{"name":"example","image":"example"}]}}`)
	items := make([]json.RawMessage, count)
	for i := range items {
		items[i] = raw
	}
	dir := b.TempDir()
	file := path.Join(dir, auditObjectsFile)
	am := &Manager{}
	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	page := &auditPage{rawItems: items}
	b.Run("write", func(b *testing.B) {
		b.SetBytes(int64(count * len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := am.writePage(dir, gvk, page); err != nil {
				b.Fatal(err)
			}
		}
	})
	_, err := am.writePage(dir, gvk, page)
	require.NoError(b, err)
	b.Run("read", func(b *testing.B) {
		ctx := b.Context()
		b.SetBytes(int64(count * len(raw)))
		b.ReportAllocs()
		for b.Loop() {
			n := 0
			if err := readSpool(ctx, file, func(json.RawMessage) { n++ }); err != nil || n != count {
				b.Fatalf("read %d items: %v", n, err)
			}
		}
	})
}

func TestAuditPageBatch(t *testing.T) {
	var p auditPage
	in := []byte(`{"kind":"PodList","apiVersion":"v1","metadata":{"continue":"more"},"items":[{"metadata":{"name":"a"}},{"metadata":{"name":"b"}}]}`)
	require.NoError(t, json.Unmarshal(in, &p))
	require.Equal(t, 2, p.itemCount())
	require.Equal(t, len(p.rawItems[0])+len(p.rawItems[1]), p.rawSize())
	b := p.batch(1, 2)
	require.Equal(t, 1, b.itemCount())
	require.Equal(t, len(p.rawItems[1]), b.rawSize())
	require.Equal(t, "more", b.GetContinue())
	require.JSONEq(t, `{"metadata":{"name":"b"}}`, string(b.rawItems[0]))
	require.Zero(t, p.batch(0, 0).itemCount())
	require.Equal(t, 2, p.itemCount())

	p.SetUnstructuredContent(map[string]interface{}{
		"apiVersion": "v1", "kind": "PodList",
		"items": []any{
			map[string]any{"metadata": map[string]any{"name": "first"}},
			map[string]any{"metadata": map[string]any{"name": "second"}},
		},
	})
	require.Zero(t, p.rawSize())
	require.Equal(t, 2, p.itemCount())
	require.Zero(t, p.batch(0, 0).itemCount())
	b = p.batch(1, 2)
	require.Equal(t, 1, b.itemCount())
	require.Equal(t, "second", b.Items[0].GetName())
	require.NoError(t, json.Unmarshal(in, &p))
	require.Empty(t, p.Items)
	require.Equal(t, 2, p.itemCount())
}

func TestSpoolFrames(t *testing.T) {
	items := []json.RawMessage{
		[]byte("{\n\"metadata\":{\"name\":\"first\"}}"),
		[]byte(`{"data":"` + string(bytes.Repeat([]byte("x"), 100<<10)) + `"}`),
		[]byte(`{"metadata":{"name":"last"}}`),
	}
	dir := t.TempDir()
	am := &Manager{}
	_, err := am.writePage(dir, schema.GroupVersionKind{}, &auditPage{rawItems: items})
	require.NoError(t, err)
	data, err := os.ReadFile(path.Join(dir, auditObjectsFile))
	require.NoError(t, err)
	n := 0
	require.NoError(t, readSpoolReader(t.Context(), bytes.NewReader(data), func(raw json.RawMessage) {
		require.Equal(t, items[n], raw)
		n++
	}))
	require.Equal(t, len(items), n)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n = 0
	err = readSpoolReader(ctx, bytes.NewReader(data), func(json.RawMessage) {
		n++
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, n)

	for name, invalid := range map[string][]byte{
		"partial length":   {spoolMarker, 0x80},
		"partial item":     data[:len(data)-2],
		"missing end":      data[:len(data)-1],
		"trailing data":    append(data, 0),
		"oversized length": binary.AppendUvarint([]byte{spoolMarker}, math.MaxUint64),
		"corrupt length":   binary.AppendUvarint([]byte{spoolMarker}, math.MaxInt64),
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, readSpoolReader(t.Context(), bytes.NewReader(invalid), func(json.RawMessage) {}))
		})
	}
}
