package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

type fakePiPackages struct {
	calls  [][]string
	failOn string
}

func (f *fakePiPackages) run(args ...string) error {
	f.calls = append(f.calls, args)
	if f.failOn != "" && args[0] == f.failOn {
		return errors.New("pi " + args[0] + ": exit status 1")
	}
	return nil
}

// piCaptureMachine gives a pi agent dir in a temp home and a fake pi package
// manager. userPackage lists the plugins repo in pi's settings.json, as a
// package the user installed by hand does.
func piCaptureMachine(t *testing.T, userPackage bool) (configPath string, fake *fakePiPackages) {
	t.Helper()
	agentDir := filepath.Join(t.TempDir(), ".pi", "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if userPackage {
		settings := `{"packages": ["git:github.com/orq-ai/assistant-plugins"]}`
		if err := os.WriteFile(filepath.Join(agentDir, "settings.json"), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fake = &fakePiPackages{}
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
