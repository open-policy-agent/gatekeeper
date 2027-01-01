//go:build unix

package reader

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Skipf("cannot list open file descriptors: %v", err)
	}
	return len(entries)
}

func TestReadFileClosesFiles(t *testing.T) {
	dir := t.TempDir()
	const numFiles = 20
	for i := range numFiles {
		manifest := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: cm-%d\n", i)
		path := filepath.Join(dir, fmt.Sprintf("cm-%d.yaml", i))
		require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
	}

	before := openFDCount(t)
	sources, err := readFile(dir)
	require.NoError(t, err)
	require.Len(t, sources, numFiles)
	after := openFDCount(t)

	require.LessOrEqual(t, after-before, 1, "reading a directory left %d file descriptors open", after-before)
}
