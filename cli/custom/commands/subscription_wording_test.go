package commands

import (
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"orq/cli/custom/auth"
	"orq/cli/custom/launch"

	"github.com/mattn/go-colorable"
)

// The --subscription help must name exactly the agents the registry gives a
// subscription writer, so a third capable agent cannot leave the copy lying.
func TestSubscriptionFlagHelpNamesEverySubscriptionCapableAgent(t *testing.T) {
	help := subscriptionFlagHelp()
	if !strings.Contains(help, "Other agents bill to the orq workspace") {
		t.Errorf("flag help never says what happens to other agents: %q", help)
	}
	for _, id := range subscriptionCapableIDs() {
		if !strings.Contains(help, id) {
			t.Errorf("flag help omits subscription-capable agent %q: %q", id, help)
		}
	}
	for _, spec := range agentRegistry() {
		if spec.writeSubscriptionProvider == nil {
			continue
		}
		label := spec.subscriptionLabel()
		if spec.subscriptionName == "" || spec.subscriptionServes == "" || !strings.Contains(label, spec.subscriptionServes) {
			t.Errorf("%s: incomplete subscription label %q", spec.ID, label)
		}
	}
	if got := strings.Join(subscriptionCapableIDs(), ","); got != "claude,codex" {
		t.Errorf("subscriptionCapableIDs = %q, want registry order claude,codex", got)
	}
	for _, cmd := range []struct {
		name string
		flag string
	}{
		{"setup", NewSetupCommand().Flags().Lookup("subscription").Usage},
		{"connect", NewConnectCommand().Flags().Lookup("subscription").Usage},
	} {
		if cmd.flag != help {
			t.Errorf("%s --subscription help drifted:\n got %q\nwant %q", cmd.name, cmd.flag, help)
		}
	}
}

func TestConnectLongHelpStatesTheSubscriptionScope(t *testing.T) {
	connect := NewConnectCommand().Long
	for _, want := range []string{
		"Only agents with a supported subscription (" + subscriptionAgentList() + ")",
		"every other agent bills to the orq workspace",
	} {
		if !strings.Contains(connect, want) {
			t.Errorf("connect help omits %q:\n%s", want, connect)
		}
	}
	// disconnect has no --subscription, so it must not promise one.
	if strings.Contains(NewDisconnectCommand().Long, "--subscription") {
		t.Errorf("disconnect help mentions --subscription:\n%s", NewDisconnectCommand().Long)
	}
}

func TestLaunchHelpDerivesSubscriptionAgentsFromTheRegistry(t *testing.T) {
	long := NewLaunchCommand().Long
	want := proseAgentList(subscriptionAuthAgents())
	if want == "no agent" {
		t.Fatal("no launch agent accepts --subscription")
	}
	for _, wantPart := range []string{"Only " + want + " accept", "Every other agent bills", "routed model calls to the orq workspace"} {
		if !strings.Contains(long, wantPart) {
			t.Errorf("launch help omits %q:\n%s", wantPart, long)
		}
	}
}

func TestBillingPickerNamesSubscriptionAgentsAndWhereOthersBill(t *testing.T) {
	var options []string
	opts := &setupOptions{
		agentsChosen: true,
		pickCapsFn: func(_ string, _, defaults []string) ([]string, error) {
			return []string{capabilityLabels()[capGateway], capabilityLabels()[capMCP]}, nil
		},
		confirmFn: func(string, bool) bool { return true },
		chooseFn: func(_ string, got []string) int {
			options = got
			return 0
		},
	}
	if _, err := promptConnectCapabilities(newReporter(true), opts, []string{"claude", "codex"}); err != nil {
		t.Fatal(err)
	}
	if len(options) != 2 {
		t.Fatalf("billing picker offered %v, want two options", options)
	}
	if !strings.Contains(options[0], "orq workspace") {
		t.Errorf("workspace option lost its label: %q", options[0])
	}
	// Two subscription-capable agents: no non-subscription agent bills to the
	// workspace in this run, so the option does not claim one does.
	if strings.Contains(options[0], "without a supported subscription") {
		t.Errorf("workspace option claims non-subscription agents in a claude+codex run: %q", options[0])
	}
	for _, want := range []string{"Claude: anthropic/ models", "ChatGPT: openai/ models", "orq routes and traces, the subscription pays"} {
		if !strings.Contains(options[1], want) {
			t.Errorf("subscription option omits %q: %q", want, options[1])
		}
	}

	// With a non-subscription agent alongside, the workspace option says those
	// agents bill there.
	var mixed []string
	opts = &setupOptions{
		agentsChosen: true,
		pickCapsFn: func(_ string, _, defaults []string) ([]string, error) {
			return []string{capabilityLabels()[capGateway]}, nil
		},
		confirmFn: func(string, bool) bool { return true },
		chooseFn: func(_ string, got []string) int {
			mixed = got
			return 0
		},
	}
	if _, err := promptConnectCapabilities(newReporter(true), opts, []string{"codex", "kimi"}); err != nil {
		t.Fatal(err)
	}
	if len(mixed) != 2 || !strings.Contains(mixed[0], "agents without a supported subscription bill here") {
		t.Fatalf("mixed-set workspace option does not say where other agents bill: %v", mixed)
	}
	if !strings.Contains(mixed[1], "ChatGPT: openai/ models") || strings.Contains(mixed[1], "Claude") {
		t.Fatalf("mixed-set subscription option should name only ChatGPT: %q", mixed[1])
	}
}

// A run that passes --subscription over an agent without it warns, wires the
// workspace provider anyway, and does not fail.
func TestWriteAgentProviderWarnsWhenSubscriptionIsUnsupported(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir())
	credsHarness(t)
	resetSetupMemos(t)
	codingModelsFetched, cachedCodingModels = true, openCodeModels()

	spec, ok := lookupAgent("kimi")
	if !ok || spec.writeSubscriptionProvider != nil {
		t.Fatalf("kimi should be a non-subscription agent: ok=%v writer=%v", ok, spec.writeSubscriptionProvider != nil)
	}
	path, err := spec.providerConfig(false)
	if err != nil || !strings.HasPrefix(path, home) {
		t.Fatalf("kimi config path = %q, %v", path, err)
	}

	var out strings.Builder
	var res agentResult
	writeAgentProvider(&reporter{w: &out}, auth.NewClient("https://api.orq.ai"),
		&authState{bearer: "sk-orq-1", durableKey: true}, &setupOptions{subscription: true}, spec, &res)

	if res.Error != "" {
		t.Fatalf("unsupported --subscription failed the agent: %s", res.Error)
	}
	if res.Provider != path {
		t.Fatalf("res.Provider = %q, want %q", res.Provider, path)
	}
	for _, want := range []string{
		"--subscription only applies to agents with a supported subscription (" + subscriptionAgentList() + ")",
		"this agent bills to the orq workspace",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("warning omits %q:\n%s", want, out.String())
		}
	}
	// The workspace writer ran, not a subscription one: kimi's config carries
	// the router URL and the durable key.
	body := string(mustRead(t, path))
	for _, want := range []string{"https://api.orq.ai/v3/router", `api_key = "sk-orq-1"`} {
		if !strings.Contains(body, want) {
			t.Errorf("kimi config does not carry the workspace provider (%q):\n%s", want, body)
		}
	}
}

func TestBusyIsQuietAndSilentOutsideATerminal(t *testing.T) {
	// Quiet reporter writes nothing.
	var quiet strings.Builder
	stop := (&reporter{w: &quiet, quiet: true}).busy("claude capture %s plugin", "orq-trace")
	stop()
	if quiet.Len() != 0 {
		t.Errorf("quiet busy wrote %q", quiet.String())
	}
	// A non-TTY writer gets no static line: the outcome line that follows the
	// step reports the same thing without leaving an unresolved ellipsis.
	var pipe strings.Builder
	stop = (&reporter{w: &pipe}).busy("claude capture %s plugin", "orq-trace")
	stop()
	if pipe.Len() != 0 {
		t.Errorf("non-TTY busy wrote %q", pipe.String())
	}
}

// terminalWriter is what decides between a spinner and nothing, and it must
// recognise both the plain stderr file and the --no-color wrapper around it.
func TestTerminalWriterRecognisesTheNoColorWrapper(t *testing.T) {
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	if terminalWriter(devnull) {
		t.Error("a non-terminal file was treated as a terminal")
	}
	if terminalWriter(io.Discard) || terminalWriter(&strings.Builder{}) {
		t.Error("a buffer was treated as a terminal")
	}

	prev := stderrIsTerminal
	stderrIsTerminal = func() bool { return true }
	t.Cleanup(func() { stderrIsTerminal = prev })

	if !terminalWriter(colorable.NewNonColorable(devnull)) {
		t.Error("--no-color wrapper around a terminal was not animated")
	}
	var out syncBuffer
	func() {
		stop := (&reporter{w: colorable.NewNonColorable(&out)}).busy("claude capture %s plugin", "orq-trace")
		defer stop()
		// stop is deferred here too; this exercises the plain TTY branch.
	}()
	got := out.String()
	if !strings.Contains(got, "claude capture orq-trace plugin") {
		t.Errorf("spinner never named the step: %q", got)
	} else if strings.Contains(got, "…") {
		t.Errorf("spinner line carries a dangling ellipsis: %q", got)
	}
	// stop erases the frame: the last thing written back is a carriage return
	// after spaces, leaving no spinner text on screen.
	if !strings.HasSuffix(got, "\r") {
		t.Errorf("stop did not erase the spinner: %q", got)
	}

	// A panicking step still stops the spinner through defer.
	out = syncBuffer{}
	func() {
		defer func() { _ = recover() }()
		stop := (&reporter{w: colorable.NewNonColorable(&out)}).busy("claude capture %s plugin", "orq-trace")
		defer stop()
		panic("boom")
	}()
	if !strings.HasSuffix(out.String(), "\r") {
		t.Errorf("a panic left the spinner running: %q", out.String())
	}
}

// syncBuffer is a strings.Builder a spinner goroutine and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The launch registry's declared subscription prefix is the one the parser and
// guard enforce.
func TestLaunchSubscriptionServesIsDeclared(t *testing.T) {
	for _, def := range launch.Agents() {
		if !def.SubscriptionAuth {
			continue
		}
		if def.SubscriptionServes == "" {
			t.Errorf("%s accepts --subscription but declares no served model prefix", def.Name)
		}
	}
	if codex := launch.FindAgent("codex"); codex == nil || codex.SubscriptionServes != "openai/" {
		t.Errorf("codex served prefix = %+v", codex)
	}
	if claude := launch.FindAgent("claude"); claude == nil || claude.SubscriptionServes != "anthropic/" {
		t.Errorf("claude served prefix = %+v", claude)
	}
}
