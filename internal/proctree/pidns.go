package proctree

import (
	"fmt"
	"os"
	"syscall"
)

// procPIDInitIno is PROC_PID_INIT_INO, the inode number every kernel gives
// the initial PID namespace.
const procPIDInitIno = 0xEFFFFFFC

// InInitPIDNamespace reports whether this process runs in the host PID
// namespace. Follow mode needs it: the kernel map holds host TGIDs, and
// /proc, labels and pidfds must agree with them.
func InInitPIDNamespace() (bool, error) {
	return inInitPIDNamespaceAt("/proc/self/ns/pid")
}

func inInitPIDNamespaceAt(path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false, fmt.Errorf("stat %s: no inode", path)
	}
	return st.Ino == procPIDInitIno, nil
}
