package perfmcp

import (
	"os"
	"syscall"
	"unsafe"
)

// fsIocGetversion is FS_IOC_GETVERSION, _IOR('v', 1, long). The kernel
// writes an int through it.
const fsIocGetversion = 2<<30 | uintptr(unsafe.Sizeof(uintptr(0)))<<16 | 'v'<<8 | 1

// fileGen is f's inode generation, or 0 where the filesystem reports none
// (tmpfs among them). ext4, XFS and btrfs give each new inode its own
// generation, so a file that took a freed inode's number has a different
// one.
func fileGen(f *os.File) uint32 {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0
	}
	var gen uint32
	_ = rc.Control(func(fd uintptr) {
		var g uint32
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, fsIocGetversion, uintptr(unsafe.Pointer(&g))); e == 0 {
			gen = g
		}
	})
	return gen
}
