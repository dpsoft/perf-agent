package main

import (
	"testing"

	"github.com/cilium/ebpf"

	"github.com/stretchr/testify/require"
)

func TestParseSetFlag(t *testing.T) {
	name, val, err := parseSet("follow_mode=true")
	require.NoError(t, err)
	require.Equal(t, "follow_mode", name)
	require.True(t, val)

	name, val, err = parseSet("follow_mode=false")
	require.NoError(t, err)
	require.Equal(t, "follow_mode", name)
	require.False(t, val)

	_, _, err = parseSet("x")
	require.Error(t, err)
	_, _, err = parseSet("x=maybe")
	require.Error(t, err)
	_, _, err = parseSet("=true")
	require.Error(t, err)
}

// The loader writes .rodata from the CollectionSpec's Variables, so a
// per-program spec that drops them loads the ELF defaults and -set is lost.
func TestProgramSpecKeepsSetVariables(t *testing.T) {
	spec, err := ebpf.LoadCollectionSpec("../../offcpu/offcpu_x86_bpfel.o")
	require.NoError(t, err)
	require.NoError(t, applySets(spec, []string{"follow_mode=true"}))

	for name, ps := range spec.Programs {
		sub := programSpec(spec, name, ps)
		vs, ok := sub.Variables["follow_mode"]
		require.True(t, ok, "%s: the per-program spec carries follow_mode", name)
		var got bool
		require.NoError(t, vs.Get(&got))
		require.True(t, got, "%s: the per-program spec carries the -set value", name)
	}
}
