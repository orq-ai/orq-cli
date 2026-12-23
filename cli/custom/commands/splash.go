package commands

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mattn/go-colorable"
	isatty "github.com/mattn/go-isatty"
	bartolocli "github.com/orq-ai/bartolo/cli"
)

// orqLogo is the same block mark install.sh prints, so the binary the installer
// drops in keeps the identity the installer introduced. The trailing line takes
// a suffix (product name, version) the way install.sh appends "CLI installer".
var orqLogo = []string{
	`  ██████╗ ██████╗  ██████╗`,
	` ██╔═══██╗██╔══██╗██╔═══██╗`,
	` ██║   ██║██████╔╝██║   ██║`,
	` ██║   ██║██╔══██╗██║▄▄ ██║`,
	` ╚██████╔╝██║  ██║╚██████╔╝`,
	`  ╚═════╝ ╚═╝  ╚═╝ ╚══▀▀═╝`,
}

// printSplash draws the setup header. It is decoration: every failure mode
// degrades to less output, never to an error.
func printSplash(w io.Writer, version string) {
	if os.Getenv("ORQ_NO_SPLASH") != "" || os.Getenv("ORQ_SETUP_FROM_INSTALLER") != "" {
		return
	}
	// Gate on the stream being written to, not stdout: the splash goes to
	// stderr, so `orq setup -o json > file` should still draw it, while
	// `orq setup 2>/dev/null` should not.
	if f, ok := w.(*os.File); !ok || !isatty.IsTerminal(f.Fd()) {
		return
	}
	if !supportsArt() {
		fmt.Fprintf(w, "* orq.ai CLI %s - setup\n\n", version)
		return
	}
	fmt.Fprintln(w)
	// The mark renders in Pulse Orange — the same identity carrier as the
	// website and the installer's block logo.
	for i, line := range orqLogo {
		if i == len(orqLogo)-1 {
			fmt.Fprintf(w, "%s   CLI  ·  %s\n", paint(ansiBrand, line), version)
			continue
		}
		fmt.Fprintln(w, paint(ansiBrand, line))
	}
	// No "here is what is about to happen" preamble: the steps are numbered
	// Step n/N as they run, and Ctrl-C is not news to anyone in a terminal.
	fmt.Fprintln(w)
}

// supportsArt reports whether the terminal can be expected to render the UTF-8
// art without turning it into mojibake. Mirrors install.sh's supports_art.
func supportsArt() bool {
	if term := os.Getenv("TERM"); term == "" || term == "dumb" {
		return false
	}
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := os.Getenv(key); v != "" {
			return strings.Contains(strings.ToUpper(v), "UTF-8") ||
				strings.Contains(strings.ToUpper(v), "UTF8")
		}
	}
	return false
}

// ============================================================================
// Step reporting
// ============================================================================

// reporter writes the human-facing progress lines. It writes to stderr so the
// emit() payload on stdout stays machine-readable; a status view at a terminal,
// where there is no payload, points w at stdout.
type reporter struct {
	w        io.Writer
	quiet    bool
	warnings []string // every warn line, for a payload that has to carry them
}

func newReporter(quiet bool) *reporter {
	return &reporter{w: bartolocli.Stderr, quiet: quiet}
}

func (r *reporter) step(n int, total int, title string) {
	if r.quiet {
		return
	}
	fmt.Fprintf(r.w, "\n%s  %s\n", paint(ansiBrand, fmt.Sprintf("Step %d/%d", n, total)), title)
}

func (r *reporter) ok(format string, args ...any) {
	if r.quiet {
		return
	}
	fmt.Fprintf(r.w, paint(ansiOK, "✓")+" "+format+"\n", args...)
}

func (r *reporter) warn(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.warnings = append(r.warnings, msg)
	fmt.Fprintln(r.w, paint(ansiWarn, "!")+" "+msg)
}

// info is a fact the user should see but not read as a problem: a dash rather
// than a "!". Like warn, it survives quiet mode, because the facts it carries
// come with remedies that must stay reachable there.
func (r *reporter) info(format string, args ...any) {
	fmt.Fprintf(r.w, "- "+format+"\n", args...)
}

func (r *reporter) fail(format string, args ...any) {
	fmt.Fprintf(r.w, paint(ansiRed, "✗")+" "+format+"\n", args...)
}

// blank is a bare newline. note("") would emit the two-space indent as
// trailing whitespace, which shows up in scrollback and in captured output.
func (r *reporter) blank() {
	if r.quiet {
		return
	}
	fmt.Fprintln(r.w)
}

func (r *reporter) note(format string, args ...any) {
	if r.quiet {
		return
	}
	fmt.Fprintf(r.w, "  "+format+"\n", args...)
}

// terminalWriter reports whether w is a terminal the reporter may animate.
// An *os.File answers from its own descriptor; --no-color swaps stderr for a
// colorable.NonColorable wrapping the same terminal, so that wrapper answers
// from the real stderr probe instead of degrading to a static line. Any other
// writer (a pipe, a test buffer) is not animated.
func terminalWriter(w io.Writer) bool {
	if f, ok := w.(*os.File); ok {
		return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
	}
	if _, ok := w.(*colorable.NonColorable); ok {
		return stderrIsTerminal()
	}
	return false
}

// busy animates a spinner line until the returned stop func is called, then
// erases it so the caller's ✓/! line takes its place. Outside a terminal it
// does nothing: the outcome line that follows the call already reports the
// step, and a static copy would only duplicate it. The spinner gates on the
// real stderr rather than the writer's type because --no-color replaces the
// writer with a wrapper that strips ANSI from the same terminal.
func (r *reporter) busy(format string, args ...any) (stop func()) {
	msg := fmt.Sprintf(format, args...)
	if r.quiet || !terminalWriter(r.w) {
		return func() {}
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		frames := []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		fmt.Fprintf(r.w, "%c %s", frames[0], msg)
		for {
			select {
			case <-done:
				fmt.Fprintf(r.w, "\r%s\r", strings.Repeat(" ", len([]rune(msg))+2))
				return
			case <-ticker.C:
				i++
				fmt.Fprintf(r.w, "\r%c %s", frames[i%len(frames)], msg)
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}
