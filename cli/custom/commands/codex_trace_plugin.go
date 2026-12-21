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
	"strings"
	"time"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

const codexPluginTimeout = 3 * time.Minute

var errCodexCLIMissing = errors.New("the codex CLI is not on PATH")

// runCodexPlugin runs `codex plugin <args...>`. Tests replace it, so no test
// reaches a real Codex config.
var runCodexPlugin = execCodexPlugin

func execCodexPlugin(args ...string) (string, error) {
	bin, err := exec.LookPath("codex")
	if err != nil {
		return "", errCodexCLIMissing
	}
	ctx, cancel := context.WithTimeout(context.Background(), codexPluginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"plugin"}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := firstLine(strings.TrimSpace(stderr.String()))
		if detail == "" {
			detail = firstLine(strings.TrimSpace(stdout.String()))
		}
		return stdout.String(), fmt.Errorf("codex plugin %s: %v: %s", args[0], err, detail)
	}
	return stdout.String(), nil
}

func listCodexPlugins() ([]launch.CodexInstalledPlugin, error) {
	out, err := runCodexPlugin("list", "--json")
	if err != nil {
		return nil, err
	}
	installed, err := launch.ParseCodexInstalledPlugins(out)
	if err != nil {
		return nil, fmt.Errorf("codex plugin list: %w", err)
	}
	return installed, nil
}

func findCodexTracePlugin(installed []launch.CodexInstalledPlugin) (launch.CodexInstalledPlugin, bool) {
	for _, p := range installed {
		if p.PluginID == launch.CodexTracePluginRef {
			return p, true
		}
	}
	return launch.CodexInstalledPlugin{}, false
}

func codexPluginsFromMarketplace(installed []launch.CodexInstalledPlugin) bool {
	for _, p := range installed {
		if strings.HasSuffix(p.PluginID, "@"+launch.CodexMarketplaceName) {
			return true
		}
	}
	return false
}

func codexMarketplaceKnown() (bool, error) {
	out, err := runCodexPlugin("marketplace", "list", "--json")
	if err != nil {
		return false, err
	}
	var list struct {
		Marketplaces []struct {
			Name string `json:"name"`
		} `json:"marketplaces"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return false, fmt.Errorf("codex plugin marketplace list: %w", err)
	}
	for _, m := range list.Marketplaces {
		if m.Name == launch.CodexMarketplaceName {
			return true, nil
		}
	}
	return false, nil
}

func codexTraceKeyPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "orq", "orq-trace-codex.json")
}

// writeTraceKeyFile stores a trace plugin's key with the endpoint it belongs
// to, in a file only the owner can read. The plugin reads the two together.
func writeTraceKeyFile(path, key, endpoint string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(map[string]string{"api_key": key, "endpoint": endpoint}, "", "  ")
	if err != nil {
		return err
	}
	return auth.WriteSecretFile(path, raw)
}

// connectCodexTracePlugin installs the orq-trace-codex plugin through Codex's
// plugin manager and gives it the key in its own file under CODEX_HOME. The
// key never goes on argv.
func connectCodexTracePlugin(configPath, key, endpoint string, loginToken bool) tracePluginOutcome {
	installed, err := listCodexPlugins()
	if errors.Is(err, errCodexCLIMissing) {
		return tracePluginOutcome{Skipped: err.Error()}
	}
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	owned, err := readTracePluginOwnership(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	if owned == nil {
		owned = &tracePluginOwnership{Version: 1}
	}
	outcome := tracePluginOutcome{State: tracePluginInstalled}
	if p, ok := findCodexTracePlugin(installed); ok {
		switch {
		case !owned.Plugin:
			if err := writeTracePluginOwnership(configPath, owned); err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			outcome.State = tracePluginUsers
		case !p.Active():
			return tracePluginOutcome{Skipped: fmt.Sprintf("%s is installed but disabled; enable it in Codex", launch.CodexTracePluginRef)}
		default:
			outcome.State = tracePluginAlready
		}
	} else {
		known, err := codexMarketplaceKnown()
		if err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
		if !known {
			if _, err := runCodexPlugin("marketplace", "add", launch.TraceMarketplaceRepo, "--json"); err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			owned.Marketplace = true
			if err := writeTracePluginOwnership(configPath, owned); err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
		}
		if _, err := runCodexPlugin("add", launch.CodexTracePluginRef, "--json"); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
		owned.Plugin = true
		if err := writeTracePluginOwnership(configPath, owned); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
	}
	if key == "" || loginToken {
		outcome.NoKey = true
		return outcome
	}
	if err := writeTraceKeyFile(codexTraceKeyPath(configPath), key, endpoint); err != nil {
		outcome.Error = "could not store the plugin's API key: " + err.Error()
		return outcome
	}
	owned.KeyFile = true
	if err := writeTracePluginOwnership(configPath, owned); err != nil {
		outcome.Error = err.Error()
	}
	return outcome
}

// removeCodexTracePlugin undoes connectCodexTracePlugin: the key file, the
// plugin and the marketplace, each only when connect created it, and the
// marketplace only while no other installed plugin comes from it.
func removeCodexTracePlugin(configPath string) (bool, error) {
	owned, err := readTracePluginOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	removed := false
	if owned.KeyFile {
		keyPath := codexTraceKeyPath(configPath)
		switch err := os.Remove(keyPath); {
		case err == nil:
			removed = true
			_ = os.Remove(filepath.Dir(keyPath))
		case !errors.Is(err, os.ErrNotExist):
			return false, err
		}
		owned.KeyFile = false
		if err := writeTracePluginOwnership(configPath, owned); err != nil {
			return removed, err
		}
	}
	if owned.Plugin {
		installed, err := listCodexPlugins()
		if err != nil {
			return removed, fmt.Errorf("%w; remove it with 'codex plugin remove %s'", err, launch.CodexTracePluginRef)
		}
		if _, ok := findCodexTracePlugin(installed); ok {
			if _, err := runCodexPlugin("remove", launch.CodexTracePluginRef, "--json"); err != nil {
				return removed, err
			}
			removed = true
		}
		owned.Plugin = false
		if err := writeTracePluginOwnership(configPath, owned); err != nil {
			return removed, err
		}
	}
	if owned.Marketplace {
		installed, err := listCodexPlugins()
		if err != nil {
			return removed, err
		}
		if !codexPluginsFromMarketplace(installed) {
			if _, err := runCodexPlugin("marketplace", "remove", launch.CodexMarketplaceName, "--json"); err != nil {
				return removed, err
			}
			removed = true
		}
	}
	if err := os.Remove(tracePluginOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

var errCodexKeyWithoutPlugin = errors.New("key stored but orq-trace-codex is not installed or is disabled")

// codexTracePluginWired reports an orq-trace-codex plugin connect set up and that
// Codex still has enabled. A stored key with no active plugin is an error, so
// status warns while disconnect can still reach the key file.
func codexTracePluginWired(configPath string) (bool, error) {
	owned, err := readTracePluginOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !owned.Plugin && !owned.KeyFile {
		return false, nil
	}
	installed, err := listCodexPlugins()
	if err != nil {
		return false, err
	}
	if p, ok := findCodexTracePlugin(installed); ok && p.Active() {
		return true, nil
	}
	if owned.KeyFile {
		return false, errCodexKeyWithoutPlugin
	}
	return false, nil
}
