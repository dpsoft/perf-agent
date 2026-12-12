package proctree

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The EEXIST rule decides what an insert that found the TGID present does.
// An entry that vanished (a concurrent exit) is never blindly re-inserted, and
// an older lifetime never replaces a newer one: only a strictly newer
// generation replaces a stored one.
func TestEExistDecisions(t *testing.T) {
	requireTool(t, "cc")
	bin := filepath.Join(t.TempDir(), "eexist")
	out, err := exec.Command("cc", "-Wall", "-Werror", "-o", bin, "testdata/eexist_harness.c").CombinedOutput()
	require.NoError(t, err, "build harness: %s", out)
	out, err = exec.Command(bin).Output()
	require.NoError(t, err)
	require.Equal(t,
		"vanished=3\nsame=0\nolder_stored=2\nnewer_stored=1\n",
		string(out),
		"actions: 0 same, 1 keep newer, 2 replace, 3 vanished")
}
