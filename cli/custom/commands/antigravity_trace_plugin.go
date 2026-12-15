package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

const (
	antigravityTracePluginName = "orq-trace-antigravity"
	antigravityOwnedMarker     = ".orq-installed"
	antigravitySettingsFile    = "orq.json"
)

func antigravityPluginDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "plugins", antigravityTracePluginName), nil
}

func antigravityPluginPath(bool) (string, error) { return antigravityPluginDir() }

func detectAntigravity() bool {
	if _, err := exec.LookPath("agy"); err == nil {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	for _, rel := range []string{".gemini/config", ".gemini/antigravity-cli", ".gemini/antigravity-ide", ".gemini/antigravity"} {
		if _, err := os.Stat(filepath.Join(home, rel)); err == nil {
			return true
		}
	}
	return false
}

func antigravityOwned(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, antigravityOwnedMarker))
	return err == nil
}

// connectAntigravityTracePlugin copies the embedded orq-trace-antigravity
// plugin into the directory `agy plugin install` uses, with the key and
// endpoint in its own orq.json. A copy without the sidecar is the user's and
// stays untouched.
func connectAntigravityTracePlugin(dir, key, endpoint string, loginToken bool) tracePluginOutcome {
	if dir == "" {
		return tracePluginOutcome{Error: "no plugin directory for Antigravity"}
	}
	if _, err := exec.LookPath("node"); err != nil {
		return tracePluginOutcome{Skipped: "node not found on PATH"}
	}
	info, err := os.Stat(dir)
	switch {
	case err == nil && !info.IsDir():
		return tracePluginOutcome{Error: fmt.Sprintf("%s is not a directory", dir)}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return tracePluginOutcome{Error: err.Error()}
	}
	exists := err == nil
	if exists && !antigravityOwned(dir) {
		return tracePluginOutcome{State: tracePluginUsers}
	}
	noKey := key == "" || loginToken
	outcome := tracePluginOutcome{State: tracePluginInstalled, NoKey: noKey}
	var kept []byte
	if exists {
		outcome.State = tracePluginAlready
		if noKey {
			kept, _ = os.ReadFile(filepath.Join(dir, antigravitySettingsFile))
		}
		if err := os.RemoveAll(dir); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.WriteFile(filepath.Join(dir, antigravityOwnedMarker), nil, 0o644); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.CopyFS(dir, launch.AntigravityTracePlugin()); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	raw := kept
	if !noKey {
		var err error
		if raw, err = json.MarshalIndent(map[string]string{"apiKey": key, "endpoint": endpoint}, "", "  "); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
	}
	if len(raw) > 0 {
		if err := auth.WriteSecretFile(filepath.Join(dir, antigravitySettingsFile), raw); err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
	}
	return outcome
}

// removeAntigravityTracePlugin deletes the plugin directory connect made. A
// directory without the sidecar is left alone.
func removeAntigravityTracePlugin(dir string) (bool, error) {
	if dir == "" || filepath.Base(dir) != antigravityTracePluginName {
		return false, nil
	}
	if !antigravityOwned(dir) {
		return false, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return false, err
	}
	return true, nil
}

// antigravityTracePluginWired reports a plugin connect installed that still
// has its hooks. A sidecar without hooks.json is an error, so status warns
// while disconnect can still reach what is left.
func antigravityTracePluginWired(dir string) (bool, error) {
	if !antigravityOwned(dir) {
		return false, nil
	}
	if _, err := os.Stat(filepath.Join(dir, "hooks.json")); err != nil {
		return false, fmt.Errorf("%s has no hooks.json", dir)
	}
	return true, nil
}
