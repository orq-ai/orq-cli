package commands

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"orq/cli/custom/auth"
	"orq/cli/custom/gitlink"
	"orq/cli/custom/launch"
)

// No test may reach the developer's real Claude config: every connect path
// sees a machine without the claude CLI unless a test installs a fake.
func init() {
	runClaudePlugin = func(string, ...string) (string, error) { return "", errClaudeCLIMissing }
}

type fakeClaudePlugins struct {
	plugins      []claudePlugin
	marketplaces []string
	calls        [][]string
	stdin        []string
	failOn       string
}

func (f *fakeClaudePlugins) run(stdin string, args ...string) (string, error) {
	f.calls = append(f.calls, args)
	if stdin != "" {
		f.stdin = append(f.stdin, stdin)
	}
	if f.failOn != "" && args[0] == f.failOn {
		return "", errors.New("claude plugin " + args[0] + ": exit status 1: network unreachable")
	}
	switch {
	case args[0] == "list":
		raw, _ := json.Marshal(f.plugins)
		return string(raw), nil
	case args[0] == "marketplace" && args[1] == "list":
		markets := []map[string]string{}
		for _, m := range f.marketplaces {
			markets = append(markets, map[string]string{"name": m})
		}
		raw, _ := json.Marshal(markets)
		return string(raw), nil
	case args[0] == "install":
		f.plugins = append(f.plugins, claudePlugin{ID: launch.TracePluginRef, Version: "0.7.0", Enabled: true})
		if !slices.Contains(f.marketplaces, launch.TraceMarketplace) {
			f.marketplaces = append(f.marketplaces, launch.TraceMarketplace)
		}
	case args[0] == "uninstall":
		f.plugins = slices.DeleteFunc(f.plugins, func(p claudePlugin) bool { return p.ID == args[1] })
	case args[0] == "marketplace" && args[1] == "remove":
		f.marketplaces = slices.DeleteFunc(f.marketplaces, func(m string) bool { return m == args[2] })
	}
	return "{}", nil
}

func (f *fakeClaudePlugins) ran(verb ...string) bool {
	for _, call := range f.calls {
		if len(call) >= len(verb) && slices.Equal(call[:len(verb)], verb) {
			return true
		}
	}
	return false
}

func useFakeClaudePlugins(t *testing.T, f *fakeClaudePlugins) {
	t.Helper()
	previous := runClaudePlugin
	runClaudePlugin = f.run
	t.Cleanup(func() { runClaudePlugin = previous })
}

func connectClaudeOtel(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	var err error
	capture := captureOutput
	if slices.Contains(extra, "--status") {
		capture = captureStatus
	}
	out := capture(t, func() {
		c := NewConnectCommand()
		c.SetArgs(append([]string{"claude", "otel"}, extra...))
		err = c.Execute()
	})
	return out, err
}

func disconnectClaudeOtel(t *testing.T) string {
	t.Helper()
	return captureOutput(t, func() {
		d := NewDisconnectCommand()
		d.SetArgs([]string{"claude", "otel", "--yes"})
		if err := d.Execute(); err != nil {
			t.Fatalf("disconnect: %v", err)
		}
	})
}

func TestConnectOtelInstallsTracePluginWithItsKey(t *testing.T) {
	settings := otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)

	out, err := connectClaudeOtel(t)
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}
	if !fake.ran("install", launch.TracePluginName, "--marketplace", launch.TraceMarketplaceRepo, "--scope", "user") {
		t.Fatalf("plugin not installed from the orq marketplace: %v", fake.calls)
	}
	if !fake.ran("configure", launch.TracePluginRef, "--values-stdin") || len(fake.stdin) != 1 || !strings.Contains(fake.stdin[0], `"ORQ_API_KEY":"sk-live"`) {
		t.Fatalf("plugin key not set through stdin: calls=%v stdin=%v", fake.calls, fake.stdin)
	}
	for _, call := range fake.calls {
		if slices.Contains(call, "sk-live") {
			t.Fatalf("the key reached argv: %v", call)
		}
	}
	if strings.Contains(out, "sk-live") {
		t.Fatalf("the key reached the output:\n%s", out)
	}
	owned, err := readTracePluginOwnership(settings)
	if err != nil || !owned.Plugin || !owned.Marketplace {
		t.Fatalf("ownership not recorded: %+v, %v", owned, err)
	}
	_, env := claudeSettings(t, settings)
	if want := launch.OTLPEndpoint(auth.Server()); env["ORQ_OTLP_ENDPOINT"] != want {
		t.Errorf("ORQ_OTLP_ENDPOINT = %v, want %s: the plugin's hooks never see OTEL_*", env["ORQ_OTLP_ENDPOINT"], want)
	}
	if !strings.Contains(out, "orq-trace plugin installed 0.7.0") {
		t.Errorf("connect did not report the plugin:\n%s", out)
	}
}

func TestConnectOtelLeavesAUserInstalledTracePlugin(t *testing.T) {
	settings := otelMachine(t)
	fake := &fakeClaudePlugins{plugins: []claudePlugin{{ID: launch.TracePluginRef, Version: "0.6.1", Enabled: true}}}
	useFakeClaudePlugins(t, fake)

	out, err := connectClaudeOtel(t)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if fake.ran("install") || fake.ran("configure") {
		t.Fatalf("connect changed a plugin it did not install: %v", fake.calls)
	}
	if _, err := os.Stat(tracePluginOwnershipPath(settings)); !os.IsNotExist(err) {
		t.Fatalf("connect claimed a plugin the user installed: %v", err)
	}
	if !strings.Contains(out, "installed by you 0.6.1; left as is") {
		t.Errorf("connect did not say the plugin is the user's:\n%s", out)
	}
}

func TestConnectOtelWithoutClaudeCLIKeepsNativeSettings(t *testing.T) {
	settings := otelMachine(t)
	out, err := connectClaudeOtel(t)
	if err != nil {
		t.Fatalf("a missing claude CLI failed connect: %v", err)
	}
	_, env := claudeSettings(t, settings)
	if env["OTEL_TRACES_EXPORTER"] != "none" || env["CLAUDE_CODE_ENABLE_TELEMETRY"] != "1" {
		t.Fatalf("native settings not written: %#v", env)
	}
	if !strings.Contains(out, "orq-trace plugin skipped: "+errClaudeCLIMissing.Error()) {
		t.Errorf("connect did not say the plugin was skipped:\n%s", out)
	}
}

func TestConnectOtelFailsWhenThePluginInstallFails(t *testing.T) {
	settings := otelMachine(t)
	fake := &fakeClaudePlugins{failOn: "install"}
	useFakeClaudePlugins(t, fake)

	out, err := connectClaudeOtel(t)
	if err == nil {
		t.Fatalf("a failed plugin install passed:\n%s", out)
	}
	if _, statErr := os.Stat(tracePluginOwnershipPath(settings)); !os.IsNotExist(statErr) {
		t.Fatalf("ownership recorded for a plugin that was not installed: %v", statErr)
	}
}

func TestDisconnectOtelRemovesTheTracePluginAndMarketplaceOrqAdded(t *testing.T) {
	settings := otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)
	if out, err := connectClaudeOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	out := disconnectClaudeOtel(t)
	if !fake.ran("uninstall", launch.TracePluginRef) || !fake.ran("marketplace", "remove", launch.TraceMarketplace) {
		t.Fatalf("disconnect left what connect installed: %v", fake.calls)
	}
	if _, err := os.Stat(tracePluginOwnershipPath(settings)); !os.IsNotExist(err) {
		t.Fatalf("ownership record outlived the plugin: %v", err)
	}
	if !strings.Contains(out, "orq removed the orq-trace plugin from claude") {
		t.Errorf("disconnect did not report the plugin removal:\n%s", out)
	}
}

func TestDisconnectOtelKeepsWhatTheUserHad(t *testing.T) {
	otelMachine(t)
	// The marketplace was already there with the skills plugin: connect
	// installs orq-trace from it but does not own it.
	fake := &fakeClaudePlugins{
		plugins:      []claudePlugin{{ID: "orq@" + launch.TraceMarketplace, Version: "5.3.0", Enabled: true}},
		marketplaces: []string{launch.TraceMarketplace},
	}
	useFakeClaudePlugins(t, fake)
	if out, err := connectClaudeOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	disconnectClaudeOtel(t)
	if !fake.ran("uninstall", launch.TracePluginRef) {
		t.Fatalf("the plugin connect installed was left: %v", fake.calls)
	}
	if fake.ran("marketplace", "remove") || !slices.Contains(fake.marketplaces, launch.TraceMarketplace) {
		t.Fatalf("disconnect removed a marketplace the user had: %v", fake.calls)
	}
}

func TestDisconnectOtelLeavesAUserInstalledTracePlugin(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{plugins: []claudePlugin{{ID: launch.TracePluginRef, Version: "0.7.0", Enabled: true}}}
	useFakeClaudePlugins(t, fake)
	if out, err := connectClaudeOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	disconnectClaudeOtel(t)
	if fake.ran("uninstall") || fake.ran("marketplace", "remove") {
		t.Fatalf("disconnect removed a plugin the user installed: %v", fake.calls)
	}
}

func TestConnectOtelDryRunNamesThePluginInstall(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)

	out, err := connectClaudeOtel(t, "--dry-run")
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("a dry run ran claude: %v", fake.calls)
	}
	if !strings.Contains(out, "claude plugin install orq-trace --marketplace "+launch.TraceMarketplaceRepo) || strings.Contains(out, "sk-live") {
		t.Errorf("dry run did not name the plugin install, or leaked the key:\n%s", out)
	}
}

func TestStatusOtelListsTheTracePluginOrqInstalled(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)
	if out, err := connectClaudeOtel(t); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	out, err := connectClaudeOtel(t, "--status")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(out, launch.TracePluginRef) {
		t.Errorf("status omitted the plugin connect installed:\n%s", out)
	}
}

func TestSetupShowsTheTracePluginAndOffersGitLinking(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	t.Chdir(repo)
	var asked []string
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true, confirmFn: func(message string, def bool) bool {
		asked = append(asked, message)
		return true
	}}
	var progress strings.Builder
	results := connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"claude"}, nil)
	if len(results) != 1 || !strings.Contains(results[0].OtelPlugin, "installed 0.7.0") || results[0].OtelPluginError != "" {
		t.Fatalf("setup omitted the plugin: %+v", results)
	}
	// finalScreen owns the per-wire report: neither a progress line nor a ✓
	// row belongs beneath it.
	if strings.Contains(progress.String(), "plugin") {
		t.Errorf("setup final-screen run printed a per-wire plugin line:\n%s", progress.String())
	}
	var screen strings.Builder
	printFinalScreen(&reporter{w: &screen}, results, nil, true, opts)
	if !strings.Contains(screen.String(), launch.TracePluginName) {
		t.Errorf("final screen omitted the plugin:\n%s", screen.String())
	}
	if len(asked) != 1 || asked[0] != "Link commits in this worktree to coding threads?\n  "+filepath.Base(repo) {
		t.Fatalf("setup did not offer git linking: %v", asked)
	}
	hook, err := os.ReadFile(filepath.Join(repo, ".git", "hooks", "post-commit"))
	if err != nil || !strings.Contains(string(hook), "orq") {
		t.Fatalf("accepting the offer installed no hook: %v\n%s", err, hook)
	}
}

func TestSetupYesLinksCommitsWithoutAsking(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)
	repo := gitRepo(t)
	t.Chdir(repo)
	asked := false
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true, yes: true, confirmFn: func(string, bool) bool {
		asked = true
		return true
	}}
	var progress strings.Builder
	connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"claude"}, nil)
	if asked {
		t.Fatal("setup --yes asked about git hooks")
	}
	if hook, err := os.ReadFile(filepath.Join(repo, ".git", "hooks", "post-commit")); err != nil || !strings.Contains(string(hook), "hook post-commit") {
		t.Fatalf("setup --yes installed no hook: %v\n%s", err, progress.String())
	}
}

func TestSetupNoInputNamesGitLinkingWithoutAsking(t *testing.T) {
	otelMachine(t)
	fake := &fakeClaudePlugins{}
	useFakeClaudePlugins(t, fake)
	t.Chdir(gitRepo(t))
	opts := &setupOptions{caps: []string{capCapture}, finalScreen: true, noInput: true, confirmFn: func(string, bool) bool {
		t.Fatal("setup --no-input asked about git hooks")
		return false
	}}
	var progress strings.Builder
	connectSetupCapabilities(&reporter{w: &progress}, opts, []string{"claude"}, nil)
	if !strings.Contains(progress.String(), gitLinkingHint) {
		t.Errorf("setup --no-input did not name 'orq threads git setup':\n%s", progress.String())
	}
}

func TestDisconnectOffersToRemoveTheGitHooks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		all     bool
		yes     bool
		removed bool
	}{
		{"full disconnect defaults to removing", true, false, true},
		{"named agents default to keeping", false, false, false},
		{"full disconnect --yes removes", true, true, true},
		{"named agents --yes keep", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gitRepo(t)
			t.Chdir(repo)
			if _, err := gitlink.Install(context.Background(), "", "", false); err != nil {
				t.Fatal(err)
			}
			var asked []bool
			opts := &setupOptions{yes: tc.yes, confirmFn: func(_ string, def bool) bool {
				asked = append(asked, def)
				return def
			}}
			var out strings.Builder
			offerGitUnlinking(&reporter{w: &out}, opts, tc.all)
			_, err := os.Stat(filepath.Join(repo, ".git", "hooks", "post-commit"))
			if removed := errors.Is(err, os.ErrNotExist); removed != tc.removed {
				t.Fatalf("removed=%v, want %v (asked %v)\n%s", removed, tc.removed, asked, out.String())
			}
			if tc.yes && len(asked) != 0 {
				t.Fatalf("--yes asked: %v", asked)
			}
			if !tc.removed && !strings.Contains(out.String(), "orq threads git remove") {
				t.Errorf("kept hooks without naming 'orq threads git remove':\n%s", out.String())
			}
		})
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return repo
}
