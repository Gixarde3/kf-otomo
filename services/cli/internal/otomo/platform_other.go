//go:build !windows && !linux && !darwin

package otomo

import (
	"errors"
	"os"
)

func isWindows() bool { return false }

func restrictACL(string) {}

func isTerminal(*os.File) bool { return false }

func withEchoOff(*os.File, func() error) error {
	return errors.New("hidden input is not supported on this platform")
}
