package ehmaps

import (
	"bytes"
	"errors"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/rlimit"
)

// pidMappingMaps builds pid_mappings and pid_mapping_lengths shaped like the
// walker's.
func pidMappingMaps(t *testing.T) (outer, lengths *ebpf.Map) {
	t.Helper()
	requireBPFCaps(t)
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("rlimit: %v", err)
	}
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Type: ebpf.HashOfMaps, KeySize: 4, ValueSize: 4, MaxEntries: 8,
		InnerMap: &ebpf.MapSpec{Type: ebpf.Array, KeySize: 4, ValueSize: PIDMappingByteSize, MaxEntries: MaxPIDMappings, Flags: BPF_F_INNER_MAP},
	})
	if err != nil {
		t.Fatalf("outer: %v", err)
	}
	t.Cleanup(func() { _ = outer.Close() })
	lengths, err = ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 4, ValueSize: 4, MaxEntries: 8})
	if err != nil {
		t.Fatalf("lengths: %v", err)
	}
	t.Cleanup(func() { _ = lengths.Close() })
	return outer, lengths
}

// rowsOf reads n rows of pid's live inner map, through the inner map's ID.
func rowsOf(t *testing.T, outer *ebpf.Map, pid uint32, n int) [][]byte {
	t.Helper()
	var id uint32
	if err := outer.Lookup(pid, &id); err != nil {
		t.Fatalf("outer lookup %d: %v", pid, err)
	}
	inner, err := ebpf.NewMapFromID(ebpf.MapID(id))
	if err != nil {
		t.Fatalf("open inner %d: %v", id, err)
	}
	defer func() { _ = inner.Close() }()
	var rows [][]byte
	for i := range n {
		b := make([]byte, PIDMappingByteSize)
		if err := inner.Lookup(uint32(i), &b); err != nil {
			t.Fatalf("inner row %d: %v", i, err)
		}
		rows = append(rows, b)
	}
	return rows
}

func lengthOf(t *testing.T, lengths *ebpf.Map, pid uint32) (uint32, bool) {
	t.Helper()
	var n uint32
	err := lengths.Lookup(pid, &n)
	if errors.Is(err, ebpf.ErrKeyNotExist) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("length lookup: %v", err)
	}
	return n, true
}

var (
	oldRow = PIDMapping{VMAStart: 0x1000, VMAEnd: 0x2000, LoadBias: 0, TableID: 0xa}
	newRow = PIDMapping{VMAStart: 0x3000, VMAEnd: 0x4000, LoadBias: 0, TableID: 0xb}
)

func TestLengthFailureAfterOuterUpdateRollsBack(t *testing.T) {
	outer, lengths := pidMappingMaps(t)
	const pid = 42
	args := PopulatePIDMappingsArgs{PID: pid, OuterMap: outer, LengthMap: lengths}
	args.Mappings = []PIDMapping{oldRow}
	if res, err := commitPIDMappings(args); err != nil || res != committed {
		t.Fatalf("seed: %v %v", res, err)
	}

	defer func(f func(*ebpf.Map, uint32, uint32) error) { updateLength = f }(updateLength)
	updateLength = func(*ebpf.Map, uint32, uint32) error { return errors.New("length update failed") }
	args.Mappings = []PIDMapping{newRow, newRow}
	res, err := commitPIDMappings(args)
	if res != rolledBack || err == nil {
		t.Fatalf("result %v err %v, want rolledBack with an error", res, err)
	}
	rows := rowsOf(t, outer, pid, 1)
	if !bytes.Equal(rows[0], MarshalPIDMapping(oldRow)) {
		t.Fatalf("the live inner map is not the old one")
	}
	if n, ok := lengthOf(t, lengths, pid); !ok || n != 1 {
		t.Fatalf("length %d (present %v), want the old 1", n, ok)
	}
}

func TestLengthFailureWithNoPriorStateRemovesTheEntry(t *testing.T) {
	outer, lengths := pidMappingMaps(t)
	const pid = 43
	defer func(f func(*ebpf.Map, uint32, uint32) error) { updateLength = f }(updateLength)
	updateLength = func(*ebpf.Map, uint32, uint32) error { return errors.New("length update failed") }
	res, err := commitPIDMappings(PopulatePIDMappingsArgs{PID: pid, Mappings: []PIDMapping{newRow}, OuterMap: outer, LengthMap: lengths})
	if res != rolledBack || err == nil {
		t.Fatalf("result %v err %v, want rolledBack", res, err)
	}
	var id uint32
	if err := outer.Lookup(uint32(pid), &id); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("outer entry survived a rollback with no prior state: %v", err)
	}
}

func TestRollbackFailurePoisonsAndDeletesBothEntries(t *testing.T) {
	outer, lengths := pidMappingMaps(t)
	const pid = 44
	args := PopulatePIDMappingsArgs{PID: pid, OuterMap: outer, LengthMap: lengths, Mappings: []PIDMapping{oldRow}}
	if res, err := commitPIDMappings(args); err != nil || res != committed {
		t.Fatalf("seed: %v %v", res, err)
	}
	defer func(f func(*ebpf.Map, uint32, uint32) error) { updateLength = f }(updateLength)
	defer func(f func(*ebpf.Map, uint32, *ebpf.Map) error) { restoreOuter = f }(restoreOuter)
	updateLength = func(*ebpf.Map, uint32, uint32) error { return errors.New("length update failed") }
	restoreOuter = func(*ebpf.Map, uint32, *ebpf.Map) error { return errors.New("restore failed") }

	args.Mappings = []PIDMapping{newRow}
	res, err := commitPIDMappings(args)
	if res != poisoned || err == nil {
		t.Fatalf("result %v err %v, want poisoned", res, err)
	}
	var id uint32
	if err := outer.Lookup(uint32(pid), &id); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("poisoned PID keeps an outer entry: %v", err)
	}
	if _, ok := lengthOf(t, lengths, pid); ok {
		t.Fatalf("poisoned PID keeps a length entry")
	}
}

func TestPopulatePIDMappingsStillCommits(t *testing.T) {
	outer, lengths := pidMappingMaps(t)
	const pid = 45
	if err := PopulatePIDMappings(PopulatePIDMappingsArgs{PID: pid, Mappings: []PIDMapping{oldRow, newRow}, OuterMap: outer, LengthMap: lengths}); err != nil {
		t.Fatalf("PopulatePIDMappings: %v", err)
	}
	if n, _ := lengthOf(t, lengths, pid); n != 2 {
		t.Fatalf("length %d, want 2", n)
	}
	rows := rowsOf(t, outer, pid, 2)
	if !bytes.Equal(rows[1], MarshalPIDMapping(newRow)) {
		t.Fatalf("row 1 mismatch")
	}
}
