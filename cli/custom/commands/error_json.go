package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"syscall"

	"orq/cli/custom/auth"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// ErrorOutputFormat is the output format a failing run reports its error in:
// the format the run resolved (flag, ORQ_OUTPUT_FORMAT, config, default),
// where `table` off a terminal falls back to serialization as bartolo's
// formatter does.
//
// args is re-read because cobra stops parsing at a bad flag, so an -o typed
// after it never reaches viper: `orq traces --bogus -o json` stays JSON.
func ErrorOutputFormat(root *cobra.Command, args []string, serialization string, stdoutIsTerminal bool) string {
	format := bartolocli.OutputFormat()
	if value, ok := outputFormatArg(root, args); ok {
		if typed, known := knownOutputFormat(value); known {
			format = typed
		}
	}
	if format == outputFormatTable && !stdoutIsTerminal {
		if fallback, known := knownOutputFormat(serialization); known && fallback != outputFormatTable {
			format = fallback
		}
	}
	return format
}

func knownOutputFormat(value string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	for _, f := range bartolocli.OutputFormats {
		if normalized == f {
			return f, true
		}
	}
	return "", false
}

// outputFormatArg is the -o/--output-format value pflag reads from args for the
// command args name. It parses a throwaway copy of that command's flags, so
// which flags take a value, shorthand clusters and `--` follow pflag exactly,
// and unknown flags are skipped instead of ending the parse.
func outputFormatArg(root *cobra.Command, args []string) (string, bool) {
	cmd, _, err := root.Find(args)
	if err != nil || cmd == nil {
		cmd = root
	}
	fs := pflag.NewFlagSet(cmd.Name(), pflag.ContinueOnError)
	fs.ParseErrorsWhitelist.UnknownFlags = true
	fs.SetOutput(io.Discard)
	var format string
	copyFlag := func(f *pflag.Flag) {
		if fs.Lookup(f.Name) != nil {
			return
		}
		shorthand := f.Shorthand
		if shorthand != "" && fs.ShorthandLookup(shorthand) != nil {
			shorthand = ""
		}
		if f.Name == "output-format" {
			fs.StringVarP(&format, f.Name, shorthand, "", "")
			return
		}
		fs.VarPF(new(anyFlagValue), f.Name, shorthand, "").NoOptDefVal = f.NoOptDefVal
	}
	cmd.LocalFlags().VisitAll(copyFlag)
	cmd.InheritedFlags().VisitAll(copyFlag)
	flag := fs.Lookup("output-format")
	if flag == nil {
		return "", false
	}
	_ = fs.Parse(args)
	return format, flag.Changed
}

// anyFlagValue accepts any value, so a malformed value for another flag does
// not end the parse before -o.
type anyFlagValue string

func (v *anyFlagValue) String() string     { return string(*v) }
func (v *anyFlagValue) Set(s string) error { *v = anyFlagValue(s); return nil }
func (v *anyFlagValue) Type() string       { return "string" }

// ChildExitError is a passthrough command (launch, orqi) ending with its
// child's exit status. Run prints Err, if any, in the run's format and exits
// with Code instead of bartolo's mapping.
type ChildExitError struct {
	Code int
	Err  error
}

func (e *ChildExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ChildExitError) Unwrap() error { return e.Err }

// ExitCode is the status a run that failed with err exits with.
func ExitCode(err error) int {
	var child *ChildExitError
	if errors.As(err, &child) {
		return child.Code
	}
	return bartolocli.ExitCodeFor(err)
}

// ErrorPayload is the `error` object a failing run prints as JSON. Optional
// fields are omitted when empty; exit_code is always what the process exits with.
type ErrorPayload struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Fix       string `json:"fix,omitempty"`
	Docs      string `json:"docs,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	Status    int    `json:"status,omitempty"`
	Retryable bool   `json:"retryable"`
	ExitCode  int    `json:"exit_code"`
}

// PrintError writes a failed run's error to w: cobra's own "Error: <err>"
// line, or, when asJSON, one JSON object on one line.
func PrintError(w io.Writer, err error, asJSON bool) {
	var child *ChildExitError
	if err == nil || (errors.As(err, &child) && child.Err == nil) {
		return
	}
	if !asJSON {
		fmt.Fprintln(w, "Error:", err)
		return
	}
	// A declined confirmation (ErrDestructiveRefused) exits 0: not a failure.
	if ExitCode(err) == bartolocli.ExitOK {
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// The messages quote commands in backticks and URLs; keep them readable.
	enc.SetEscapeHTML(false)
	if encErr := enc.Encode(map[string]ErrorPayload{"error": NewErrorPayload(err)}); encErr != nil {
		fmt.Fprintln(w, "Error:", err)
		return
	}
	_, _ = w.Write(buf.Bytes())
}

// NewErrorPayload classifies err. An API error keeps its status, the API's
// own code (or http_<status>), the docs link and request id; a usage error is
// usage_error; anything else is error.
func NewErrorPayload(err error) ErrorPayload {
	p := ErrorPayload{ExitCode: ExitCode(err)}
	text := err.Error()

	var explained *apiError
	var authErr *auth.APIError
	// Text wrapped around a typed error after the fact (NotFoundScopeHint, a
	// command's own context) is only text: what precedes it stays in message,
	// what follows is the next step.
	switch {
	case errors.As(err, &explained) && explained.status != 0:
		before, after := surrounding(text, explained.Error())
		p.Status = explained.status
		p.Code = apiErrorCode(explained.status, explained.body.Code)
		p.Message = before + explained.prefix + explained.body.Message() + explained.suffix
		p.Fix = joinFix(explained.fix, after)
		p.Docs = explicitDocURL(explained.body.DocURL)
		p.RequestID = explained.body.RequestID
	case errors.As(err, &authErr) && authErr.Status != 0:
		p.Status = authErr.Status
		p.Code = apiErrorCode(authErr.Status, authErr.Body.Code)
		p.Message = text
		if authErr.Body.Summary != "" {
			before, after := surrounding(text, authErr.Error())
			p.Message = before + authErr.Body.Message()
			p.Fix = joinFix(authErr.Remedy, after)
			p.Docs = explicitDocURL(authErr.Body.DocURL)
			p.RequestID = authErr.Body.RequestID
		}
	default:
		p.Code = "error"
		if p.ExitCode == bartolocli.ExitUsage {
			p.Code = "usage_error"
		}
		p.Message, p.Fix = splitUsageText(text)
	}
	p.Message = strings.TrimSpace(p.Message)
	p.Retryable = retryableStatus(p.Status) || (p.Status == 0 && transientNetworkError(err))
	return p
}

func apiErrorCode(status int, code string) string {
	if code != "" {
		return code
	}
	return fmt.Sprintf("http_%d", status)
}

// explicitDocURL drops the generic reference link DescribeAPIError falls back
// to: it documents no particular error.
func explicitDocURL(url string) string {
	if url == auth.DefaultAPIDocURL {
		return ""
	}
	return url
}

// surrounding returns the text before and after inner within outer, or
// nothing when inner does not appear in it.
func surrounding(outer, inner string) (before, after string) {
	i := strings.Index(outer, inner)
	if i < 0 {
		return "", ""
	}
	return outer[:i], outer[i+len(inner):]
}

func joinFix(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "\n")
}

func retryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

// transientNetworkError is doctor's transient probe failure (a timeout or a
// refused connection, never DNS) plus a connection dropped mid-request. The
// generated and auth clients wrap with %w, so the typed checks see the cause.
func transientNetworkError(err error) bool {
	if transientProbeError(err) {
		return true
	}
	for _, target := range []error{syscall.ECONNRESET, syscall.EPIPE, io.ErrUnexpectedEOF} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// helpPointer is the trailing "Run 'orq x --help' for usage." line cobra-style
// errors end with.
var helpPointer = regexp.MustCompile(`^Run '[^']*--help' for (usage|details)\.$`)

// splitUsageText separates a usage error's message from the guidance around
// it: the usage block is dropped, and the help pointer and "did you mean"
// suggestions are the fix. Cobra and bartolo hand these over as text only, so
// this reads their wording; a typed usage error needs a bartolo change.
func splitUsageText(text string) (message, fix string) {
	paragraphs := strings.Split(text, "\n\n")
	var msg, fixes []string
	for i, para := range paragraphs {
		trimmed := strings.TrimSpace(para)
		switch {
		case i == 0:
			msg = append(msg, para)
		case strings.HasPrefix(trimmed, "Usage:"):
			continue
		case helpPointer.MatchString(trimmed):
			fixes = append(fixes, trimmed)
		case strings.HasPrefix(trimmed, "Did you mean this?"):
			options := strings.Fields(strings.TrimPrefix(trimmed, "Did you mean this?"))
			fixes = append(fixes, "Did you mean: "+strings.Join(options, ", ")+"?")
		default:
			msg = append(msg, para)
		}
	}
	return strings.Join(msg, "\n\n"), strings.Join(fixes, " ")
}
