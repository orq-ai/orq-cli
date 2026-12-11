package auth

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// OpenBrowser tries to open the given URL in the default browser. Returns true
// if a launcher was started successfully. It cannot tell whether the browser
// then showed the page, so callers always print the URL as well.
func OpenBrowser(url string) bool {
	for _, argv := range browserLaunchers(runtime.GOOS, isWSL(), url) {
		cmd := exec.Command(argv[0], argv[1:]...)
		if err := cmd.Start(); err != nil {
			continue
		}
		_ = cmd.Process.Release()
		return true
	}
	return false
}

// browserLaunchers lists the commands to try, in order, to open url. Every one
// takes url as a single argument that no shell parses again: Windows used to
// run `cmd /c start "" <url>`, and cmd ends a command at &, so the device page
// opened without &user_code=... and reported the code missing (RES-2066).
// rundll32 hands its argument to the URL protocol handler untouched.
//
// WSL reports linux but has the Windows browser, so it tries rundll32.exe
// through interop first, then by absolute path for distros that leave the
// Windows PATH out (appendWindowsPath=false). wslview comes after them because
// it passes the URL through PowerShell.
func browserLaunchers(goos string, wsl bool, url string) [][]string {
	switch goos {
	case "darwin":
		return [][]string{{"open", url}}
	case "windows":
		return [][]string{{"rundll32", "url.dll,FileProtocolHandler", url}}
	}
	if wsl {
		return [][]string{
			{"rundll32.exe", "url.dll,FileProtocolHandler", url},
			{"/mnt/c/Windows/System32/rundll32.exe", "url.dll,FileProtocolHandler", url},
			{"wslview", url},
			{"xdg-open", url},
		}
	}
	return [][]string{{"xdg-open", url}}
}

// osReleasePath is a variable so tests can point it at a fixture.
var osReleasePath = "/proc/sys/kernel/osrelease"

// isWSL reports whether this Linux process runs under Windows Subsystem for
// Linux: WSL sets WSL_DISTRO_NAME in its shells, and its kernel release names
// Microsoft for processes started without that environment.
func isWSL() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	release, err := os.ReadFile(osReleasePath)
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(release)), "microsoft")
}
