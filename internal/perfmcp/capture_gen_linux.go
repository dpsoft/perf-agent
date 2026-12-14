package perfmcp

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

// fsIocGetversion is FS_IOC_GETVERSION, _IOR('v', 1, long). The kernel
// writes an int through it.
const fsIocGetversion = 2<<30 | uintptr(unsafe.Sizeof(uintptr(0)))<<16 | 'v'<<8 | 1

// fileGen is f's inode generation. ext4, XFS and btrfs give each new inode
// its own generation, so a file that took a freed inode's number has a
// different one. A filesystem that reports none (tmpfs among them) is
// errNoGeneration; any other failure is returned as it is.
func fileGen(f *os.File) (uint32, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var gen uint32
	var errno syscall.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, fd, fsIocGetversion, uintptr(unsafe.Pointer(&gen)))
	}); err != nil {
		return 0, err
	}
	switch {
	case errno == 0:
		return gen, nil
	case errors.Is(errno, syscall.ENOTTY), errors.Is(errno, syscall.EOPNOTSUPP), errors.Is(errno, syscall.ENOSYS):
		return 0, errNoGeneration
	}
	return 0, errno
}
