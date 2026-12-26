package cpu

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The accumulation map holds one value per possible CPU for each of its
// entries. Preallocated, that is max_entries times every possible CPU at
// load time, hundreds of MiB on a large host for a capture of one process;
// it must take memory only for the processes that run.
func TestPMUAccMapIsNotPreallocated(t *testing.T) {
	spec, err := loadCpu()
	if err != nil {
		t.Fatal(err)
	}
	m, ok := spec.Maps["pmu_acc_map"]
	if !ok {
		t.Fatal("no pmu_acc_map in the spec")
	}
	if m.Flags&unix.BPF_F_NO_PREALLOC == 0 {
		t.Errorf("pmu_acc_map flags %#x: preallocated", m.Flags)
	}
}
