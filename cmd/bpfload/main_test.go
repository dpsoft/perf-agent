package main

import (
	"testing"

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
