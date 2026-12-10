package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"
)

const (
	piSessionPluginName     = "orq-trace-pi"
	piSessionSettingsFile   = "orq-settings.json"
	piSessionExtensionsDir  = "extensions"
	piSessionOwnershipLabel = ".orq-session-plugin.json"
)

// piSessionOwnership records the extension directory connect created, so
// disconnect removes only that: a directory the user made stays.
type piSessionOwnership struct {
	Version   int    `json:"version"`
	PluginDir string `json:"plugin_dir"`
}

func piSessionOwnershipPath(configPath string) string {
	return configPath + piSessionOwnershipLabel
}

// piSessionPluginDir is where pi auto-loads the extension from: a directory
// under extensions/ in its agent dir, next to models.json.
func piSessionPluginDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), piSessionExtensionsDir, piSessionPluginName)
}

func readPiSessionOwnership(configPath string) (*piSessionOwnership, error) {
	raw, err := os.ReadFile(piSessionOwnershipPath(configPath))
	if err != nil {
		return nil, err
	}
	var owned piSessionOwnership
	if err := json.Unmarshal(raw, &owned); err != nil || owned.Version != 1 {
		return nil, fmt.Errorf("%s: invalid orq ownership file", piSessionOwnershipPath(configPath))
	}
	return &owned, nil
}

func ownedPiSessionPluginDir(configPath string, owned *piSessionOwnership) string {
	if owned.PluginDir != "" {
		return owned.PluginDir
	}
	return piSessionPluginDir(configPath)
}

// connectPiSessionPlugin copies the embedded orq-trace-pi extension into pi's
// agent dir, where pi loads it in every session, so sessions run outside
// `orq launch pi` are captured. The extension reads ORQ_API_KEY from the
// environment: no key is stored. The endpoint goes in a settings file inside
// the extension directory, because pi passes extensions no options.
func connectPiSessionPlugin(configPath, _, endpoint string, _ bool) tracePluginOutcome {
	owned, err := readPiSessionOwnership(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	dir := piSessionPluginDir(configPath)
	outcome := tracePluginOutcome{State: tracePluginAlready}
	if owned == nil {
		if _, err := os.Stat(dir); err == nil {
			return tracePluginOutcome{State: tracePluginUsers}
		}
		outcome.State = tracePluginInstalled
	}
	if err := os.RemoveAll(dir); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.CopyFS(dir, launch.PiSessionPlugin()); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	settings, err := json.MarshalIndent(map[string]string{"endpoint": endpoint}, "", "  ")
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := os.WriteFile(filepath.Join(dir, piSessionSettingsFile), settings, 0o600); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	raw, err := json.MarshalIndent(&piSessionOwnership{Version: 1, PluginDir: dir}, "", "  ")
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if err := auth.WriteSecretFile(piSessionOwnershipPath(configPath), raw); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	return outcome
}

// removePiSessionPlugin undoes connectPiSessionPlugin. A missing sidecar
// removes nothing, and the sidecar is deleted last.
func removePiSessionPlugin(configPath string) (bool, error) {
	owned, err := readPiSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	removed := false
	dir := ownedPiSessionPluginDir(configPath, owned)
	if filepath.Base(dir) == piSessionPluginName {
		if _, err := os.Stat(dir); err == nil {
			if err := os.RemoveAll(dir); err != nil {
				return false, err
			}
			removed = true
			_ = os.Remove(filepath.Dir(dir))
		}
	}
	if err := os.Remove(piSessionOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

// piSessionPluginWired reports an extension connect installed that is still
// on disk. A sidecar without it is an error, so status warns while disconnect
// can still clear the sidecar.
func piSessionPluginWired(configPath string) (bool, error) {
	owned, err := readPiSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dir := ownedPiSessionPluginDir(configPath, owned)
	if _, err := os.Stat(filepath.Join(dir, "index.js")); err != nil {
		return false, fmt.Errorf("%s has no index.js", dir)
	}
	return true, nil
}
