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

// standInLauncherOutEnv, when set, makes the test binary record its arguments
// to that file and exit instead of running tests (see TestMain).
const standInLauncherOutEnv = "ORQ_TEST_STAND_IN_LAUNCHER_OUT"

func recordLauncherArgs(out string) {
	data, _ := json.Marshal(os.Args[1:])
	tmp := out + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, out)
	}
}

// installStandInLauncher copies the test binary into a fresh directory as
// name, makes that directory the whole PATH, and returns the file the stand-in
// will record its arguments to.
func installStandInLauncher(t *testing.T, name string) (dir, out string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
		t.Fatal(err)
	}
	out = filepath.Join(dir, "argv.json")
	t.Setenv("PATH", dir)
	t.Setenv(standInLauncherOutEnv, out)
	return dir, out
}

func launcherArgs(t *testing.T, out string) []string {
	t.Helper()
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

// The real launch path on every CI OS: the launcher OpenBrowser picks has to
// receive the whole URL, user_code included, as its last argument.
func TestOpenBrowserDeliversTheWholeURL(t *testing.T) {
	name := map[string]string{"windows": "rundll32.exe", "darwin": "open", "linux": "xdg-open"}[runtime.GOOS]
	if name == "" {
		t.Skipf("no launcher stand-in for %s", runtime.GOOS)
	}
	if runtime.GOOS == "linux" {
		notWSL(t)
	}
	_, out := installStandInLauncher(t, name)

	if !OpenBrowser(deviceURL) {
		t.Fatal("OpenBrowser reported no launcher started")
	}
	args := launcherArgs(t, out)
	if len(args) == 0 || args[len(args)-1] != deviceURL {
		t.Fatalf("launcher received %q, want the last argument to be %q", args, deviceURL)
	}
}

// The bug as it shipped (RES-2066, RES-2072): `cmd /c start "" <url>` cuts the
// URL at &. start is a cmd builtin and cannot be swapped out, so this runs the
// stand-in in its place. cmd parses the line the same way either way.
func TestCmdLaunchCutsURLAtAmpersand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("reproduces cmd.exe parsing")
	}
	cmdExe, err := exec.LookPath("cmd")
	if err != nil {
		t.Skip("cmd.exe not found")
	}
	dir, out := installStandInLauncher(t, "recorder.exe")
	if strings.ContainsAny(dir, " &^") {
		t.Skipf("temp dir %q would itself need cmd quoting", dir)
	}
	_ = exec.Command(cmdExe, "/c", filepath.Join(dir, "recorder.exe"), "", deviceURL).Run()

	args := launcherArgs(t, out)
	want := "https://my.orq.ai/device/approve?client_name=orq-cli"
	if len(args) == 0 || args[len(args)-1] != want {
		t.Fatalf("through cmd the launcher received %q, want the URL cut to %q", args, want)
	}
}

func TestOpenBrowserOnWSLUsesTheWindowsLauncher(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("WSL is linux")
	}
	t.Setenv("WSL_DISTRO_NAME", "Ubuntu")
	_, out := installStandInLauncher(t, "rundll32.exe")

	if !OpenBrowser(deviceURL) {
		t.Fatal("OpenBrowser reported no launcher started")
	}
	want := []string{"url.dll,FileProtocolHandler", deviceURL}
	if got := launcherArgs(t, out); strings.Join(got, "\x00") != strings.Join(want, "\x00") {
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

// No launcher on any platform may be a shell: a shell parses the URL again,
// and cmd cuts it at the first &. The URL must arrive as the last argument.
func TestBrowserLaunchersNeverGoThroughAShell(t *testing.T) {
	shells := map[string]bool{"cmd": true, "sh": true, "bash": true, "powershell": true, "pwsh": true}
	for _, goos := range []string{"windows", "darwin", "linux"} {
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
