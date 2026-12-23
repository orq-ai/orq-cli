package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

var (
	// piGitURL splits "scheme://[user@]host/path". A port does not match.
	piGitURL   = regexp.MustCompile(`^(?:https?|ssh)://(?:[^/@#?\\\s]*@)?([^/:@#?\\\s]+)/(.*)$`)
	piGitLabel = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	piGitName  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// piGitOtherHosts are the hosts, besides github.com, that pi reads with
	// rules of their own. Those rules put a ref with a slash into the package
	// name on some of them, so their sources are compared as written.
	piGitOtherHosts = []string{"gitlab.com", "bitbucket.org", "gist.github.com", "git.sr.ht"}
)

// piGitPlain reports whether every part between slashes is a plain name. pi
// resolves "." and ".." in a URL and keeps them elsewhere, and it reads other
// characters differently from one form to the next.
func piGitPlain(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if !piGitName.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// piGitHost reports whether pi keeps the host as written in every form: lower
// case, no port, no address in digits, no "www." and none of the hosts pi has
// rules of its own for.
func piGitHost(host string) bool {
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if !piGitLabel.MatchString(label) {
			return false
		}
	}
	last := labels[len(labels)-1]
	return last[0] >= 'a' && last[0] <= 'z' && labels[0] != "www" && !slices.Contains(piGitOtherHosts, host)
}

// piGitRepo is the name pi knows a git package by: host and path, without
// scheme, user, ".git" or ref, so the same repo at another ref is the same
// package. It answers only for a source spelled plainly, as a URL, as
// "git:git@host:owner/repo" or as "git:host/owner/repo", and there it gives
// what pi 1.8.0 gives. pi's own reading has a rule per host and per form, so
// for any other spelling this is false and the caller compares the source as
// written: a package taken for another one would be reported as wired and
// fail its remove, while one not recognised is only installed again.
func piGitRepo(source string) (string, bool) {
	rest, prefixed := strings.CutPrefix(strings.Trim(source, " \t\r\n"), "git:")
	rest = strings.Trim(rest, " \t\r\n")
	var host, path string
	switch {
	case strings.Contains(rest, "://"):
		parts := piGitURL.FindStringSubmatch(rest)
		if parts == nil {
			return "", false
		}
		host, path = parts[1], parts[2]
		if end := strings.IndexAny(path, "?#"); end >= 0 {
			path = path[:end]
		}
	case !prefixed:
		return "", false
	case strings.HasPrefix(rest, "git@"):
		host, path, _ = strings.Cut(strings.TrimPrefix(rest, "git@"), ":")
	default:
		host, path, _ = strings.Cut(rest, "/")
		if !strings.Contains(host, ".") && host != "localhost" {
			return "", false
		}
	}
	repo, ref, pinned := strings.Cut(path, "@")
	if pinned && !piGitPlain(ref) {
		return "", false
	}
	// pi takes one ".git" off everywhere and a second one on github.com only.
	repo = strings.TrimSuffix(repo, ".git")
	parts := strings.Count(repo, "/") + 1
	if !piGitHost(host) || !piGitPlain(repo) || parts < 2 || strings.HasSuffix(repo, ".git") {
		return "", false
	}
	// On github.com pi reads a third part as a view of the repo, "tree/main".
	if host == "github.com" && parts != 2 {
		return "", false
	}
	return host + "/" + repo, true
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
	// fail adds to an earlier failure. Connect goes on after a failed update,
	// and what fails next must not take its place.
	fail := func(message string) {
		if outcome.Error != "" {
			message = outcome.Error + "; " + message
		}
		outcome.Error = message
	}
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
			fail("could not update the extension to " + source + ": " + err.Error())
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
			fail(err.Error())
			return outcome
		}
	}
	if err := writeTraceKeyFile(piSessionSettingsPath(configPath), key, endpoint); err != nil {
		fail("could not store the extension's API key: " + err.Error())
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
