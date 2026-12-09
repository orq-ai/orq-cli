package commands

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"orq/cli/custom/launch"
)

func init() {
	probeOpenCodeVersion = func() (string, error) { return "", errors.New("opencode is not on PATH") }
}

func useOpenCodeVersion(t *testing.T, output string, err error) {
	t.Helper()
	previous := probeOpenCodeVersion
	probeOpenCodeVersion = func() (string, error) { return output, err }
	t.Cleanup(func() { probeOpenCodeVersion = previous })
}

func openCodeOtelMachine(t *testing.T) (configPath string) {
	t.Helper()
	otelMachine(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "opencode.json")
}

func runOpenCodeOtel(t *testing.T, command string, extra ...string) (string, error) {
	t.Helper()
	var err error
	out := captureOutput(t, func() {
		args := append([]string{"opencode", "otel"}, extra...)
		if command == "connect" {
			c := NewConnectCommand()
			c.SetArgs(args)
			err = c.Execute()
			return
		}
		d := NewDisconnectCommand()
		d.SetArgs(append(args, "--yes"))
		err = d.Execute()
	})
	return out, err
}

func writeOpenCodeConfig(t *testing.T, path string, cfg map[string]any) {
	t.Helper()
	if err := writeJSONConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
}

func openCodePlugins(t *testing.T, path string) []any {
	t.Helper()
	cfg, err := readJSONConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	plugins, _ := cfg["plugins"].([]any)
	return plugins
}

func TestConnectOpenCodeOtelCopiesThePluginAndListsItOnce(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4\n", nil)
	dir := filepath.Join(filepath.Dir(config), "orq", "orq-trace-opencode")

	out, err := runOpenCodeOtel(t, "connect")
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.js")); err != nil {
		t.Fatalf("plugin not copied: %v", err)
	}
	plugins := openCodePlugins(t, config)
	if len(plugins) != 1 {
		t.Fatalf("plugins = %v, want one entry", plugins)
	}
	entry, _ := plugins[0].(map[string]any)
	options, _ := entry["options"].(map[string]any)
	if entry["package"] != dir || !strings.HasSuffix(options["endpoint"].(string), "/v2/otel") {
		t.Errorf("entry = %v", entry)
	}
	if strings.Contains(string(mustRead(t, config)), "sk-live") {
		t.Error("the key was written to opencode.json")
	}
	if !strings.Contains(out, "reads ORQ_API_KEY from the environment") {
		t.Errorf("connect omitted the hint:\n%s", out)
	}
	owned, err := readOpenCodeSessionOwnership(config)
	if err != nil || !owned.Entry || owned.PluginDir != dir {
		t.Fatalf("ownership = %+v, %v", owned, err)
	}

	if out, err := runOpenCodeOtel(t, "connect"); err != nil {
		t.Fatalf("second connect: %v\n%s", err, out)
	}
	if plugins := openCodePlugins(t, config); len(plugins) != 1 {
		t.Fatalf("second connect left %d entries: %v", len(plugins), plugins)
	}
}

func TestOpenCodeOtelKeepsTheUsersOtherPluginEntries(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4", nil)
	writeOpenCodeConfig(t, config, map[string]any{
		"theme":   "dark",
		"plugins": []any{"some-npm-plugin", map[string]any{"package": "/opt/mine", "options": map[string]any{"a": "b"}}},
	})

	if out, err := runOpenCodeOtel(t, "connect"); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if plugins := openCodePlugins(t, config); len(plugins) != 3 {
		t.Fatalf("plugins after connect = %v", plugins)
	}
	runOpenCodeOtel(t, "disconnect")

	plugins := openCodePlugins(t, config)
	if len(plugins) != 2 || plugins[0] != "some-npm-plugin" {
		t.Fatalf("plugins after disconnect = %v", plugins)
	}
	if cfg, _ := readJSONConfig(config); cfg["theme"] != "dark" {
		t.Errorf("other keys lost: %v", cfg)
	}
}

func TestDisconnectOpenCodeOtelRemovesOnlyOwnedParts(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4", nil)
	dir := filepath.Join(filepath.Dir(config), "orq", "orq-trace-opencode")

	t.Run("owned entry and directory", func(t *testing.T) {
		if out, err := runOpenCodeOtel(t, "connect"); err != nil {
			t.Fatalf("connect: %v\n%s", err, out)
		}
		runOpenCodeOtel(t, "disconnect")
		if _, err := os.Stat(dir); err == nil {
			t.Error("plugin directory survived disconnect")
		}
		if len(openCodePlugins(t, config)) != 0 {
			t.Error("entry survived disconnect")
		}
		if _, err := os.Stat(openCodeSessionOwnershipPath(config)); err == nil {
			t.Error("sidecar survived disconnect")
		}
	})

	t.Run("entry the user already had", func(t *testing.T) {
		writeOpenCodeConfig(t, config, map[string]any{"plugins": []any{dir}})
		if out, err := runOpenCodeOtel(t, "connect"); err != nil {
			t.Fatalf("connect: %v\n%s", err, out)
		}
		if plugins := openCodePlugins(t, config); len(plugins) != 1 || plugins[0] != dir {
			t.Fatalf("user entry changed: %v", plugins)
		}
		runOpenCodeOtel(t, "disconnect")
		if plugins := openCodePlugins(t, config); len(plugins) != 1 || plugins[0] != dir {
			t.Errorf("disconnect removed the user's entry: %v", plugins)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Error("plugin directory connect copied survived disconnect")
		}
	})

	t.Run("no sidecar", func(t *testing.T) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeOpenCodeConfig(t, config, map[string]any{"plugins": []any{dir}})
		os.Remove(openCodeSessionOwnershipPath(config))
		if removed, err := removeOpenCodeSessionPlugin(config); removed || err != nil {
			t.Fatalf("remove without a sidecar = %v, %v", removed, err)
		}
		if _, err := os.Stat(dir); err != nil || len(openCodePlugins(t, config)) != 1 {
			t.Error("disconnect removed what connect did not add")
		}
	})

	t.Run("corrupt sidecar", func(t *testing.T) {
		if err := os.WriteFile(openCodeSessionOwnershipPath(config), []byte("{nope"), 0o600); err != nil {
			t.Fatal(err)
		}
		if removed, err := removeOpenCodeSessionPlugin(config); removed || err == nil {
			t.Fatalf("remove with a corrupt sidecar = %v, %v", removed, err)
		}
		if _, err := os.Stat(dir); err != nil || len(openCodePlugins(t, config)) != 1 {
			t.Error("a corrupt sidecar removed something")
		}
	})
}

func TestConnectOpenCodeOtelSkipsWithoutASupportedVersion(t *testing.T) {
	cases := map[string]struct {
		output string
		err    error
		want   string
	}{
		"too old":     {output: "1.19.6", want: launch.OpenCodeSessionTooOldWarning("1.19.6")},
		"unparseable": {output: "dev build", want: launch.OpenCodeVersionUnreadableWarning},
		"probe fails": {err: errors.New("exit status 1"), want: launch.OpenCodeVersionUnreadableWarning},
		"missing":     {err: errors.New("not on PATH"), want: launch.OpenCodeVersionUnreadableWarning},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			config := openCodeOtelMachine(t)
			useOpenCodeVersion(t, tc.output, tc.err)

			out, err := runOpenCodeOtel(t, "connect")
			if err != nil {
				t.Fatalf("connect: %v\n%s", err, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("output omitted %q:\n%s", tc.want, out)
			}
			for _, path := range []string{config, openCodeSessionOwnershipPath(config), filepath.Join(filepath.Dir(config), "orq")} {
				if _, err := os.Stat(path); err == nil {
					t.Errorf("connect wrote %s", path)
				}
			}
		})
	}
}

func TestOpenCodeOtelStatusWarnsWhenAPartIsMissing(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4", nil)
	if wired, err := openCodeSessionPluginWired(config); wired || err != nil {
		t.Fatalf("wired before connect = %v, %v", wired, err)
	}
	if out, err := runOpenCodeOtel(t, "connect"); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if wired, err := openCodeSessionPluginWired(config); !wired || err != nil {
		t.Fatalf("wired after connect = %v, %v", wired, err)
	}
	targets := wiredTargets([]string{"opencode"}, []string{capCapture}, &setupOptions{})
	if len(targets) != 1 || targets[0].path != "orq-trace-opencode" || targets[0].status != "pass" {
		t.Fatalf("status rows = %+v", targets)
	}

	dir := filepath.Join(filepath.Dir(config), "orq", "orq-trace-opencode")
	if err := os.Remove(filepath.Join(dir, "index.js")); err != nil {
		t.Fatal(err)
	}
	targets = wiredTargets([]string{"opencode"}, []string{capCapture}, &setupOptions{})
	if len(targets) != 1 || targets[0].status != "warn" {
		t.Fatalf("status rows with the directory broken = %+v", targets)
	}
	runOpenCodeOtel(t, "disconnect")
	if _, err := os.Stat(dir); err == nil {
		t.Error("disconnect did not remove the broken directory")
	}
}

func TestConnectOpenCodeOtelDryRunWritesNothing(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4", nil)

	out, err := runOpenCodeOtel(t, "connect", "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "orq-trace-opencode plugin next to opencode.json") || !strings.Contains(out, tilde(config)) {
		t.Errorf("dry run omitted the row:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(config), "orq")); err == nil {
		t.Error("dry run copied the plugin")
	}
}

func TestOpenCodeSessionOwnershipFormat(t *testing.T) {
	config := openCodeOtelMachine(t)
	useOpenCodeVersion(t, "2.4.4", nil)
	if out, err := runOpenCodeOtel(t, "connect"); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	var raw map[string]any
	if err := json.Unmarshal(mustRead(t, openCodeSessionOwnershipPath(config)), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["version"] != float64(1) || raw["entry"] != true || raw["plugin_dir"] == "" {
		t.Errorf("sidecar = %v", raw)
	}
}
