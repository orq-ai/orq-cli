//go:build !windows

package auth

import (
	"errors"
	"os/exec"
	"runtime"
)

// openURL starts the first launcher from browserLaunchers that will start.
func openURL(rawURL string) error {
	for _, argv := range browserLaunchers(runtime.GOOS, isWSL(), rawURL) {
		cmd := exec.Command(argv[0], argv[1:]...)
		if err := cmd.Start(); err != nil {
			continue
		}
		_ = cmd.Process.Release()
		return nil
	}
	return errors.New("no browser launcher could be started")
}
