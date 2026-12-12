package proctree

import (
	"os"
	"testing"

	"kernel.org/pub/linux/libs/security/libcap/cap"
)

// requireTrackerCaps skips unless this process can load and attach the
// tracker. It reads the permitted set, not the UID: a setcap'd test binary
// runs unprivileged with the capabilities in its file.
func requireTrackerCaps(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		return
	}
	set := cap.GetProc()
	for _, v := range []cap.Value{cap.BPF, cap.PERFMON, cap.SYS_ADMIN, cap.SYS_PTRACE, cap.CHECKPOINT_RESTORE} {
		if have, err := set.GetFlag(cap.Permitted, v); err != nil || !have {
			t.Skipf("needs %s in the permitted set (setcap the test binary)", v)
		}
	}
}
