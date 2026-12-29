//go:build linux || darwin

package otomo

import (
	"os"
	"syscall"
	"unsafe"
)

func isWindows() bool { return false }

// restrictACL is a no-op: the 0600 mode is the restriction.
func restrictACL(string) {}

func getTermios(fd uintptr) (*syscall.Termios, error) {
	var t syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, ioctlGet, uintptr(unsafe.Pointer(&t))); e != 0 {
		return nil, e
	}
	return &t, nil
}

func isTerminal(f *os.File) bool {
	_, err := getTermios(f.Fd())
	return err == nil
}

// withEchoOff runs fn with terminal echo disabled on f.
func withEchoOff(f *os.File, fn func() error) error {
	old, err := getTermios(f.Fd())
	if err != nil {
		return err
	}
	t := *old
	t.Lflag &^= syscall.ECHO
	t.Lflag |= syscall.ICANON | syscall.ISIG
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlSet, uintptr(unsafe.Pointer(&t))); e != 0 {
		return e
	}
	defer syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlSet, uintptr(unsafe.Pointer(old)))
	return fn()
}
