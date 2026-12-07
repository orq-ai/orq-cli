package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"syscall"

	"orq/cli/custom/auth"

	bartolocli "github.com/orq-ai/bartolo/cli"
)

// ErrorOutputFormat is the output format a failing run reports its error in:
// the format the run resolved, from -o/--output-format, ORQ_OUTPUT_FORMAT, a
// config-file default or bartolo's own default, in that order.
//
// args is the command line cobra parses. A flag error stops parsing at the bad
// flag, so an -o typed after it never reaches viper; reading it from args is
// what keeps `orq traces --bogus -o json` in JSON. `table` is a layout, not a
// serialization: where it cannot render (stdout is not a terminal) the run
// serializes with serialization instead, exactly as bartolo's formatter does,
// so a change to that default carries over to errors.
func ErrorOutputFormat(args []string, serialization string, stdoutIsTerminal bool) string {
	format := bartolocli.OutputFormat()
	if value, ok := outputFormatArg(args); ok {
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

// outputFormatArg is the last -o/--output-format value on a command line, as
// pflag would take it. Arguments after `--` are positional.
func outputFormatArg(args []string) (string, bool) {
	var value string
	found := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return value, found
		case arg == "-o" || arg == "--output-format":
			if i+1 < len(args) {
				value, found = args[i+1], true
				i++
			}
		case strings.HasPrefix(arg, "--output-format="):
			value, found = strings.TrimPrefix(arg, "--output-format="), true
		case strings.HasPrefix(arg, "-o=") || (strings.HasPrefix(arg, "-o") && !strings.HasPrefix(arg, "--") && len(arg) > 2):
			value, found = strings.TrimPrefix(strings.TrimPrefix(arg, "-o"), "="), true
		}
	}
	return value, found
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
	if err == nil {
		return
	}
	if !asJSON {
		fmt.Fprintln(w, "Error:", err)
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
	p := ErrorPayload{ExitCode: bartolocli.ExitCodeFor(err)}
	text := err.Error()

	var explained *apiError
	var authErr *auth.APIError
	switch {
	case errors.As(err, &explained) && explained.status != 0:
		p.Status = explained.status
		p.Code = apiErrorCode(explained.status, explained.body.Code)
		p.Message = explained.prefix + explained.body.Message() + explained.suffix
		p.Fix = explained.fix
		p.Docs = explicitDocURL(explained.body.DocURL)
		p.RequestID = explained.body.RequestID
		// Whatever was wrapped around the explained error after the fact - the
		// NotFoundScopeHint, a command's own context - is kept where it sat.
		before, after := surrounding(text, explained.Error())
		p.Message = before + p.Message
		p.Fix = joinFix(p.Fix, after)
	case errors.As(err, &authErr) && authErr.Status != 0:
		p.Status = authErr.Status
		p.Code = apiErrorCode(authErr.Status, authErr.Body.Code)
		p.Message = text
		if authErr.Body.Summary != "" {
			described := authErr.Body.String()
			before, after := surrounding(text, described)
			// The remedy appended to the rendered body (an expired login) is
			// the next step, not part of what failed.
			p.Message = before + authErr.Body.Message()
			p.Fix = strings.TrimSpace(after)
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

// transientNetworkPhrases are the failures a retry can fix, for errors that
// reached here flattened into text.
var transientNetworkPhrases = []string{
	"connection refused",
	"connection reset",
	"broken pipe",
	"i/o timeout",
	"tls handshake timeout",
	"timeout awaiting response headers",
	"unexpected eof",
	"server closed idle connection",
}

func transientNetworkError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	for _, errno := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EPIPE} {
		if errors.Is(err, errno) {
			return true
		}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	lower := strings.ToLower(err.Error())
	for _, phrase := range transientNetworkPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// helpPointer is the trailing "Run 'orq x --help' for usage." line cobra-style
// errors end with.
var helpPointer = regexp.MustCompile(`^Run '[^']*--help' for (usage|details)\.$`)

// splitUsageText separates a usage error's message from the guidance around
// it. The usage block is dropped: a program has no use for it, and the help
// pointer and "did you mean" suggestions are the fix.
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
