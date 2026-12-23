package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
// repo, whose root package.json lists it under pi.extensions, at the release
// the embedded copy was vendored from. A folder is
// named by its absolute path, so the install, the record and a later remove
// mean the same place whatever directory orq runs from.
func piSessionSource() string {
	source := strings.TrimSpace(os.Getenv(piSessionSourceEnv))
	if source == "" {
		source = "git:github.com/" + launch.TraceMarketplaceRepo
		if ref := launch.PiSessionPluginRef(); ref != "" {
			source += "@" + ref
		}
		return source
	}
	if info, err := os.Stat(source); err == nil && info.IsDir() {
		if abs, err := filepath.Abs(source); err == nil {
			return abs
		}
	}
	return source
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

// piPackages lists the package sources in pi's settings.json, next to
// models.json.
func piPackages(configPath string) ([]string, error) {
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var settings struct {
		Packages []json.RawMessage `json:"packages"`
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil, err
	}
	var sources []string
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
		sources = append(sources, source)
	}
	return sources, nil
}

// piPackageConfigured reports whether pi lists a package from the plugins
// repo, whoever installed it.
func piPackageConfigured(configPath string) (bool, error) {
	sources, err := piPackages(configPath)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(sources, func(source string) bool {
		return strings.Contains(source, launch.TraceMarketplaceRepo)
	}), nil
}

// piGitRepo is the host and path of a git package source, without scheme,
// user, ".git" or ref. pi identifies a git package by these alone, so the same
// repo at another ref is the same package to it. False for any other source.
func piGitRepo(source string) (string, bool) {
	repo, git := strings.CutPrefix(strings.TrimSpace(source), "git:")
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://"} {
		if rest, ok := strings.CutPrefix(repo, scheme); ok {
			repo, git = rest, true
		}
	}
	if !git {
		return "", false
	}
	// User info ends at the last @ before the path: "git@", "deploy@" or
	// "user:token@". Only after it is gone does an @ start the ref.
	host := repo
	if slash := strings.Index(repo, "/"); slash >= 0 {
		host = repo[:slash]
	}
	if at := strings.LastIndex(host, "@"); at >= 0 {
		repo = repo[at+1:]
	}
	if at := strings.IndexAny(repo, "@#"); at >= 0 {
		repo = repo[:at]
	}
	if colon := strings.Index(repo, ":"); colon >= 0 && !strings.Contains(repo[:colon], "/") {
		repo = repo[:colon] + "/" + repo[colon+1:]
	}
	return strings.TrimSuffix(strings.TrimSuffix(repo, "/"), ".git"), true
}

// piListedSource returns the entry in pi's settings for the package connect
// installed, and whether there is one. The record alone does not say so: a
// 'pi remove' run by hand leaves it behind. pi stores a git or npm source as
// it was given and a folder as a path relative to its agent dir, and it takes
// a git source at any ref for the same package, so the ref is not compared.
func piListedSource(configPath, source string) (string, bool, error) {
	sources, err := piPackages(configPath)
	if err != nil {
		return "", false, err
	}
	agentDir := filepath.Dir(configPath)
	repo, git := piGitRepo(source)
	for _, entry := range sources {
		if entry == source {
			return entry, true, nil
		}
		if git {
			if listed, ok := piGitRepo(entry); ok && listed == repo {
				return entry, true, nil
			}
			continue
		}
		if !filepath.IsAbs(source) {
			continue
		}
		resolved := entry
		if !filepath.IsAbs(resolved) {
			resolved = filepath.Join(agentDir, resolved)
		}
		if filepath.Clean(resolved) == filepath.Clean(source) {
			return entry, true, nil
		}
	}
	return "", false, nil
}

// piPackageListed reports whether pi still lists the package connect
// installed.
func piPackageListed(configPath, source string) (bool, error) {
	_, listed, err := piListedSource(configPath, source)
	return listed, err
}

// connectPiSessionPlugin installs the orq-trace-pi extension through pi's own
// package manager, so pi loads and updates it in every session, and gives it
// the key and the endpoint in its own file under pi's agent dir. The key never
// goes on argv. A pi too old for the extension is skipped before anything is
// installed or written. A package connect installed is installed again when
// pi no longer lists it, or lists it at another release than this CLI's.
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
	install, upgrade := false, false
	if owned != nil && owned.Source != "" {
		entry, listed, err := piListedSource(configPath, owned.Source)
		if err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
		install = !listed
		if wanted, git := piGitRepo(piSessionSource()); listed && git {
			if at, ok := piGitRepo(entry); ok && at == wanted && entry != piSessionSource() {
				install, upgrade = true, true
			}
		}
	} else {
		configured, err := piPackageConfigured(configPath)
		if err != nil {
			return tracePluginOutcome{Error: err.Error()}
		}
		if configured {
			outcome.State = tracePluginUsers
		} else {
			install = true
		}
	}
	if install {
		source := piSessionSource()
		err := runPiPackage("install", source)
		switch {
		case err != nil && upgrade:
			// The older release is still installed and still captures, so
			// the key is stored all the same and the failure is reported.
			outcome.Error = "could not update the extension to " + source + ": " + err.Error()
		case errors.Is(err, errPiCLIMissing):
			return tracePluginOutcome{Skipped: err.Error()}
		case err != nil:
			return tracePluginOutcome{Error: err.Error()}
		default:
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
// it and pi still lists it. pi fails a remove for a package it does not list,
// which would keep the sidecar and fail every later disconnect the same way.
// A missing sidecar removes nothing, and the sidecar is deleted last.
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
		listed, err := piPackageListed(configPath, owned.Source)
		if err != nil {
			return removed, err
		}
		if listed {
			if err := runPiPackage("remove", owned.Source); err != nil {
				return removed, err
			}
			removed = true
		}
	}
	if err := os.Remove(piSessionOwnershipPath(configPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

var errPiCaptureWithoutPackage = errors.New("capture is set up but pi no longer lists the " + piSessionPluginName + " package")

// piSessionPluginWired reports capture connect set up and that pi can still
// load: the sidecar, and behind it the package in pi's settings, connect's own
// or the user's. A sidecar with no package is an error, so status warns while
// disconnect can still reach the key file.
func piSessionPluginWired(configPath string) (bool, error) {
	owned, err := readPiSessionOwnership(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	listed := false
	if owned.Source != "" {
		listed, err = piPackageListed(configPath, owned.Source)
	} else {
		listed, err = piPackageConfigured(configPath)
	}
	if err != nil {
		return false, err
	}
	if !listed {
		return false, errPiCaptureWithoutPackage
	}
	return true, nil
}
