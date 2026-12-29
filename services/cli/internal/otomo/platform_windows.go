//go:build windows

package otomo

import (
	"os"
	"os/exec"
	"syscall"
)

func isWindows() bool { return true }

// restrictACL narrows credentials.json to the current user. Windows ignores POSIX
// modes, and %AppData% is already per-user by default, but an inherited ACL can be
// wider (a roaming profile, a redirected folder). icacls removes inheritance and grants
// only the current user full control. It is best effort: if icacls is missing or fails
// the file keeps the directory's ACL, which the docs state as the limit.
func restrictACL(path string) {
	user := os.Getenv("USERNAME")
	if user == "" {
		return
	}
	if dom := os.Getenv("USERDOMAIN"); dom != "" {
		user = dom + `\` + user
	}
	cmd := exec.Command("icacls", path, "/inheritance:r", "/grant:r", user+":F")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = cmd.Run()
}

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

const enableEchoInput = 0x0004

// isTerminal reports whether f is a console.
func isTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

// withEchoOff runs fn with console echo disabled on f.
func withEchoOff(f *os.File, fn func() error) error {
	h := syscall.Handle(f.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(h, &mode); err != nil {
		return err
	}
	if r, _, err := procSetConsoleMode.Call(uintptr(h), uintptr(mode&^enableEchoInput)); r == 0 {
		return err
	}
	defer procSetConsoleMode.Call(uintptr(h), uintptr(mode))
	return fn()
}
