package commands

import (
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

const (
	piSessionPluginName     = "orq-trace-pi"
	piSessionOwnershipLabel = ".orq-session-plugin.json"
	// piSessionSourceEnv replaces the package source, to install the extension
	// from a local checkout or a fork.
	piSessionSourceEnv = "ORQ_PI_TRACE_PLUGIN_SOURCE"
)

var errPiCLIMissing = errors.New("the pi binary is not on PATH")

// piSessionOwnership records what connect added, so disconnect removes only
// that. An empty Source means the user installed the package, which stays; the
// record then stands for the key file alone.
type piSessionOwnership struct {
	Version int    `json:"version"`
	Source  string `json:"source,omitempty"`
}

// piSessionSource is the pi package that carries the extension: the plugins
// repo, whose root package.json lists it under pi.extensions.
func piSessionSource() string {
	if source := strings.TrimSpace(os.Getenv(piSessionSourceEnv)); source != "" {
		return source
	}
	return "git:github.com/" + launch.TraceMarketplaceRepo
}

func piSessionOwnershipPath(configPath string) string {
	return configPath + piSessionOwnershipLabel
}

// piSessionSettingsPath is the file the extension reads its key and endpoint
// from. It sits in pi's agent dir and not in the package, which pi owns and resets on
// update.
func piSessionSettingsPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "orq", piSessionPluginName+".json")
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

func writePiSessionOwnership(configPath string, owned *piSessionOwnership) error {
	raw, err := json.MarshalIndent(owned, "", "  ")
	if err != nil {
		return err
	}
	return auth.WriteSecretFile(piSessionOwnershipPath(configPath), raw)
}

// probePiVersion runs `pi --version`. Tests replace it, so no test depends on
// an installed pi.
var probePiVersion = func() (string, error) { return execBinaryVersion("pi") }

// runPiPackage runs pi's package manager. Tests replace it, so no test
// reaches a real pi.
var runPiPackage = execPiPackage

func execPiPackage(args ...string) error {
	bin, err := exec.LookPath("pi")
	if err != nil {
		return errPiCLIMissing
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("pi %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// piPackageConfigured reports whether pi's settings.json, next to models.json,
// lists a package from the plugins repo.
func piPackageConfigured(configPath string) (bool, error) {
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var settings struct {
		Packages []json.RawMessage `json:"packages"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return false, err
	}
	for _, entry := range settings.Packages {
		var source string
		if json.Unmarshal(entry, &source) != nil {
			var object struct {
				Source string `json:"source"`
			}
			if json.Unmarshal(entry, &object) != nil {
				continue
			}
			source = object.Source
		}
		if strings.Contains(source, launch.TraceMarketplaceRepo) {
			return true, nil
		}
	}
	return false, nil
}

// connectPiSessionPlugin installs the orq-trace-pi extension through pi's own
// package manager, so pi loads and updates it in every session, and gives it
// the key and the endpoint in its own file under pi's agent dir. The key never
// goes on argv. A pi too old for the extension is skipped before anything is
// installed or written.
func connectPiSessionPlugin(configPath, key, endpoint string, loginToken bool) tracePluginOutcome {
	if output, err := probePiVersion(); err == nil {
		if version, tooOld := launch.PiSessionTooOld(output); tooOld {
			return tracePluginOutcome{Skipped: launch.PiSessionTooOldWarning(version)}
		}
	}
	owned, err := readPiSessionOwnership(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	outcome := tracePluginOutcome{State: tracePluginAlready}
	if owned == nil || owned.Source == "" {
		configured, err := piPackageConfigured(configPath)
		if err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
		if configured {
			outcome.State = tracePluginUsers
		} else {
			source := piSessionSource()
			err := runPiPackage("install", source)
			if errors.Is(err, errPiCLIMissing) {
				return tracePluginOutcome{Skipped: err.Error()}
			}
			if err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			owned = &piSessionOwnership{Version: 1, Source: source}
			if err := writePiSessionOwnership(configPath, owned); err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			outcome.State = tracePluginInstalled
		}
	}
	if key == "" || loginToken {
		outcome.NoKey = true
		return outcome
	}
	// The record goes first, so a key file never exists without the record
	// disconnect needs to find it.
	if owned == nil {
		if err := writePiSessionOwnership(configPath, &piSessionOwnership{Version: 1}); err != nil {
			outcome.Error = err.Error()
			return outcome
		}
	}
	if err := writeTraceKeyFile(piSessionSettingsPath(configPath), key, endpoint); err != nil {
		outcome.Error = "could not store the extension's API key: " + err.Error()
	}
	return outcome
}

// removePiSessionPlugin undoes connectPiSessionPlugin: the key file first, so
// a failing pi never leaves it behind, then the package when connect installed
// it. A missing sidecar removes nothing, and the sidecar is deleted last.
func removePiSessionPlugin(configPath string) (bool, error) {
	owned, err := readPiSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	removed := false
	settings := piSessionSettingsPath(configPath)
	switch err := os.Remove(settings); {
	case err == nil:
		removed = true
		_ = os.Remove(filepath.Dir(settings))
	case !errors.Is(err, os.ErrNotExist):
		return false, err
	}
	if owned.Source != "" {
		if err := runPiPackage("remove", owned.Source); err != nil {
			return removed, err
		}
		removed = true
	}
	if err := os.Remove(piSessionOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

// piSessionPluginWired reports a package connect installed. A sidecar is the
// record: pi rewrites a local source to a relative path in its settings, so
// the settings entry cannot be matched back to it.
func piSessionPluginWired(configPath string) (bool, error) {
	_, err := readPiSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
