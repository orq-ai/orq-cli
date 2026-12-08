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
	runCodexPlugin = func(...string) (string, error) { return "", errCodexCLIMissing }
}

type fakeCodexPlugins struct {
	installed    []map[string]any
	marketplaces []string
	calls        [][]string
	failOn       string
}

func (f *fakeCodexPlugins) run(args ...string) (string, error) {
	f.calls = append(f.calls, args)
	if f.failOn != "" && slices.Equal(args[:min(len(args), len(strings.Fields(f.failOn)))], strings.Fields(f.failOn)) {
		return "", errors.New("codex plugin " + args[0] + ": exit status 1: network unreachable")
	}
	switch {
	case args[0] == "list":
		raw, _ := json.Marshal(map[string]any{"installed": f.installed})
		return string(raw), nil
	case args[0] == "marketplace" && args[1] == "list":
		markets := []map[string]string{}
		for _, m := range f.marketplaces {
			markets = append(markets, map[string]string{"name": m, "root": "/x"})
		}
		raw, _ := json.Marshal(map[string]any{"marketplaces": markets})
		return string(raw), nil
	case args[0] == "marketplace" && args[1] == "add":
		f.marketplaces = append(f.marketplaces, launch.CodexMarketplaceName)
	case args[0] == "add":
		f.installed = append(f.installed, map[string]any{"pluginId": args[1], "enabled": true})
	case args[0] == "remove":
		f.installed = slices.DeleteFunc(f.installed, func(p map[string]any) bool { return p["pluginId"] == args[1] })
	case args[0] == "marketplace" && args[1] == "remove":
		f.marketplaces = slices.DeleteFunc(f.marketplaces, func(m string) bool { return m == args[2] })
	}
	return "{}", nil
}

func (f *fakeCodexPlugins) ran(verb ...string) bool {
	for _, call := range f.calls {
		if len(call) >= len(verb) && slices.Equal(call[:len(verb)], verb) {
			return true
		}
	}
	return false
}

func useFakeCodexPlugins(t *testing.T, f *fakeCodexPlugins) {
	t.Helper()
	previous := runCodexPlugin
	runCodexPlugin = f.run
	t.Cleanup(func() { runCodexPlugin = previous })
}

func codexOtelMachine(t *testing.T) (configPath string) {
	t.Helper()
	otelMachine(t)
	codexHome := filepath.Join(t.TempDir(), "codex")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	return filepath.Join(codexHome, "config.toml")
}

func connectCodexOtel(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	var err error
	out := captureOutput(t, func() {
		c := NewConnectCommand()
		c.SetArgs(append([]string{"codex", "otel"}, extra...))
		err = c.Execute()
	})
	return out, err
}

func disconnectCodexOtel(t *testing.T) string {
	t.Helper()
	return captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"codex", "otel", "--yes"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
	})
}

func TestConnectCodexOtelInstallsMarketplaceAndPluginWithKeyFile(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)

	out, err := connectCodexOtel(t)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if !fake.ran("marketplace", "add", launch.TraceMarketplaceRepo) || !fake.ran("add", launch.CodexTracePluginRef) {
		t.Fatalf("marketplace and plugin not installed: %v", fake.calls)
	}
	keyPath := filepath.Join(filepath.Dir(config), "orq", "orq-trace-codex.json")
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("key file missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(filepath.Dir(keyPath))
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("orq dir mode = %v, %v, want 0700", dirInfo.Mode().Perm(), err)
	}
	var stored map[string]string
	if err := json.Unmarshal(mustRead(t, keyPath), &stored); err != nil {
		t.Fatalf("key file is not JSON: %v", err)
	}
	if stored["api_key"] != "sk-live" || !strings.HasSuffix(stored["endpoint"], "/v2/otel") {
		t.Errorf("key file = %v", stored)
	}
	owned, err := readTracePluginOwnership(config)
	if err != nil || !owned.Plugin || !owned.Marketplace || !owned.KeyFile {
		t.Fatalf("ownership not recorded: %+v, %v", owned, err)
	}
	if !strings.Contains(out, "Trust orq-trace-codex once in Codex: type /hooks and approve it.") {
		t.Errorf("connect omitted the trust hint:\n%s", out)
	}
	if _, err := os.Stat(config); err == nil {
		t.Errorf("connect wrote %s; the Codex capability has no native settings", config)
	}
}

func TestConnectCodexOtelNeverPutsTheKeyOnArgvOrOutput(t *testing.T) {
	codexOtelMachine(t)
	fake := &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)

	out, err := connectCodexOtel(t)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	for _, call := range fake.calls {
		for _, arg := range call {
			if strings.Contains(arg, "sk-live") {
				t.Fatalf("the key reached argv: %v", call)
			}
		}
	}
	if strings.Contains(out, "sk-live") {
		t.Fatalf("the key reached the output:\n%s", out)
	}
}

func TestConnectCodexOtelStoresTheKeyForAUserInstalledPlugin(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{
		installed:    []map[string]any{{"pluginId": launch.CodexTracePluginRef, "enabled": false}},
		marketplaces: []string{launch.CodexMarketplaceName},
	}
	useFakeCodexPlugins(t, fake)

	out, err := connectCodexOtel(t)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if fake.ran("add") || fake.ran("remove") || fake.ran("marketplace", "add") {
		t.Fatalf("a user-installed plugin was changed: %v", fake.calls)
	}
	for _, call := range fake.calls {
		for _, arg := range call {
			if strings.Contains(arg, "sk-live") {
				t.Fatalf("the key reached argv: %v", call)
			}
		}
	}
	owned, err := readTracePluginOwnership(config)
	if err != nil || owned.Plugin || owned.Marketplace || !owned.KeyFile {
		t.Fatalf("ownership = %+v, %v; want plugin:false marketplace:false key_file:true", owned, err)
	}
	keyPath := codexTraceKeyPath(config)
	info, err := os.Stat(keyPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file = %v, %v; want mode 0600", info, err)
	}
	var stored map[string]string
	if err := json.Unmarshal(mustRead(t, keyPath), &stored); err != nil || stored["api_key"] != "sk-live" {
		t.Fatalf("key file = %v, %v", stored, err)
	}
	if !strings.Contains(out, "installed by you") {
		t.Errorf("connect did not say the plugin is the user's:\n%s", out)
	}

	disconnectCodexOtel(t)
	if fake.ran("remove") || fake.ran("marketplace", "remove") {
		t.Fatalf("disconnect removed what the user installed: %v", fake.calls)
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Error("key file survived disconnect")
	}
	if _, err := os.Stat(tracePluginOwnershipPath(config)); err == nil {
		t.Error("ownership file survived disconnect")
	}
}

func TestSetupFinalScreenShowsTheCodexTrustHint(t *testing.T) {
	codexOtelMachine(t)
	useFakeCodexPlugins(t, &fakeCodexPlugins{})
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true}
	var progress strings.Builder
	results := connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"codex"}, nil)
	var screen strings.Builder
	printFinalScreen(&reporter{w: &screen}, results, nil, true, opts)
	if !strings.Contains(screen.String(), "orq-trace-codex") || !strings.Contains(screen.String(), "type /hooks and approve it") {
		t.Fatalf("final screen omitted the plugin row or the trust hint:\n%s", screen.String())
	}
}

func TestConnectCodexOtelSkipsWithoutTheCodexCLI(t *testing.T) {
	config := codexOtelMachine(t)

	out, err := connectCodexOtel(t)
	if err != nil {
		t.Fatalf("connect must not fail without the codex CLI: %v\n%s", err, out)
	}
	if !strings.Contains(out, "the codex CLI is not on PATH") {
		t.Errorf("skip not explained:\n%s", out)
	}
	if _, err := os.Stat(tracePluginOwnershipPath(config)); err == nil {
		t.Error("ownership written although nothing was installed")
	}
}

func TestConnectCodexOtelReportsAFailedInstallAndStopsThere(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{failOn: "add " + launch.CodexTracePluginRef}
	useFakeCodexPlugins(t, fake)

	out, err := connectCodexOtel(t)
	if err == nil {
		t.Fatalf("connect succeeded although the plugin install failed:\n%s", out)
	}
	if !strings.Contains(out, "network unreachable") {
		t.Errorf("failure not reported:\n%s", out)
	}
	if _, statErr := os.Stat(codexTraceKeyPath(config)); statErr == nil {
		t.Error("key file written after a failed install")
	}
	owned, readErr := readTracePluginOwnership(config)
	if readErr != nil || !owned.Marketplace || owned.Plugin {
		t.Fatalf("the marketplace connect added must stay recorded for cleanup: %+v, %v", owned, readErr)
	}
}

func TestDisconnectCodexOtelRemovesOnlyWhatConnectOwns(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)
	if out, err := connectCodexOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	fake.installed = append(fake.installed, map[string]any{"pluginId": "other@" + launch.CodexMarketplaceName, "enabled": true})

	out := disconnectCodexOtel(t)
	if !fake.ran("remove", launch.CodexTracePluginRef) {
		t.Fatalf("plugin not removed: %v", fake.calls)
	}
	if fake.ran("marketplace", "remove") {
		t.Fatalf("marketplace removed while another plugin comes from it: %v", fake.calls)
	}
	if _, err := os.Stat(codexTraceKeyPath(config)); err == nil {
		t.Error("key file survived disconnect")
	}
	if _, err := os.Stat(tracePluginOwnershipPath(config)); err == nil {
		t.Error("ownership file survived disconnect")
	}
	if !strings.Contains(out, "orq-trace-codex") {
		t.Errorf("disconnect did not report the plugin:\n%s", out)
	}

	fake = &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)
	if out, err := connectCodexOtel(t); err != nil {
		t.Fatalf("second connect: %v\n%s", err, out)
	}
	disconnectCodexOtel(t)
	if !fake.ran("marketplace", "remove", launch.CodexMarketplaceName) {
		t.Fatalf("marketplace not removed when nothing else uses it: %v", fake.calls)
	}
}

func TestDisconnectCodexOtelKeepsAMarketplaceTheUserAdded(t *testing.T) {
	codexOtelMachine(t)
	fake := &fakeCodexPlugins{marketplaces: []string{launch.CodexMarketplaceName}}
	useFakeCodexPlugins(t, fake)
	if out, err := connectCodexOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if fake.ran("marketplace", "add") {
		t.Fatalf("an existing marketplace was added again: %v", fake.calls)
	}

	disconnectCodexOtel(t)
	if !fake.ran("remove", launch.CodexTracePluginRef) || fake.ran("marketplace", "remove") {
		t.Fatalf("disconnect must remove the plugin only: %v", fake.calls)
	}
}

func TestCodexOtelStatusListsThePluginRowOnlyWhileInstalled(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)

	if wired, err := codexTracePluginWired(config); wired || err != nil {
		t.Fatalf("wired before connect = %v, %v", wired, err)
	}
	if out, err := connectCodexOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if wired, err := codexTracePluginWired(config); !wired || err != nil {
		t.Fatalf("wired after connect = %v, %v", wired, err)
	}
	targets := wiredTargets([]string{"codex"}, []string{capCapture}, &setupOptions{})
	if len(targets) != 1 || targets[0].path != launch.CodexTracePluginRef || targets[0].status != "pass" {
		t.Fatalf("status rows = %+v", targets)
	}
	disconnectCodexOtel(t)
	if wired, err := codexTracePluginWired(config); wired || err != nil {
		t.Errorf("wired after disconnect = %v, %v", wired, err)
	}
}

func TestConnectCodexOtelDryRunPrintsTheRowAndRunsNothing(t *testing.T) {
	config := codexOtelMachine(t)
	fake := &fakeCodexPlugins{}
	useFakeCodexPlugins(t, fake)

	out, err := connectCodexOtel(t, "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "installs orq-trace-codex from orq-ai/assistant-plugins and stores its API key") || !strings.Contains(out, tilde(config)) {
		t.Errorf("dry run omitted the row:\n%s", out)
	}
	if len(fake.calls) != 0 {
		t.Errorf("dry run called codex: %v", fake.calls)
	}
	if _, err := os.Stat(filepath.Dir(codexTraceKeyPath(config))); err == nil {
		t.Error("dry run wrote the key directory")
	}
}

func TestCodexOtelSpecIsComplete(t *testing.T) {
	spec, ok := lookupAgent("codex")
	if !ok {
		t.Fatal("codex is not registered")
	}
	if spec.writeOtel != nil {
		t.Error("codex has no native exporter settings to write")
	}
	if spec.connectTracePlugin == nil || spec.removeTracePlugin == nil || spec.tracePluginWired == nil || spec.otelConfig == nil {
		t.Fatalf("codex trace plugin wiring incomplete: %+v", spec)
	}
	if spec.tracePluginName != "orq-trace-codex" || spec.tracePluginRef != launch.CodexTracePluginRef {
		t.Errorf("plugin name/ref = %q / %q", spec.tracePluginName, spec.tracePluginRef)
	}
}

func TestCodexOtelStatusWarnsWhenTheStoredKeyHasNoActivePlugin(t *testing.T) {
	for name, change := range map[string]func(f *fakeCodexPlugins){
		"uninstalled": func(f *fakeCodexPlugins) { f.installed = nil },
		"disabled":    func(f *fakeCodexPlugins) { f.installed[0]["enabled"] = false },
	} {
		t.Run(name, func(t *testing.T) {
			config := codexOtelMachine(t)
			fake := &fakeCodexPlugins{}
			useFakeCodexPlugins(t, fake)
			if out, err := connectCodexOtel(t); err != nil {
				t.Fatalf("connect: %v\n%s", err, out)
			}
			change(fake)

			targets := wiredTargets([]string{"codex"}, []string{capCapture}, &setupOptions{})
			if len(targets) != 1 || targets[0].path != launch.CodexTracePluginRef || targets[0].status != "warn" {
				t.Fatalf("status rows = %+v, want one warn row", targets)
			}
			if name == "uninstalled" {
				disconnectCodexOtel(t)
				if _, err := os.Stat(codexTraceKeyPath(config)); err == nil {
					t.Error("disconnect did not remove the key file of an uninstalled plugin")
				}
			}
		})
	}
}
