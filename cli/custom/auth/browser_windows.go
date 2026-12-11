//go:build windows

package auth

import "golang.org/x/sys/windows"

// shellOpen hands rawURL to the registered protocol handler, as the GitHub CLI
// does. ShellExecute takes the URL as a string, so nothing re-parses it.
func shellOpen(rawURL string) error {
	target, err := windows.UTF16PtrFromString(rawURL)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL)
}
