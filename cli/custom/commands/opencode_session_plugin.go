package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

const (
	openCodeVersionTimeout    = 10 * time.Second
	openCodeSessionPluginName = "orq-trace-opencode"
)

// probeOpenCodeVersion runs `opencode --version`. Tests replace it, so no
// test depends on an installed OpenCode.
var probeOpenCodeVersion = func() (string, error) { return execBinaryVersion("opencode") }

// execBinaryVersion runs `<binary> --version` and returns what it printed.
func execBinaryVersion(binary string) (string, error) {
	bin, err := exec.LookPath(binary)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), openCodeVersionTimeout)
	defer cancel()
	var stdout bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "--version")
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", err
	}
	return stdout.String(), nil
}

// openCodeSessionOwnership records what connect added, so disconnect removes
// only that: an entry or directory the user made stays.
type openCodeSessionOwnership struct {
	Version   int    `json:"version"`
	PluginDir string `json:"plugin_dir,omitempty"`
	Entry     bool   `json:"entry"`
}

func openCodeSessionOwnershipPath(configPath string) string {
	return configPath + ".orq-session-plugin.json"
}

func openCodeSessionPluginDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "orq", openCodeSessionPluginName)
}

func readOpenCodeSessionOwnership(configPath string) (*openCodeSessionOwnership, error) {
	raw, err := os.ReadFile(openCodeSessionOwnershipPath(configPath))
	if err != nil {
		return nil, err
	}
	var owned openCodeSessionOwnership
	if err := json.Unmarshal(raw, &owned); err != nil || owned.Version != 1 {
		return nil, fmt.Errorf("%s: invalid orq ownership file", openCodeSessionOwnershipPath(configPath))
	}
	return &owned, nil
}

func writeOpenCodeSessionOwnership(configPath string, owned *openCodeSessionOwnership) error {
	raw, err := json.MarshalIndent(owned, "", "  ")
	if err != nil {
		return err
	}
	return auth.WriteSecretFile(openCodeSessionOwnershipPath(configPath), raw)
}

func openCodePluginTarget(entry any) string {
	switch v := entry.(type) {
	case string:
		return v
	case map[string]any:
		target, _ := v["package"].(string)
		return target
	}
	return ""
}

func openCodePluginEntries(cfg map[string]any, configPath string) ([]any, error) {
	raw, present := cfg["plugins"]
	if !present {
		return nil, nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%s: plugins is not a list — left untouched", configPath)
	}
	return entries, nil
}

func indexOfOpenCodePlugin(entries []any, dir string) int {
	return slices.IndexFunc(entries, func(entry any) bool {
		target := openCodePluginTarget(entry)
		return target != "" && filepath.Clean(target) == filepath.Clean(dir)
	})
}

func openCodeSessionEntry(dir, endpoint string) map[string]any {
	return map[string]any{"package": dir, "options": map[string]any{"endpoint": endpoint}}
}

// connectOpenCodeSessionPlugin copies the embedded orq-trace-opencode plugin
// next to opencode.json and lists it under plugins, so sessions run outside
// `orq launch opencode` are captured. The plugin reads ORQ_API_KEY from the
// environment: no key is stored.
func connectOpenCodeSessionPlugin(configPath, _, endpoint string, _ bool) tracePluginOutcome {
	output, err := probeOpenCodeVersion()
	version, parsed := launch.ParseOpenCodeVersion(output)
	switch {
	case err != nil || !parsed:
		return tracePluginOutcome{Skipped: launch.OpenCodeVersionUnreadableWarning}
	case !launch.OpenCodeSupportsSessionPlugin(version):
		return tracePluginOutcome{Skipped: launch.OpenCodeSessionTooOldWarning(version)}
	}
	cfg, err := readJSONConfig(configPath)
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	entries, err := openCodePluginEntries(cfg, configPath)
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	owned, err := readOpenCodeSessionOwnership(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	if owned == nil {
		owned = &openCodeSessionOwnership{Version: 1}
	}
	wasOwned := owned.Entry

	dir := openCodeSessionPluginDir(configPath)
	if err := os.RemoveAll(dir); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.CopyFS(dir, launch.OpenCodeSessionPlugin()); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	owned.PluginDir = dir

	outcome := tracePluginOutcome{State: tracePluginInstalled}
	switch at := indexOfOpenCodePlugin(entries, dir); {
	case at < 0:
		owned.Entry = true
		entries = append(entries, openCodeSessionEntry(dir, endpoint))
	case !owned.Entry:
		outcome.State = tracePluginUsers
	default:
		entries[at] = openCodeSessionEntry(dir, endpoint)
		if wasOwned {
			outcome.State = tracePluginAlready
		}
	}
	if err := writeOpenCodeSessionOwnership(configPath, owned); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if outcome.State != tracePluginUsers {
		cfg["plugins"] = entries
		if err := writeJSONConfig(configPath, cfg); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
	}
	return outcome
}

// removeOpenCodeSessionPlugin undoes connectOpenCodeSessionPlugin: the plugins
// entry and the directory, each only when connect added it. A missing sidecar
// removes nothing, and it is deleted last.
func removeOpenCodeSessionPlugin(configPath string) (bool, error) {
	owned, err := readOpenCodeSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	removed := false
	if owned.Entry {
		cleared, err := removeOpenCodePluginEntry(configPath, ownedOpenCodePluginDir(configPath, owned))
		if err != nil {
			return false, err
		}
		removed = cleared
	}
	if owned.PluginDir != "" && filepath.Base(owned.PluginDir) == openCodeSessionPluginName {
		if _, err := os.Stat(owned.PluginDir); err == nil {
			if err := os.RemoveAll(owned.PluginDir); err != nil {
				return removed, err
			}
			removed = true
			_ = os.Remove(filepath.Dir(owned.PluginDir))
		}
	}
	if err := os.Remove(openCodeSessionOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

func ownedOpenCodePluginDir(configPath string, owned *openCodeSessionOwnership) string {
	if owned.PluginDir != "" {
		return owned.PluginDir
	}
	return openCodeSessionPluginDir(configPath)
}

func removeOpenCodePluginEntry(configPath, dir string) (bool, error) {
	cfg, err := readJSONConfig(configPath)
	if err != nil {
		return false, err
	}
	entries, err := openCodePluginEntries(cfg, configPath)
	if err != nil {
		return false, err
	}
	at := indexOfOpenCodePlugin(entries, dir)
	if at < 0 {
		return false, nil
	}
	entries = slices.Delete(entries, at, at+1)
	if len(entries) == 0 {
		delete(cfg, "plugins")
	} else {
		cfg["plugins"] = entries
	}
	return true, writeJSONConfig(configPath, cfg)
}

// openCodeSessionPluginWired reports a plugin connect set up that is still
// listed and on disk. Either part missing under a sidecar is an error, so
// status warns while disconnect can still reach what is left.
func openCodeSessionPluginWired(configPath string) (bool, error) {
	owned, err := readOpenCodeSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !owned.Entry && owned.PluginDir == "" {
		return false, nil
	}
	dir := ownedOpenCodePluginDir(configPath, owned)
	cfg, err := readJSONConfig(configPath)
	if err != nil {
		return false, err
	}
	entries, err := openCodePluginEntries(cfg, configPath)
	if err != nil {
		return false, err
	}
	if indexOfOpenCodePlugin(entries, dir) < 0 {
		return false, fmt.Errorf("%s is not listed under plugins in %s", openCodeSessionPluginName, configPath)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.js")); err != nil {
		return false, fmt.Errorf("%s has no index.js", dir)
	}
	return true, nil
}
