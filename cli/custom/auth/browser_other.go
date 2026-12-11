//go:build !windows

package auth

import "errors"

// shellOpen exists only so openURL compiles everywhere; it runs on Windows.
func shellOpen(string) error { return errors.New("ShellExecute is Windows-only") }
