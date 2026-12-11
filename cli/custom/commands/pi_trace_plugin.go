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

// piSessionOwnership records the package connect installed, so disconnect
// removes only that: a package the user installed stays.
type piSessionOwnership struct {
	Version int    `json:"version"`
	Source  string `json:"source"`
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

// piSessionSettingsPath is the file the extension reads its endpoint from. It
// sits in pi's agent dir and not in the package, which pi owns and resets on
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
	if err := json.Unmarshal(raw, &owned); err != nil || owned.Version != 1 || owned.Source == "" {
		return nil, fmt.Errorf("%s: invalid orq ownership file", piSessionOwnershipPath(configPath))
	}
	return &owned, nil
}

func runPiPackage(args ...string) error {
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
// package manager, so pi loads and updates it in every session, and writes the
// endpoint the extension sends to. The extension reads ORQ_API_KEY from the
// environment: no key is stored.
func connectPiSessionPlugin(configPath, _, endpoint string, _ bool) tracePluginOutcome {
	owned, err := readPiSessionOwnership(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	outcome := tracePluginOutcome{State: tracePluginAlready}
	if owned == nil {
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
			raw, err := json.MarshalIndent(&piSessionOwnership{Version: 1, Source: source}, "", "  ")
			if err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			if err := auth.WriteSecretFile(piSessionOwnershipPath(configPath), raw); err != nil {
				return tracePluginOutcome{Error: err.Error()}
			}
			outcome.State = tracePluginInstalled
		}
	}
	settings, err := json.MarshalIndent(map[string]string{"endpoint": endpoint}, "", "  ")
	if err != nil {
		outcome.Error = err.Error()
		return outcome
	}
	path := piSessionSettingsPath(configPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		outcome.Error = err.Error()
		return outcome
	}
	if err := os.WriteFile(path, settings, 0o600); err != nil {
		outcome.Error = err.Error()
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
	if err := runPiPackage("remove", owned.Source); err != nil {
		return false, err
	}
	settings := piSessionSettingsPath(configPath)
	if err := os.Remove(settings); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	_ = os.Remove(filepath.Dir(settings))
	if err := os.Remove(piSessionOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, err
	}
	return true, nil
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
