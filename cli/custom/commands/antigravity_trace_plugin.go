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
)

func antigravityPluginDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "plugins", antigravityTracePluginName), nil
}

func antigravityPluginPath(bool) (string, error) { return antigravityPluginDir() }

// antigravityKeyPath is where the plugin reads its key: outside the plugin
// folder, which Antigravity replaces on a reinstall or update.
func antigravityKeyPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "orq", antigravityTracePluginName+".json"), nil
}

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
// plugin into the directory `agy plugin install` uses and writes the key and
// endpoint to antigravityKeyPath. A copy without the sidecar is the user's and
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
	if noKey {
		outcome.NoKeyHint = "no API key set, so it uses ORQ_API_KEY from the environment, which Antigravity started from a desktop launcher or IDE does not have; run `orq connect antigravity capture` with an API key to capture those sessions"
	}
	if exists {
		outcome.State = tracePluginAlready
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
	if noKey {
		return outcome
	}
	keyPath, err := antigravityKeyPath()
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	raw, err := json.MarshalIndent(map[string]string{"api_key": key, "endpoint": endpoint}, "", "  ")
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := auth.WriteSecretFile(keyPath, raw); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	return outcome
}

// removeAntigravityTracePlugin deletes the plugin directory connect made and
// its key file. A directory without the sidecar is left alone, and so is the
// key file then, since connect may not have written it.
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
	keyPath, err := antigravityKeyPath()
	if err != nil {
		return true, err
	}
	if err := os.Remove(keyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	_ = os.Remove(filepath.Dir(keyPath))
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
