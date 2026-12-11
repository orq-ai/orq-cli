//go:build windows

package auth

import (
	"runtime"

	"golang.org/x/sys/windows"
)

// openURL hands rawURL to the registered protocol handler through
// ShellExecute, as the GitHub CLI does. It takes the URL as a string, with no
// shell or helper process in between. It used to run `cmd /c start "" <url>`,
// and cmd ends a command at &, so the device page opened without
// &user_code=... and reported the code missing (RES-2066).
//
// ShellExecute wants COM initialised on the calling thread, which some
// protocol handlers rely on, so the goroutine holds its OS thread for the call.
func openURL(rawURL string) error {
	target, err := windows.UTF16PtrFromString(rawURL)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE) == nil {
		defer windows.CoUninitialize()
	}
	return windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL)
}
