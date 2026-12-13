package proctree

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"unsafe"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

// cilium/ebpf's AttachIter exposes only a map target, so this narrow wrapper
// creates a task iterator link bound to one process through its pidfd
// (bpf_iter_link_info.task.pid_fd, Linux 6.1+). The kernel resolves the
// pidfd to a numeric TGID when the link is created and iterates that number
// later, so the binding alone does not exclude a successor: current's final
// pidfd liveness check is what ties the answer to the pidfd's process.

const (
	bpfCmdLinkCreate = 28 // BPF_LINK_CREATE
	bpfCmdIterCreate = 33 // BPF_ITER_CREATE
)

// linkCreateIterAttr mirrors the BPF_LINK_CREATE attr prefix used for
// iterators: prog_fd, target_fd, attach_type, flags, then iter_info and its
// length.
type linkCreateIterAttr struct {
	progFd      uint32
	targetFd    uint32
	attachType  uint32
	flags       uint32
	iterInfo    uint64
	iterInfoLen uint32
	_           uint32
}

// iterTaskInfo is union bpf_iter_link_info's task member, padded to the
// union's 16 bytes.
type iterTaskInfo struct {
	tid   uint32
	pid   uint32
	pidFd uint32
	_     uint32
}

type iterCreateAttr struct {
	linkFd uint32
	flags  uint32
}

func bpfSyscall(cmd int, attr unsafe.Pointer, size uintptr) (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_BPF, uintptr(cmd), uintptr(attr), size)
	if errno != 0 {
		return -1, errno
	}
	return int(r), nil
}

// readTaskIterByPidfd runs prog once over the threads of the process behind
// pidfd and returns everything it wrote. Every descriptor it creates is
// closed before it returns, on every path.
func readTaskIterByPidfd(prog *ebpf.Program, pidfd int) ([]byte, error) {
	// attr carries info's address as an integer, which the garbage
	// collector does not track: info lives on the heap and stays pinned
	// until the syscall returns, so that address cannot go stale.
	info := &iterTaskInfo{pidFd: uint32(pidfd)}
	var pin runtime.Pinner
	pin.Pin(info)
	defer pin.Unpin()
	attr := linkCreateIterAttr{
		progFd:      uint32(prog.FD()),
		attachType:  uint32(ebpf.AttachTraceIter),
		iterInfo:    uint64(uintptr(unsafe.Pointer(info))),
		iterInfoLen: uint32(unsafe.Sizeof(*info)),
	}
	linkFd, err := bpfSyscall(bpfCmdLinkCreate, unsafe.Pointer(&attr), unsafe.Sizeof(attr))
	if err != nil {
		return nil, fmt.Errorf("create pidfd task iterator link: %w", err)
	}
	defer func() { _ = unix.Close(linkFd) }()

	ic := iterCreateAttr{linkFd: uint32(linkFd)}
	iterFd, err := bpfSyscall(bpfCmdIterCreate, unsafe.Pointer(&ic), unsafe.Sizeof(ic))
	if err != nil {
		return nil, fmt.Errorf("create pidfd task iterator: %w", err)
	}
	f := os.NewFile(uintptr(iterFd), "bpf_iter_gen_query")
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read pidfd task iterator: %w", err)
	}
	return b, nil
}
