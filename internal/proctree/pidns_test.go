package proctree

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInInitPIDNamespaceRejectsOtherNamespace(t *testing.T) {
	f := filepath.Join(t.TempDir(), "not-a-pidns")
	require.NoError(t, os.WriteFile(f, nil, 0o600))
	ok, err := inInitPIDNamespaceAt(f)
	require.NoError(t, err)
	require.False(t, ok)
}
