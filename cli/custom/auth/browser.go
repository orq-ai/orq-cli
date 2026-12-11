package auth

import (
	"net/url"
	"os"
	"runtime"
	"strings"
)

// OpenBrowser tries to open the given http(s) URL in the default browser.
// Returns true if the launch was handed off. It cannot tell whether the
// browser then showed the page, so callers always print the URL as well.
//
// The URL comes from the server's device-login response, and --server can
// point anywhere, so anything other than http(s) — file:, a custom protocol
// handler — is refused rather than handed to the OS.
func OpenBrowser(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	return openURL(rawURL) == nil
}

// browserLaunchers lists the commands to try, in order, to open url outside
// native Windows (see browser_windows.go). Each takes url as one argument that
// no shell parses again.
//
// WSL reports linux but has the Windows browser. It tries the Windows
// rundll32.exe through interop, first on PATH and then at the default
// automount path for distros that leave the Windows PATH out
// (appendWindowsPath=false); a custom automount root falls through. wslview
// and xdg-open follow for setups without interop.
func browserLaunchers(goos string, wsl bool, url string) [][]string {
	if goos == "darwin" {
		return [][]string{{"open", url}}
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
