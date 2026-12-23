package custom

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// profileHarness gives a test its own HOME and a credentials.json loaded the
// way the CLI loads it, so ProfileExists answers about that file and nothing
// on the developer's machine. It returns the path of that credentials.json.
func profileHarness(t *testing.T, credentials string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".orq")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(path, []byte(credentials), 0o600); err != nil {
		t.Fatal(err)
	}
	creds, err := bartolocli.NewCredentialsFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	prev := bartolocli.Creds
	bartolocli.Creds = creds
	t.Cleanup(func() {
		bartolocli.Creds = prev
		viper.Set("profile", "")
		viper.Set("profile-selected", "")
	})
	return path
}

func findCommand(t *testing.T, root *cobra.Command, path ...string) *cobra.Command {
	t.Helper()
	cmd, _, err := root.Find(path)
	if err != nil {
		t.Fatalf("find %v: %v", path, err)
	}
	if cmd == root {
		t.Fatalf("find %v resolved to the root command", path)
	}
	return cmd
}

// The upgrade path this guards: MigrateLayout deletes the keyless profile a
// previous release wrote, and an exported ORQ_PROFILE naming it survives the
// deletion. Without the guard bartolo aborts with "no authentication handler
// configured", which names neither the profile nor where it came from.
func TestUnknownProfileFromTheEnvironmentIsRejectedByName(t *testing.T) {
	profileHarness(t, `{"profiles":{"other":{"api_key":"sk-orq-real","type":"apikey"}}}`)
	root := buildRoot(t)
	viper.Set("profile", "acme")

	err := rejectUnknownProfile(findCommand(t, root, "models", "list"))
	if err == nil {
		t.Fatal("an unknown profile was accepted")
	}
	for _, want := range []string{`unknown profile "acme"`, "ORQ_PROFILE", "unset ORQ_PROFILE", "orq auth profile list", "--server"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

// A profile selected with `orq auth profile use` is not on the command line,
// so telling the user to drop a flag they never typed is worse than useless.
func TestUnknownProfileFromAPersistedSelectionSaysHowToClearIt(t *testing.T) {
	profileHarness(t, `{"profiles":{}}`)
	root := buildRoot(t)
	viper.Set("profile-selected", "acme")

	err := rejectUnknownProfile(findCommand(t, root, "models", "list"))
	if err == nil {
		t.Fatal("an unknown profile was accepted")
	}
	if !strings.Contains(err.Error(), "orq auth profile clear") {
		t.Errorf("error does not say how to clear the selection: %v", err)
	}
	if strings.Contains(err.Error(), "--profile ") {
		t.Errorf("error blames a flag the user did not pass: %v", err)
	}
}

// The commands that create, list or unselect a profile are the way out of this
// state, so the guard must not be what stops them.
func TestUnknownProfileStillAllowsTheCommandsThatFixIt(t *testing.T) {
	profileHarness(t, `{"profiles":{}}`)
	root := buildRoot(t)
	viper.Set("profile", "acme")

	for _, path := range [][]string{{"doctor"}, {"auth", "login"}, {"auth", "profile", "list"}, {"version"}} {
		if err := rejectUnknownProfile(findCommand(t, root, path...)); err != nil {
			t.Errorf("%v: %v", path, err)
		}
	}
}

// Every `auth profile` subcommand manages profiles rather than calling the orq
// API, so none of them may be what the unknown-profile guard stops — otherwise
// a broken selection locks the user out of the very command that repairs it.
// Written as a sweep over the built tree rather than a fixed list so a
// subcommand bartolo adds later (`remove`, RES-1610) is covered the moment the
// dependency bump brings it in.
func TestEveryProfileSubcommandIsExemptFromTheGuard(t *testing.T) {
	profileHarness(t, `{"profiles":{}}`)
	root := buildRoot(t)
	viper.Set("profile", "acme")

	profile := findCommand(t, root, "auth", "profile")
	subcommands := profile.Commands()
	if len(subcommands) == 0 {
		t.Fatal("`auth profile` has no subcommands; the sweep would pass vacuously")
	}
	for _, sub := range subcommands {
		if err := rejectUnknownProfile(sub); err != nil {
			t.Errorf("%s: %v", commandPath(sub), err)
		}
	}
}

func TestAKnownProfilePassesTheGuard(t *testing.T) {
	profileHarness(t, `{"profiles":{"acme":{"api_key":"sk-orq-real","type":"apikey"}}}`)
	root := buildRoot(t)
	viper.Set("profile", "acme")

	if err := rejectUnknownProfile(findCommand(t, root, "models", "list")); err != nil {
		t.Fatalf("a configured profile was rejected: %v", err)
	}
}

func TestNoProfileSelectedPassesTheGuard(t *testing.T) {
	profileHarness(t, `{"profiles":{}}`)
	root := buildRoot(t)

	if err := rejectUnknownProfile(findCommand(t, root, "models", "list")); err != nil {
		t.Fatalf("no profile in force was rejected: %v", err)
	}
}

// `orq --profile x launch <agent>` has to reach the agent with the profile's
// key. bartolo resolves the profile for its own requests; the child process
// cannot, so the PreRun exports it. Without this, launch falls through to the
// login session and wires the agent with a credential the user did not pick.
func TestAnInForceProfileIsExportedForChildProcesses(t *testing.T) {
	profileHarness(t, `{"profiles":{"acme":{"api_key":"sk-orq-profile","type":"apikey"}}}`)
	buildRoot(t)
	viper.Set("profile", "acme")
	t.Setenv("ORQ_API_KEY", "")

	applyProfileAPIKey(true)

	if got := os.Getenv("ORQ_API_KEY"); got != "sk-orq-profile" {
		t.Errorf("ORQ_API_KEY = %q, want the profile's key", got)
	}
}

// A losing key left in the environment lets a child pick the credential the
// parent already decided against, so the others are cleared and the swap is
// announced once.
func TestAnInForceProfileClearsAndAnnouncesAShadowedEnvironmentKey(t *testing.T) {
	profileHarness(t, `{"profiles":{"acme":{"api_key":"sk-orq-profile","type":"apikey"}}}`)
	buildRoot(t)
	viper.Set("profile", "acme")
	t.Setenv("ORQ_API_KEY", "sk-orq-environment")

	var out bytes.Buffer
	prev := bartolocli.Stderr
	bartolocli.Stderr = &out
	t.Cleanup(func() { bartolocli.Stderr = prev })

	applyProfileAPIKey(true)

	if got := os.Getenv("ORQ_API_KEY"); got != "sk-orq-profile" {
		t.Errorf("ORQ_API_KEY = %q, want the profile's key", got)
	}
	if !strings.Contains(out.String(), "ORQ_API_KEY") || !strings.Contains(out.String(), "acme") {
		t.Errorf("no warning naming the shadowed variable and the winner: %q", out.String())
	}

	// A command that sends no request still swaps the key, silently.
	out.Reset()
	t.Setenv("ORQ_API_KEY", "sk-orq-environment")
	applyProfileAPIKey(false)
	if got := os.Getenv("ORQ_API_KEY"); got != "sk-orq-profile" {
		t.Errorf("quiet: ORQ_API_KEY = %q, want the profile's key", got)
	}
	if out.Len() != 0 {
		t.Errorf("quiet: want no warning, got %q", out.String())
	}
}

// A keyless profile exports nothing — and must not clear what the user has set
// either: bartolo fails the call on the profile itself, and hiding the
// environment would only make that harder to diagnose.
func TestAKeylessProfileExportsNothingAndClearsNothing(t *testing.T) {
	profileHarness(t, `{"profiles":{"acme":{"type":"apikey"}}}`)
	buildRoot(t)
	viper.Set("profile", "acme")
	t.Setenv("ORQ_API_KEY", "sk-orq-environment")

	applyProfileAPIKey(true)

	if got := os.Getenv("ORQ_API_KEY"); got != "sk-orq-environment" {
		t.Errorf("ORQ_API_KEY = %q, want the user's own key untouched", got)
	}
}

func TestConnectStatusDoesNotWarnAboutCredentialPrecedence(t *testing.T) {
	for _, argv := range [][]string{{"connect", "status"}, {"connect", "--status"}} {
		t.Run(argv[1], func(t *testing.T) {
			profileHarness(t, `{"profiles":{"acme":{"api_key":"sk-orq-profile","type":"apikey"}}}`)
			t.Setenv("CODEX_HOME", "")
			t.Setenv("ORQ_API_KEY", "sk-orq-environment")
			viper.Set("profile", "acme")
			root := buildRoot(t)
			root.SetArgs(argv)

			var runErr error
			_, stderr := captureOutput(t, func() { runErr = root.Execute() })
			if runErr != nil {
				t.Fatalf("%v: %v", argv, runErr)
			}
			if strings.Contains(stderr, "ignoring ORQ_API_KEY") {
				t.Errorf("%v printed a credential warning: %q", argv, stderr)
			}
		})
	}
}

// Both spellings print the same scoped report; only the old one warns. The
// report is a reporter's, so it is on stderr with the warning.
func TestConnectStatusSubcommandMatchesTheDeprecatedFlag(t *testing.T) {
	profileHarness(t, `{}`)
	t.Setenv("CODEX_HOME", "")
	run := func(args ...string) (string, string) {
		t.Helper()
		root := buildRoot(t)
		root.SetArgs(args)
		var runErr error
		stdout, stderr := captureOutput(t, func() { runErr = root.Execute() })
		if runErr != nil {
			t.Fatalf("%v: %v", args, runErr)
		}
		return stdout, stderr
	}
	run("connect", "claude", "codex", "mcp")

	// The scope flags parse on the new spelling without being offered by it.
	status, _, err := buildRoot(t).Find([]string{"connect", "status"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"global", "local"} {
		if f := status.Flags().Lookup(name); f == nil || !f.Hidden {
			t.Errorf("--%s on connect status = %+v, want a hidden flag", name, f)
		}
	}

	_, report := run("connect", "status", "claude", "mcp", "--local")
	stdout, old := run("connect", "--status", "claude", "mcp", "--local")

	if !strings.Contains(report, "claude") || strings.Contains(report, "codex") {
		t.Errorf("connect status claude mcp = %q, want claude's row only", report)
	}
	if strings.Contains(report, "deprecated") {
		t.Errorf("connect status warned: %q", report)
	}
	notice, rest, _ := strings.Cut(old, "\n")
	if !strings.Contains(notice, "use `orq connect status` instead") || rest != report {
		t.Errorf("--status stderr = %q, want the notice then the report %q", old, report)
	}
	if stdout != "" {
		t.Errorf("--status stdout = %q, want nothing", stdout)
	}
}
