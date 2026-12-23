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
	"orq/cli/custom/gitlink"
	"orq/cli/custom/launch"
)

// claudePluginTimeout bounds one `claude plugin` call. An install clones the
// marketplace repository, so it gets far longer than launch's 10s probe.
const claudePluginTimeout = 3 * time.Minute

var errClaudeCLIMissing = errors.New("the claude CLI is not on PATH")

// runClaudePlugin runs `claude plugin <args...>` with stdin. Tests replace it,
// so no test reaches a real Claude config.
var runClaudePlugin = execClaudePlugin

func execClaudePlugin(stdin string, args ...string) (string, error) {
	bin, err := exec.LookPath("claude")
	if err != nil {
		return "", errClaudeCLIMissing
	}
	ctx, cancel := context.WithTimeout(context.Background(), claudePluginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"plugin"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		detail := firstLine(strings.TrimSpace(stderr.String()))
		if detail == "" {
			detail = firstLine(strings.TrimSpace(stdout.String()))
		}
		return stdout.String(), fmt.Errorf("claude plugin %s: %v: %s", args[0], err, detail)
	}
	return stdout.String(), nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

type claudePlugin struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
}

func listClaudePlugins() ([]claudePlugin, error) {
	out, err := runClaudePlugin("", "list", "--json")
	if err != nil {
		return nil, err
	}
	var plugins []claudePlugin
	if err := json.Unmarshal([]byte(out), &plugins); err != nil {
		return nil, fmt.Errorf("claude plugin list: %w", err)
	}
	return plugins, nil
}

func findTracePlugin(plugins []claudePlugin) (claudePlugin, bool) {
	for _, p := range plugins {
		if strings.HasPrefix(p.ID, launch.TracePluginName+"@") {
			return p, true
		}
	}
	return claudePlugin{}, false
}

func pluginsFromMarketplace(plugins []claudePlugin, marketplace string) bool {
	for _, p := range plugins {
		if strings.HasSuffix(p.ID, "@"+marketplace) {
			return true
		}
	}
	return false
}

func claudeMarketplaceKnown(name string) (bool, error) {
	out, err := runClaudePlugin("", "marketplace", "list", "--json")
	if err != nil {
		return false, err
	}
	var markets []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &markets); err != nil {
		return false, fmt.Errorf("claude plugin marketplace list: %w", err)
	}
	for _, m := range markets {
		if m.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// tracePluginOwnership records what connect installed, so disconnect removes
// only that: a plugin or marketplace the user added stays.
type tracePluginOwnership struct {
	Version     int  `json:"version"`
	Plugin      bool `json:"plugin"`
	Marketplace bool `json:"marketplace"`
	KeyFile     bool `json:"key_file,omitempty"`
}

func tracePluginOwnershipPath(settings string) string { return settings + ".orq-trace-plugin.json" }

func readTracePluginOwnership(settings string) (*tracePluginOwnership, error) {
	raw, err := os.ReadFile(tracePluginOwnershipPath(settings))
	if err != nil {
		return nil, err
	}
	var ownership tracePluginOwnership
	if err := json.Unmarshal(raw, &ownership); err != nil || ownership.Version != 1 {
		return nil, fmt.Errorf("%s: invalid orq-trace ownership file", tracePluginOwnershipPath(settings))
	}
	return &ownership, nil
}

func writeTracePluginOwnership(settings string, ownership *tracePluginOwnership) error {
	raw, err := json.MarshalIndent(ownership, "", "  ")
	if err != nil {
		return err
	}
	return auth.WriteSecretFile(tracePluginOwnershipPath(settings), raw)
}

const (
	tracePluginInstalled = "installed"
	tracePluginAlready   = "already_installed"
	tracePluginUsers     = "installed_by_you"
)

// tracePluginOutcome is the orq-trace leg of Claude's otel capability.
type tracePluginOutcome struct {
	State   string
	Version string
	Skipped string
	Error   string
	// NoKey means the plugin has no key of its own: connect ran on the login
	// token, which expires within the hour.
	NoKey bool
	// NoKeyHint replaces the default NoKey line in connect's output.
	NoKeyHint string
}

// connectClaudeTracePlugin installs the orq-trace plugin through Claude's
// plugin manager and hands it the key the native exporter uses. The plugin
// reads its destination from ORQ_OTLP_ENDPOINT, which the native settings
// write, because Claude Code strips OTEL_* from the env its hooks run with.
func connectClaudeTracePlugin(settings, key string, loginToken bool) tracePluginOutcome {
	plugins, err := listClaudePlugins()
	if errors.Is(err, errClaudeCLIMissing) {
		return tracePluginOutcome{Skipped: err.Error()}
	}
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	owned, err := readTracePluginOwnership(settings)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return tracePluginOutcome{Error: err.Error()}
	}
	if p, ok := findTracePlugin(plugins); ok {
		if owned == nil || !owned.Plugin {
			return tracePluginOutcome{State: tracePluginUsers, Version: p.Version}
		}
		if !p.Enabled {
			return tracePluginOutcome{Skipped: fmt.Sprintf("%s is installed but disabled; enable it with 'claude plugin enable %s'", launch.TracePluginName, p.ID)}
		}
		return configureTracePluginKey(tracePluginOutcome{State: tracePluginAlready, Version: p.Version}, p.ID, key, loginToken)
	}
	known, err := claudeMarketplaceKnown(launch.TraceMarketplace)
	if err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	if _, err := runClaudePlugin("", "install", launch.TracePluginName, "--marketplace", launch.TraceMarketplaceRepo, "--scope", "user", "--json"); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	ownership := &tracePluginOwnership{Version: 1, Plugin: true, Marketplace: !known || (owned != nil && owned.Marketplace)}
	if err := writeTracePluginOwnership(settings, ownership); err != nil {
		return tracePluginOutcome{Error: err.Error()}
	}
	outcome := tracePluginOutcome{State: tracePluginInstalled}
	if plugins, err := listClaudePlugins(); err == nil {
		if p, ok := findTracePlugin(plugins); ok {
			outcome.Version = p.Version
		}
	}
	return configureTracePluginKey(outcome, launch.TracePluginRef, key, loginToken)
}

// configureTracePluginKey stores the key as the plugin's sensitive ORQ_API_KEY
// option. The key goes on stdin, never into argv.
func configureTracePluginKey(outcome tracePluginOutcome, pluginID, key string, loginToken bool) tracePluginOutcome {
	if key == "" || loginToken {
		outcome.NoKey = true
		return outcome
	}
	values, err := json.Marshal(map[string]string{"ORQ_API_KEY": key})
	if err != nil {
		outcome.Error = err.Error()
		return outcome
	}
	if _, err := runClaudePlugin(string(values), "configure", pluginID, "--values-stdin"); err != nil {
		outcome.Error = "could not set the plugin's API key: " + strings.ReplaceAll(err.Error(), key, "<redacted>")
	}
	return outcome
}

// removeClaudeTracePlugin undoes connectClaudeTracePlugin: it uninstalls the
// plugin when connect installed it, and removes the marketplace when connect
// added it and no other plugin still comes from it.
func removeClaudeTracePlugin(settings string) (bool, error) {
	owned, err := readTracePluginOwnership(settings)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	removed := false
	if owned.Plugin {
		plugins, err := listClaudePlugins()
		if err != nil {
			return false, fmt.Errorf("%w; remove it with 'claude plugin uninstall %s'", err, launch.TracePluginRef)
		}
		if p, ok := findTracePlugin(plugins); ok {
			if _, err := runClaudePlugin("", "uninstall", p.ID, "--json"); err != nil {
				return false, err
			}
			removed = true
		}
		owned.Plugin = false
		if err := writeTracePluginOwnership(settings, owned); err != nil {
			return removed, err
		}
	}
	if owned.Marketplace {
		plugins, err := listClaudePlugins()
		if err != nil {
			return removed, err
		}
		if !pluginsFromMarketplace(plugins, launch.TraceMarketplace) {
			if _, err := runClaudePlugin("", "marketplace", "remove", launch.TraceMarketplace); err != nil {
				return removed, err
			}
			removed = true
		}
	}
	if err := os.Remove(tracePluginOwnershipPath(settings)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, err
	}
	return removed, nil
}

// claudeTracePluginWired reports a plugin connect installed and that is still there,
// for status and the disconnect preview. It asks Claude only when connect left
// an ownership record, so status stays fast for everyone else.
func claudeTracePluginWired(settings string) (wired bool, err error) {
	owned, err := readTracePluginOwnership(settings)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !owned.Plugin {
		return false, nil
	}
	plugins, err := listClaudePlugins()
	if err != nil {
		return false, err
	}
	p, ok := findTracePlugin(plugins)
	return ok && p.Enabled, nil
}

const gitLinkingHint = "link commits to coding threads: run 'orq threads git setup' in each repository"

// gitLinkingQuestion puts the worktree's name dimmed on its own line. The reset
// comes first because survey draws the message bold.
func gitLinkingQuestion(top string) string {
	return "Link commits in this worktree to coding threads?\n  " + paint(ansiReset+ansiDim, filepath.Base(top))
}

// offerGitLinking follows a captured session with commit linking. Connect and
// setup are not tied to a repository, so it offers the hooks only inside one,
// defaulting to yes; --yes accepts. Without a person to ask, or outside a
// repository, it names the command instead.
func offerGitLinking(rep *reporter, opts *setupOptions, otel []otelResult) {
	captured := false
	for _, o := range otel {
		if o.Plugin != "" && o.PluginError == "" && o.PluginSkipped == "" {
			captured = true
		}
	}
	if !captured {
		return
	}
	// --yes accepts the question; without a person to ask, only the hint.
	if opts.noInput || (!opts.yes && opts.confirmFn == nil && !hasInteractiveTTY()) {
		rep.info("%s", gitLinkingHint)
		return
	}
	top, err := gitlink.RepoRoot(context.Background(), "")
	if err != nil {
		rep.info("%s", gitLinkingHint)
		return
	}
	if !opts.yes && !opts.confirm(gitLinkingQuestion(top), true) {
		rep.info("%s", gitLinkingHint)
		return
	}
	binary, _ := os.Executable()
	report, err := gitlink.Install(context.Background(), top, binary, false)
	if err != nil {
		rep.warn("git hooks: %v", err)
		return
	}
	printGitHookReport(rep, report, false)
}

const gitUnlinkingHint = "commits here are still linked to coding threads: run 'orq threads git remove' to stop"

// offerGitUnlinking follows disconnect's capture removal with the git hooks of
// the repository it runs in. A full disconnect defaults to removing them and
// --yes accepts; naming agents defaults to keeping them, since another agent
// may still capture sessions here, and --yes then leaves them alone.
func offerGitUnlinking(rep *reporter, opts *setupOptions, all bool) {
	top, installed := gitlink.Installed(context.Background(), "")
	if !installed {
		return
	}
	switch {
	case opts.yes && all:
	case opts.yes, opts.noInput, opts.confirmFn == nil && !hasInteractiveTTY():
		rep.info("%s", gitUnlinkingHint)
		return
	case !opts.confirm(fmt.Sprintf("Remove the orq git hooks from %s?", tilde(top)), all):
		rep.info("%s", gitUnlinkingHint)
		return
	}
	report, err := gitlink.Uninstall(context.Background(), "", false)
	if err != nil {
		rep.warn("git hooks: %v", err)
		return
	}
	printGitHookReport(rep, report, true)
}

// tracePluginDetail is the one-line outcome for connect's output and setup's
// final screen.
func tracePluginDetail(o tracePluginOutcome) string {
	version := ""
	if o.Version != "" {
		version = " " + o.Version
	}
	detail := ""
	switch o.State {
	case tracePluginInstalled:
		detail = "installed" + version
	case tracePluginAlready:
		detail = "already installed" + version
	case tracePluginUsers:
		return "installed by you" + version + "; left as is"
	}
	if o.NoKey && detail != "" {
		hint := o.NoKeyHint
		if hint == "" {
			hint = "no API key set, so it uses ORQ_API_KEY from the environment"
		}
		detail += "; " + hint
	}
	return detail
}
