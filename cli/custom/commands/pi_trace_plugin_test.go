package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"orq/cli/custom/launch"
)

func init() {
	runPiPackage = func(...string) error { return errPiCLIMissing }
	probePiVersion = func() (string, error) { return "", errPiCLIMissing }
}

func usePiVersion(t *testing.T, output string) {
	t.Helper()
	previous := probePiVersion
	probePiVersion = func() (string, error) { return output, nil }
	t.Cleanup(func() { probePiVersion = previous })
}

// fakePiPackages stands in for pi's package manager and keeps pi's
// settings.json the way pi does: install lists the source, a folder as a path
// relative to the agent dir, and remove takes it out and fails when it is not
// listed. Like pi, it takes a git source at any ref for the same package: an
// install at another ref replaces the entry, and a remove matches it.
type fakePiPackages struct {
	agentDir string
	calls    [][]string
	failOn   string
}

func (f *fakePiPackages) run(args ...string) error {
	f.calls = append(f.calls, args)
	if f.failOn != "" && args[0] == f.failOn {
		return errors.New("pi " + args[0] + ": exit status 1")
	}
	if len(args) < 2 {
		return nil
	}
	command, source := args[0], args[1]
	entry := source
	if filepath.IsAbs(source) {
		rel, err := filepath.Rel(f.agentDir, source)
		if err != nil {
			return err
		}
		entry = rel
	}
	settingsPath := filepath.Join(f.agentDir, "settings.json")
	var settings struct {
		Packages []string `json:"packages"`
	}
	if raw, err := os.ReadFile(settingsPath); err == nil {
		if err := json.Unmarshal(raw, &settings); err != nil {
			return err
		}
	}
	repo := func(source string) string {
		if strings.HasPrefix(source, "git:") {
			source, _, _ = strings.Cut(source, "@")
		}
		return source
	}
	at := slices.IndexFunc(settings.Packages, func(listed string) bool { return repo(listed) == repo(entry) })
	switch {
	case command == "install" && at < 0:
		settings.Packages = append(settings.Packages, entry)
	case command == "install":
		settings.Packages[at] = entry
	case command == "remove" && at < 0:
		return errors.New("pi remove " + source + ": exit status 1: No matching package found for " + source)
	case command == "remove":
		settings.Packages = slices.Delete(settings.Packages, at, at+1)
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return os.WriteFile(settingsPath, raw, 0o600)
}

func (f *fakePiPackages) ran(verb string) int {
	count := 0
	for _, call := range f.calls {
		if call[0] == verb {
			count++
		}
	}
	return count
}

// removeByHand is the user running 'pi remove' themselves, outside orq.
func (f *fakePiPackages) removeByHand(t *testing.T, source string) {
	t.Helper()
	if err := f.run("remove", source); err != nil {
		t.Fatal(err)
	}
	f.calls = nil
}

// piCaptureMachine gives a pi agent dir in a temp home, the one pi's
// environment variable names, and a fake pi package manager. userPackage lists
// the plugins repo in pi's settings.json, as a package the user installed by
// hand does.
func piCaptureMachine(t *testing.T, userPackage bool) (configPath string, fake *fakePiPackages) {
	t.Helper()
	agentDir := filepath.Join(t.TempDir(), ".pi", "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv(piSessionSourceEnv, "")
	if userPackage {
		settings := `{"packages": ["git:github.com/orq-ai/assistant-plugins"]}`
		if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fake = &fakePiPackages{agentDir: agentDir}
	previous := runPiPackage
	runPiPackage = fake.run
	t.Cleanup(func() { runPiPackage = previous })
	return filepath.Join(agentDir, "models.json"), fake
}

func piStoredKey(t *testing.T, configPath string) map[string]string {
	t.Helper()
	var stored map[string]string
	if err := json.Unmarshal(mustRead(t, piSessionSettingsPath(configPath)), &stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestConnectPiCaptureStoresTheKeyWithItsEndpoint(t *testing.T) {
	config, fake := piCaptureMachine(t, false)

	outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
	if outcome.Error != "" || outcome.Skipped != "" || outcome.NoKey || outcome.State != tracePluginInstalled {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(fake.calls) != 1 || fake.calls[0][0] != "install" {
		t.Fatalf("pi calls = %v, want one install", fake.calls)
	}
	for _, call := range fake.calls {
		if slices.ContainsFunc(call, func(arg string) bool { return strings.Contains(arg, "sk-live") }) {
			t.Fatalf("the key reached argv: %v", call)
		}
	}
	info, err := os.Stat(piSessionSettingsPath(config))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file = %v, %v; want mode 0600", info, err)
	}
	stored := piStoredKey(t, config)
	if stored["api_key"] != "sk-live" || stored["endpoint"] != "https://api.example.test/v2/otel" {
		t.Fatalf("key file holds %d fields, endpoint %q", len(stored), stored["endpoint"])
	}
	owned, err := readPiSessionOwnership(config)
	if err != nil || owned.Source == "" {
		t.Fatalf("ownership = %+v, %v; want the installed source", owned, err)
	}

	// A second run rewrites the key, as after a rotation, and installs nothing.
	again := connectPiSessionPlugin(config, "sk-rotated", "https://api.example.test/v2/otel", false)
	if again.Error != "" || again.State != tracePluginAlready || len(fake.calls) != 1 {
		t.Fatalf("second run: outcome = %+v, pi calls = %v", again, fake.calls)
	}
	if piStoredKey(t, config)["api_key"] != "sk-rotated" {
		t.Fatal("the second run left the old key in the file")
	}
}

func TestConnectPiCaptureStoresNoLoginToken(t *testing.T) {
	config, _ := piCaptureMachine(t, false)

	outcome := connectPiSessionPlugin(config, "session-token", "https://api.example.test/v2/otel", true)
	if outcome.Error != "" || !outcome.NoKey || outcome.State != tracePluginInstalled {
		t.Fatalf("outcome = %+v", outcome)
	}
	if _, err := os.Stat(piSessionSettingsPath(config)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a login token was stored: %v", err)
	}
}

func TestPiCaptureKeyForAUserInstalledPackageIsRemovedWithoutThePackage(t *testing.T) {
	config, fake := piCaptureMachine(t, true)

	outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
	if outcome.Error != "" || outcome.State != tracePluginUsers || len(fake.calls) != 0 {
		t.Fatalf("outcome = %+v, pi calls = %v; want the user's package left alone", outcome, fake.calls)
	}
	if piStoredKey(t, config)["api_key"] != "sk-live" {
		t.Fatal("the key was not stored for a user-installed package")
	}
	if wired, err := piSessionPluginWired(config); err != nil || !wired {
		t.Fatalf("wired = %v, %v", wired, err)
	}

	removed, err := removePiSessionPlugin(config)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v", removed, err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("disconnect ran pi on a package the user installed: %v", fake.calls)
	}
	for _, path := range []string{piSessionSettingsPath(config), piSessionOwnershipPath(config)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still on disk: %v", filepath.Base(path), err)
		}
	}
}

func TestDisconnectPiCaptureDeletesTheKeyEvenWhenPiFails(t *testing.T) {
	config, fake := piCaptureMachine(t, false)
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" {
		t.Fatalf("connect: %+v", outcome)
	}
	fake.failOn = "remove"

	if _, err := removePiSessionPlugin(config); err == nil {
		t.Fatal("a failing 'pi remove' was reported as a clean disconnect")
	}
	if _, err := os.Stat(piSessionSettingsPath(config)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the key file survived a failed disconnect: %v", err)
	}
	// The record stays, so a second disconnect can finish the job.
	if wired, err := piSessionPluginWired(config); err != nil || !wired {
		t.Fatalf("wired = %v, %v; want the record kept for a retry", wired, err)
	}
}

func TestConnectPiCaptureSkipsAPiTooOldForTheExtension(t *testing.T) {
	config, fake := piCaptureMachine(t, false)
	usePiVersion(t, "0.80.3\n")

	outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
	if !strings.Contains(outcome.Skipped, "Pi 0.80.3 is older than 0.80.4") || outcome.Error != "" {
		t.Fatalf("outcome = %+v", outcome)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("an old pi still had the package installed: %v", fake.calls)
	}
	for _, path := range []string{piSessionSettingsPath(config), piSessionOwnershipPath(config)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s was written for a pi that cannot run the extension: %v", filepath.Base(path), err)
		}
	}

	// The first release with both events is accepted.
	usePiVersion(t, "0.80.4\n")
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Skipped != "" || outcome.Error != "" {
		t.Fatalf("pi 0.80.4: outcome = %+v", outcome)
	}
}

func TestPiCaptureNoticesAPackageRemovedByHand(t *testing.T) {
	for name, source := range map[string]func(t *testing.T) string{
		"git source": func(*testing.T) string { return "" },
		// Named relative to the working directory, as a checkout usually is.
		"local folder": func(t *testing.T) string {
			checkout := t.TempDir()
			t.Chdir(filepath.Dir(checkout))
			return filepath.Base(checkout)
		},
	} {
		t.Run(name, func(t *testing.T) {
			config, fake := piCaptureMachine(t, false)
			t.Setenv(piSessionSourceEnv, source(t))
			pluginRows := func() []wiredTarget {
				return wiredTargets([]string{"pi"}, []string{capCapture}, &setupOptions{})
			}

			if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" || outcome.State != tracePluginInstalled {
				t.Fatalf("connect: %+v", outcome)
			}
			if rows := pluginRows(); len(rows) != 1 || rows[0].status != "pass" {
				t.Fatalf("status rows after connect = %+v, want one pass row", rows)
			}
			owned, err := readPiSessionOwnership(config)
			if err != nil {
				t.Fatal(err)
			}
			fake.removeByHand(t, owned.Source)

			if wired, err := piSessionPluginWired(config); wired || !errors.Is(err, errPiCaptureWithoutPackage) {
				t.Fatalf("wired = %v, %v; want the missing package reported", wired, err)
			}
			if rows := pluginRows(); len(rows) != 1 || rows[0].status != "warn" {
				t.Fatalf("status rows with the package gone = %+v, want one warn row", rows)
			}

			again := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
			if again.Error != "" || again.State != tracePluginInstalled || fake.ran("install") != 1 {
				t.Fatalf("second connect: outcome = %+v, pi calls = %v; want the package installed again", again, fake.calls)
			}
			if rows := pluginRows(); len(rows) != 1 || rows[0].status != "pass" {
				t.Fatalf("status rows after the second connect = %+v, want one pass row", rows)
			}
		})
	}
}

func TestDisconnectPiCaptureFinishesWhenThePackageIsAlreadyGone(t *testing.T) {
	config, fake := piCaptureMachine(t, false)
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" {
		t.Fatalf("connect: %+v", outcome)
	}
	owned, err := readPiSessionOwnership(config)
	if err != nil {
		t.Fatal(err)
	}
	fake.removeByHand(t, owned.Source)

	removed, err := removePiSessionPlugin(config)
	if err != nil || !removed {
		t.Fatalf("remove = %v, %v; want the key file removed and no error", removed, err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("disconnect asked pi to remove a package it does not list: %v", fake.calls)
	}
	for _, path := range []string{piSessionSettingsPath(config), piSessionOwnershipPath(config)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still on disk: %v", filepath.Base(path), err)
		}
	}
	if removed, err := removePiSessionPlugin(config); err != nil || removed {
		t.Fatalf("second remove = %v, %v; want nothing left to do", removed, err)
	}
}

func piCaptureCommand(t *testing.T, disconnect bool, extra ...string) (string, error) {
	t.Helper()
	var err error
	out := captureOutput(t, func() {
		command := NewConnectCommand()
		if disconnect {
			command = NewDisconnectCommand()
		}
		command.SetArgs(append([]string{"pi", capCapture}, extra...))
		err = command.Execute()
	})
	return out, err
}

func TestPiCaptureConnectStatusAndDisconnectThroughTheCommand(t *testing.T) {
	otelMachine(t)
	config, fake := piCaptureMachine(t, false)
	usePiVersion(t, "1.8.0\n")

	out, err := piCaptureCommand(t, false)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if fake.ran("install") != 1 || !strings.Contains(out, piSessionPluginName) {
		t.Fatalf("connect did not install the extension: pi calls = %v\n%s", fake.calls, out)
	}
	stored := piStoredKey(t, config)
	if stored["api_key"] != "sk-live" || !strings.HasSuffix(stored["endpoint"], "/v2/otel") {
		t.Fatalf("key file holds %d fields, endpoint %q", len(stored), stored["endpoint"])
	}

	// connect status prints its report on stdout, so it is read the way a
	// person at a terminal reads it.
	out = captureStatus(t, func() {
		command := NewConnectCommand()
		command.SetArgs([]string{"status", "pi", capCapture})
		err = command.Execute()
	})
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, piSessionPluginName) {
		t.Fatalf("status omitted the extension connect installed:\n%s", out)
	}

	out, err = piCaptureCommand(t, true, "--yes")
	if err != nil {
		t.Fatalf("disconnect: %v\n%s", err, out)
	}
	if fake.ran("remove") != 1 || !strings.Contains(out, piSessionPluginName) {
		t.Fatalf("disconnect did not remove the extension: pi calls = %v\n%s", fake.calls, out)
	}
	for _, path := range []string{piSessionSettingsPath(config), piSessionOwnershipPath(config)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still on disk: %v", filepath.Base(path), err)
		}
	}
}

// The pi column is what pi 1.8.0's own parser gives for the source, host and
// path, and empty where pi does not take it for a git package. piGitRepo
// answers only where it gives the same, so a row has pi's answer or none.
func TestPiGitRepoAnswersAsPiOrNotAtAll(t *testing.T) {
	rows := []struct{ source, pi, want string }{
		// Spelled plainly: the answer is pi's.
		{"git:github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"git:github.com/orq-ai/assistant-plugins@v6.11.1", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"git:github.com/orq-ai/assistant-plugins@feature/a-b", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"https://github.com/orq-ai/assistant-plugins.git", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"http://github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"git:https://github.com/o/r@v1", "github.com/o/r", "github.com/o/r"},
		{"git:git@github.com:orq-ai/assistant-plugins@v6.11.1", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"ssh://git@github.com/orq-ai/assistant-plugins.git#v6.11", "github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins"},
		{"ssh://deploy@host/o/r@v1", "host/o/r", "host/o/r"},
		{"ssh://deploy@host/team/fork@v1", "host/team/fork", "host/team/fork"},
		{"https://x-access-token:abc@github.com/o/r", "github.com/o/r", "github.com/o/r"},
		{"git:git@host:o/r@v1", "host/o/r", "host/o/r"},
		{"git:host.example/g/s/r", "host.example/g/s/r", "host.example/g/s/r"},
		{"https://host.example/o/r?x=1", "host.example/o/r", "host.example/o/r"},
		{"https://host.example/o/r.git@v1#x", "host.example/o/r", "host.example/o/r"},
		{"https://github.com/Orq-AI/Assistant-Plugins", "github.com/Orq-AI/Assistant-Plugins", "github.com/Orq-AI/Assistant-Plugins"},
		{"git:git@host.example:2222/o/r", "host.example/2222/o/r", "host.example/2222/o/r"},

		// Not a git package for pi either. It wants an owner and a repo, so
		// a path of one part is none, whatever follows the @.
		{"git:git@host:repo@v1", "", ""},
		{"git:git@host:other@v1", "", ""},
		{"git:host/o/r", "", ""},
		{"git://host.example/o/r", "", ""},
		{"git@github.com:o/r", "", ""},
		{"HTTPS://host.example/o/r", "", ""},
		{"git:git@host.example:/o/r", "", ""},
		{"https://host.example/o/r@v1/../../x", "", ""},
		{"../../Projects/assistant-plugins", "", ""},
		{"npm:@orq-ai/something", "", ""},

		// pi takes these for a git package by a rule of the host or the
		// form. No answer here, and the source is compared as written.
		{"https://github.com/orq-ai/assistant-plugins/", "github.com/orq-ai/assistant-plugins", ""},
		{"https://github.com/orq-ai/assistant-plugins/tree/main", "github.com/orq-ai/assistant-plugins", ""},
		{"https://www.github.com/orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins", ""},
		{"git:orq-ai/assistant-plugins", "github.com/orq-ai/assistant-plugins", ""},
		{"git:deploy@github.com:o/r", "github.com/o/r", ""},
		{"https://github.com/o/r.git.git", "github.com/o/r", ""},
		{"git:github.com/o/r@", "github.com/o/r@", ""},
		{"git:gitlab.com/o/r@feature/a-b", "gitlab.com/o/r@feature/a-b", ""},
		{"https://host.example:8080/o/r", "host.example/o/r", ""},
		{"git:host.example:8080/o/r", "host.example:8080/o/r", ""},
		{"https://HOST.example/o/r", "host.example/o/r", ""},
		{"git:HOST.example/o/r", "HOST.example/o/r", ""},
		{"https://1.2/o/r", "1.0.0.2/o/r", ""},
		{"git:host.example/o/r/", "host.example/o/r/", ""},
		{"git:host.example/o/r#v1", "host.example/o/r#v1", ""},
		{"https://host.example/o/../r/s", "host.example/r/s", ""},
		{"https://host.example/o/%72", "host.example/o/%72", ""},
	}
	for _, row := range rows {
		if row.want != "" && row.want != row.pi {
			t.Errorf("the row for %q answers %q where pi gives %q", row.source, row.want, row.pi)
		}
		if got, ok := piGitRepo(row.source); got != row.want || ok != (row.want != "") {
			t.Errorf("piGitRepo(%q) = %q, %v; want %q (pi gives %q)", row.source, got, ok, row.want, row.pi)
		}
	}
}

func TestPiCaptureFollowsThePackageToAnotherRef(t *testing.T) {
	const repo = "git:github.com/orq-ai/assistant-plugins"
	connect := func(t *testing.T, config string) tracePluginOutcome {
		t.Helper()
		outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
		if outcome.Error != "" {
			t.Fatalf("connect: %+v", outcome)
		}
		return outcome
	}
	listed := func(t *testing.T, config string) []string {
		t.Helper()
		sources, err := piPackages(config)
		if err != nil {
			t.Fatal(err)
		}
		return sources
	}

	t.Run("the user installs another ref by hand", func(t *testing.T) {
		config, fake := piCaptureMachine(t, false)
		t.Setenv(piSessionSourceEnv, repo+"@v1")
		connect(t, config)
		if err := fake.run("install", repo+"@v2"); err != nil {
			t.Fatal(err)
		}
		fake.calls = nil

		if wired, err := piSessionPluginWired(config); err != nil || !wired {
			t.Fatalf("wired = %v, %v; the package is still installed", wired, err)
		}
		if removed, err := removePiSessionPlugin(config); err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		if fake.ran("remove") != 1 || len(listed(t, config)) != 0 {
			t.Fatalf("disconnect left the package installed: pi calls = %v, packages = %v", fake.calls, listed(t, config))
		}
	})

	t.Run("a newer CLI pins a newer release", func(t *testing.T) {
		config, fake := piCaptureMachine(t, false)
		t.Setenv(piSessionSourceEnv, repo+"@v1")
		connect(t, config)
		fake.calls = nil

		// The same release again installs nothing.
		if again := connect(t, config); again.State != tracePluginAlready || len(fake.calls) != 0 {
			t.Fatalf("same release: outcome = %+v, pi calls = %v", again, fake.calls)
		}

		t.Setenv(piSessionSourceEnv, repo+"@v2")
		if moved := connect(t, config); moved.State != tracePluginInstalled || fake.ran("install") != 1 {
			t.Fatalf("newer release: outcome = %+v, pi calls = %v", moved, fake.calls)
		}
		if got := listed(t, config); !slices.Equal(got, []string{repo + "@v2"}) {
			t.Fatalf("packages = %v, want the newer release alone", got)
		}
		if owned, err := readPiSessionOwnership(config); err != nil || owned.Source != repo+"@v2" {
			t.Fatalf("record = %+v, %v; want the newer release", owned, err)
		}
	})
}

func TestPiListedSourceTellsApartReposOfTheSameUser(t *testing.T) {
	config, _ := piCaptureMachine(t, false)
	settings := `{"packages": ["ssh://deploy@host/c/d"]}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(config), "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if listed, err := piPackageListed(config, "ssh://deploy@host/a/b"); err != nil || listed {
		t.Fatalf("listed = %v, %v; another repo of the same user is not this package", listed, err)
	}
	if listed, err := piPackageListed(config, "ssh://deploy@host/c/d@v2"); err != nil || !listed {
		t.Fatalf("listed = %v, %v; want the same repo found at another ref", listed, err)
	}

	// With one path part pi has no git package, so the two are told apart by
	// the whole text and the shared "@v1" does not make them one.
	settings = `{"packages": ["git:git@host:other@v1"]}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(config), "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if listed, err := piPackageListed(config, "git:git@host:repo@v1"); err != nil || listed {
		t.Fatalf("listed = %v, %v; a source with another name is not this package", listed, err)
	}
	if listed, err := piPackageListed(config, "git:git@host:other@v1"); err != nil || !listed {
		t.Fatalf("listed = %v, %v; want the source found as written", listed, err)
	}
}

func TestPiCaptureInstallsTheVendoredRelease(t *testing.T) {
	t.Setenv(piSessionSourceEnv, "")
	ref := launch.PiSessionPluginRef()
	if ref == "" {
		t.Fatal("the embedded extension carries no release tag to pin the install to")
	}
	if want := "git:github.com/" + launch.TraceMarketplaceRepo + "@" + ref; piSessionSource() != want {
		t.Fatalf("source = %q, want %q", piSessionSource(), want)
	}
}

func TestConnectPiCaptureLeavesAnotherRepoAlone(t *testing.T) {
	config, fake := piCaptureMachine(t, false)
	t.Setenv(piSessionSourceEnv, "git:github.com/orq-ai/assistant-plugins@v1")
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" {
		t.Fatalf("connect: %+v", outcome)
	}
	fake.calls = nil

	t.Setenv(piSessionSourceEnv, "git:github.com/someone/fork@v1")
	again := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false)
	if again.Error != "" || again.State != tracePluginAlready || len(fake.calls) != 0 {
		t.Fatalf("outcome = %+v, pi calls = %v; a source from another repo is not an update of the installed one", again, fake.calls)
	}
}

func TestConnectPiCaptureStoresTheKeyWhenTheUpdateFails(t *testing.T) {
	const repo = "git:github.com/orq-ai/assistant-plugins"
	config, fake := piCaptureMachine(t, false)
	t.Setenv(piSessionSourceEnv, repo+"@v1")
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" {
		t.Fatalf("connect: %+v", outcome)
	}

	t.Setenv(piSessionSourceEnv, repo+"@v2")
	fake.failOn = "install"
	outcome := connectPiSessionPlugin(config, "sk-rotated", "https://api.example.test/v2/otel", false)
	if !strings.Contains(outcome.Error, "could not update the extension") {
		t.Fatalf("outcome = %+v; want the failed update reported", outcome)
	}
	if piStoredKey(t, config)["api_key"] != "sk-rotated" {
		t.Fatal("the failed update kept the old key, though the installed release still captures")
	}
	if owned, err := readPiSessionOwnership(config); err != nil || owned.Source != repo+"@v1" {
		t.Fatalf("record = %+v, %v; want the release that is still installed", owned, err)
	}
}

func TestConnectPiCaptureReportsTheUpdateAndTheKeyFailureTogether(t *testing.T) {
	const repo = "git:github.com/orq-ai/assistant-plugins"
	config, fake := piCaptureMachine(t, false)
	t.Setenv(piSessionSourceEnv, repo+"@v1")
	if outcome := connectPiSessionPlugin(config, "sk-live", "https://api.example.test/v2/otel", false); outcome.Error != "" {
		t.Fatalf("connect: %+v", outcome)
	}
	// A file where the key's folder belongs, so the key cannot be written.
	folder := filepath.Dir(piSessionSettingsPath(config))
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(folder, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(piSessionSourceEnv, repo+"@v2")
	fake.failOn = "install"
	outcome := connectPiSessionPlugin(config, "sk-rotated", "https://api.example.test/v2/otel", false)
	for _, want := range []string{"could not update the extension", "could not store the extension's API key"} {
		if !strings.Contains(outcome.Error, want) {
			t.Errorf("error = %q; want it to name %q", outcome.Error, want)
		}
	}
}
