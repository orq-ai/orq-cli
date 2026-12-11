package auth

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// deviceURL has the shape the API returns as verification_uri_complete. The
// approval page needs the part after &.
const deviceURL = "https://my.orq.ai/device/approve?client_name=orq-cli&user_code=ABCD-EFGH"

// standInNames are the names the test binary answers to as a launcher.
var standInNames = map[string]bool{"rundll32": true, "open": true, "xdg-open": true, "recorder": true, "orqtest-handler": true}

// standInEnv is set by installStandInLauncher. A stand-in needs it and one of
// standInNames, so neither a leaked variable nor a test binary built under a
// launcher's name can skip the tests and exit 0.
const standInEnv = "ORQ_AUTH_TEST_STAND_IN"

// runAsStandInLauncher records this process's arguments to argv.json beside
// the executable when it runs as a stand-in, and reports whether it did.
func runAsStandInLauncher() bool {
	if os.Getenv(standInEnv) != "1" {
		return false
	}
	exe, err := os.Executable()
	if err != nil || !standInNames[strings.TrimSuffix(strings.ToLower(filepath.Base(exe)), ".exe")] {
		return false
	}
	out := filepath.Join(filepath.Dir(exe), "argv.json")
	data, _ := json.Marshal(os.Args[1:])
	if os.WriteFile(out+".tmp", data, 0o600) == nil {
		_ = os.Rename(out+".tmp", out)
	}
	return true
}

// installStandInLauncher copies the test binary into a fresh directory as
// name and returns that directory. onPath also makes it the whole PATH.
func installStandInLauncher(t *testing.T, name string, onPath bool) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(standInEnv, "1")
	if onPath {
		t.Setenv("PATH", dir)
	}
	return dir
}

// launcherArgs waits for the stand-in in dir to record its arguments.
func launcherArgs(t *testing.T, dir string) []string {
	t.Helper()
	out := filepath.Join(dir, "argv.json")
	deadline := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(out)
		if err == nil {
			var args []string
			if err := json.Unmarshal(data, &args); err != nil {
				t.Fatalf("stand-in launcher wrote %q: %v", data, err)
			}
			return args
		}
		if time.Now().After(deadline) {
			t.Fatal("stand-in launcher never ran")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// notWSL makes isWSL report false on a Linux runner, whatever it really is.
func notWSL(t *testing.T) {
	t.Helper()
	t.Setenv("WSL_DISTRO_NAME", "")
	previous := osReleasePath
	osReleasePath = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { osReleasePath = previous })
}

// The launcher OpenBrowser picks on macOS and Linux has to receive the whole
// URL, user_code included. Windows is covered by TestShellOpenDeliversTheWholeURL.
func TestOpenBrowserDeliversTheWholeURL(t *testing.T) {
	name := map[string]string{"darwin": "open", "linux": "xdg-open"}[runtime.GOOS]
	if name == "" {
		t.Skipf("no exec launcher on %s", runtime.GOOS)
	}
	if runtime.GOOS == "linux" {
		notWSL(t)
	}
	dir := installStandInLauncher(t, name, true)

	if !OpenBrowser(deviceURL) {
		t.Fatal("OpenBrowser reported no launcher started")
	}
	if got := launcherArgs(t, dir); strings.Join(got, "\x00") != deviceURL {
		t.Fatalf("%s received %q, want only %q", name, got, deviceURL)
	}
}

// Documents the root cause rather than guarding this package's code, which no
// longer goes near cmd: the old `cmd /c start "" <url>` lost everything after
// the first & (RES-2066, RES-2072). start is a cmd builtin and cannot be
// swapped out, so the stand-in takes its place; cmd splits the line the same
// way either way.
func TestCmdLaunchCutsURLAtAmpersand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("reproduces cmd.exe parsing")
	}
	cmdExe, err := exec.LookPath("cmd")
	if err != nil {
		t.Fatalf("cmd.exe not found: %v", err)
	}
	dir := installStandInLauncher(t, "recorder.exe", false)
	if strings.ContainsAny(dir, " &^") {
		t.Fatalf("temp dir %q would itself need cmd quoting; set TMP to a plain path", dir)
	}
	_ = exec.Command(cmdExe, "/c", filepath.Join(dir, "recorder.exe"), "", deviceURL).Run()

	want := []string{"", "https://my.orq.ai/device/approve?client_name=orq-cli"}
	if got := launcherArgs(t, dir); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("through cmd the launcher received %q, want %q", got, want)
	}
}

func TestOpenBrowserOnWSLUsesTheWindowsLauncher(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("WSL is linux")
	}
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	dir := installStandInLauncher(t, "rundll32.exe", true)

	if !OpenBrowser(deviceURL) {
		t.Fatal("OpenBrowser reported no launcher started")
	}
	want := []string{"url.dll,FileProtocolHandler", deviceURL}
	if got := launcherArgs(t, dir); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("rundll32.exe received %q, want %q", got, want)
	}
}

func TestOpenBrowserReportsFalseWithNoLauncher(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("relies on an empty PATH hiding every launcher")
	}
	if _, err := os.Stat("/mnt/c/Windows/System32/rundll32.exe"); err == nil {
		t.Skip("a real Windows rundll32.exe is reachable; this would open a browser")
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	if OpenBrowser(deviceURL) {
		t.Fatal("OpenBrowser reported success with no launcher on PATH")
	}
}

// A --server can return any verification URL; only http(s) reaches the OS.
func TestOpenBrowserRefusesNonHTTPURLs(t *testing.T) {
	for _, u := range []string{"file:///C:/Windows/System32/calc.exe", "orqtest://device?x=1", "javascript:alert(1)", "https:///no-host", "not a url"} {
		if OpenBrowser(u) {
			t.Errorf("OpenBrowser(%q) launched a non-http(s) URL", u)
		}
	}
}

// No exec launcher may be a shell: a shell parses the URL again, and cmd cuts
// it at the first &. The URL must arrive as the last argument.
func TestBrowserLaunchersNeverGoThroughAShell(t *testing.T) {
	shells := map[string]bool{"cmd": true, "sh": true, "bash": true, "powershell": true, "pwsh": true}
	for _, goos := range []string{"darwin", "linux"} {
		for _, wsl := range []bool{false, true} {
			for _, argv := range browserLaunchers(goos, wsl, deviceURL) {
				base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(argv[0], `\`, "/"))), ".exe")
				if shells[base] {
					t.Errorf("%s (wsl=%v) launches through shell %q: %q", goos, wsl, argv[0], argv)
				}
				if argv[len(argv)-1] != deviceURL {
					t.Errorf("%s (wsl=%v) %q does not pass the URL unchanged as its last argument", goos, wsl, argv)
				}
			}
		}
	}
}

func TestIsWSL(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("isWSL only reports true on linux")
	}
	release := filepath.Join(t.TempDir(), "osrelease")
	previous := osReleasePath
	osReleasePath = release
	t.Cleanup(func() { osReleasePath = previous })

	cases := []struct {
		name, env, release string
		want               bool
	}{
		{"distro env set", "Ubuntu", "6.8.0-generic", true},
		{"WSL2 kernel", "", "5.15.167.4-microsoft-standard-WSL2", true},
		{"WSL1 kernel", "", "4.4.0-19041-Microsoft", true},
		{"plain linux", "", "6.8.0-45-generic", false},
		{"no release file", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WSL_DISTRO_NAME", tc.env)
			_ = os.Remove(release)
			if tc.release != "" {
				if err := os.WriteFile(release, []byte(tc.release+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := isWSL(); got != tc.want {
				t.Errorf("isWSL() = %v, want %v", got, tc.want)
			}
		})
	}
}
