package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"

	"orq/cli/custom/auth"

	bartolocli "github.com/orq-ai/bartolo/cli"
	pkgerrors "github.com/pkg/errors"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func decodeErrorLine(t *testing.T, out string) map[string]any {
	t.Helper()
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("want exactly one line, got %q", out)
	}
	var doc map[string]map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(doc) != 1 || doc["error"] == nil {
		t.Fatalf("want a single top-level error object, got %s", out)
	}
	return doc["error"]
}

func TestPrintErrorJSONShapeOmitsEmptyOptionalFields(t *testing.T) {
	var buf bytes.Buffer
	PrintError(&buf, errors.New("something broke"), true)
	got := decodeErrorLine(t, buf.String())
	want := map[string]any{"code": "error", "message": "something broke", "retryable": false, "exit_code": float64(1)}
	if len(got) != len(want) {
		t.Fatalf("fields = %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}
}

func TestPrintErrorTextModeIsCobrasLine(t *testing.T) {
	var buf bytes.Buffer
	PrintError(&buf, errors.New("unknown command \"x\" for \"orq\"\n\nRun 'orq --help' for usage."), false)
	if want := "Error: unknown command \"x\" for \"orq\"\n\nRun 'orq --help' for usage.\n"; buf.String() != want {
		t.Fatalf("text = %q, want %q", buf.String(), want)
	}
}

func TestPrintErrorJSONKeepsBackticksAndURLsReadable(t *testing.T) {
	var buf bytes.Buffer
	PrintError(&buf, errors.New("run `orq auth login` <now> & https://x?a=1"), true)
	if strings.Contains(buf.String(), `\u00`) {
		t.Fatalf("HTML-escaped output: %s", buf.String())
	}
}

func TestErrorPayloadAPIError(t *testing.T) {
	body := `{"code":"authentication_required","message":"Token invalid.","request_id":"r1","doc_url":"https://docs.orq.ai/errors/authentication_required","details":{}}`
	err := ExplainAPIError(errors.New("error calling operation: HTTP 401:\n" + body))
	p := NewErrorPayload(err)
	if p.Code != "authentication_required" || p.Status != 401 || p.Message != "Token invalid." ||
		p.RequestID != "r1" || p.Docs != "https://docs.orq.ai/errors/authentication_required" ||
		p.Retryable || p.ExitCode != 1 || !strings.Contains(p.Fix, "orq auth login") {
		t.Fatalf("payload = %+v", p)
	}
}

func TestErrorPayloadUsesTheUnreadableCredentialWording(t *testing.T) {
	body := `{"code":"authentication_required","message":"Authorization token format is invalid. Expected a valid JWT token."}`
	p := NewErrorPayload(ExplainAPIError(errors.New("error calling operation: HTTP 401:\n" + body)))
	if p.Message != auth.UnreadableCredentialSummary || strings.Contains(p.Message, "JWT") {
		t.Fatalf("message = %q, want %q", p.Message, auth.UnreadableCredentialSummary)
	}
}

func TestErrorPayloadAPICodeSources(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		wantCode   string
		wantDocs   string
	}{
		{name: "string code in the body", status: 400, body: `{"code":"invalid_request_body","message":"bad"}`, wantCode: "invalid_request_body"},
		{name: "code from the docs link", status: 401, body: `{"message":"no","doc_url":"https://docs.orq.ai/errors/authentication_required"}`, wantCode: "authentication_required", wantDocs: "https://docs.orq.ai/errors/authentication_required"},
		{name: "code inside an error object", status: 403, body: `{"error":{"message":"Missing permission: batches.execute","type":"permission_error","code":"permission_denied"}}`, wantCode: "permission_denied"},
		{name: "numeric code is not a code", status: 403, body: `{"code":7,"message":"Project out of scope for this API key."}`, wantCode: "http_403"},
		{name: "no body falls back to the status", status: 502, body: "bad gateway", wantCode: "http_502"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ExplainAPIError(fmt.Errorf("error calling operation: HTTP %d:\n%s", tc.status, tc.body))
			p := NewErrorPayload(err)
			if p.Code != tc.wantCode || p.Status != tc.status {
				t.Fatalf("code/status = %q/%d, want %q/%d", p.Code, p.Status, tc.wantCode, tc.status)
			}
			// The generic reference link documents no particular error.
			if p.Docs != tc.wantDocs {
				t.Fatalf("docs = %q, want %q", p.Docs, tc.wantDocs)
			}
		})
	}
}

func TestErrorPayloadKeepsWrappedContext(t *testing.T) {
	inner := ExplainAPIError(errors.New("get trace t1: HTTP 404:\n" + `{"message":"trace not found"}`))
	err := fmt.Errorf("%w%s", inner, "\nLooked in project \"p\"; ids are read within one: `orq projects use <key>` to switch.")
	p := NewErrorPayload(err)
	if p.Message != "get trace t1: trace not found" {
		t.Errorf("message = %q", p.Message)
	}
	if !strings.Contains(p.Fix, "orq projects use") {
		t.Errorf("fix = %q, want the scope hint", p.Fix)
	}
	if p.Code != "http_404" || p.Status != 404 {
		t.Errorf("code/status = %q/%d", p.Code, p.Status)
	}
}

func TestErrorPayloadAuthClientError(t *testing.T) {
	body := auth.ParseAPIErrorBody(403, []byte(`{"code":"forbidden","message":"nope","request_id":"r9"}`))
	err := &auth.APIError{Status: 403, Msg: body.String(), Body: body, Remedy: "Your login has expired."}
	p := NewErrorPayload(err)
	if p.Code != "forbidden" || p.Status != 403 || p.Message != "nope" || p.RequestID != "r9" || p.Fix != "Your login has expired." {
		t.Fatalf("payload = %+v", p)
	}
}

func TestErrorPayloadUsageErrors(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		message string
		fix     string
	}{
		{
			name:    "unknown subcommand with suggestions",
			err:     bartolocli.NewUsageError(errors.New("unknown command \"lst\" for \"orq traces\"\n\nDid you mean this?\n\tlist\n\nRun 'orq traces --help' for usage.")),
			message: "unknown command \"lst\" for \"orq traces\"",
			fix:     "Did you mean: list? Run 'orq traces --help' for usage.",
		},
		{
			name:    "cobra's root unknown command is a usage error by its text",
			err:     errors.New("unknown command \"nope\" for \"orq\""),
			message: "unknown command \"nope\" for \"orq\"",
		},
		{
			name:    "unknown flag",
			err:     bartolocli.NewUsageError(errors.New("unknown flag: --bogus")),
			message: "unknown flag: --bogus",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := NewErrorPayload(tc.err)
			if p.Code != "usage_error" || p.ExitCode != bartolocli.ExitUsage || p.ExitCode != bartolocli.ExitCodeFor(tc.err) {
				t.Fatalf("code/exit = %q/%d", p.Code, p.ExitCode)
			}
			if p.Message != tc.message || p.Fix != tc.fix {
				t.Fatalf("message/fix = %q / %q", p.Message, p.Fix)
			}
		})
	}
}

func TestErrorPayloadDropsTheUsageBlock(t *testing.T) {
	err := errors.New("requires at least 1 arg(s), only received 0\n\nUsage:\n  orq traces list-spans trace-id [flags]\n\nRun 'orq traces list-spans --help' for details.")
	p := NewErrorPayload(err)
	if p.Message != "requires at least 1 arg(s), only received 0" || p.Fix != "Run 'orq traces list-spans --help' for details." {
		t.Fatalf("payload = %+v", p)
	}
	// The code follows the exit code, so whichever class this error is given
	// the two never disagree.
	if p.ExitCode != bartolocli.ExitCodeFor(err) {
		t.Fatalf("exit_code %d != ExitCodeFor %d", p.ExitCode, bartolocli.ExitCodeFor(err))
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "deadline" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

func TestErrorPayloadRetryable(t *testing.T) {
	apiErr := func(status int) error {
		return ExplainAPIError(fmt.Errorf("error calling operation: HTTP %d:\n{\"message\":\"x\"}", status))
	}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"429", apiErr(429), true},
		{"500", apiErr(500), true},
		{"503", apiErr(503), true},
		{"400", apiErr(400), false},
		{"401", apiErr(401), false},
		{"404", apiErr(404), false},
		{"connection refused errno", fmt.Errorf("request failed: %w", syscall.ECONNREFUSED), true},
		{"net timeout", fmt.Errorf("request failed: %w", timeoutErr{}), true},
		{"refused through the client's wrapping", fmt.Errorf("error calling operation: %w", pkgerrors.Wrap(&url.Error{Op: "Get", URL: "http://127.0.0.1:1", Err: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}, "request failed")), true},
		{"connection reset", fmt.Errorf("request failed: %w", syscall.ECONNRESET), true},
		{"DNS failure is not transient", fmt.Errorf("request failed: %w", &net.DNSError{Err: "no such host", Name: "x", IsTimeout: true}), false},
		{"refused text alone is not a refusal", errors.New("API said: connection refused"), false},
		{"usage error", bartolocli.NewUsageError(errors.New("unknown flag: --x")), false},
		{"plain error", errors.New("missing API key"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NewErrorPayload(tc.err).Retryable; got != tc.want {
				t.Fatalf("retryable = %v, want %v", got, tc.want)
			}
		})
	}
}

// formatTestRoot is a root with -o, a bool -v and a subcommand with a string
// --name, enough to tell pflag's grammar from a naive scan.
func formatTestRoot() *cobra.Command {
	root := &cobra.Command{Use: "orq"}
	root.PersistentFlags().StringP("output-format", "o", "table", "")
	root.PersistentFlags().BoolP("verbose", "v", false, "")
	sub := &cobra.Command{Use: "traces", RunE: func(*cobra.Command, []string) error { return nil }}
	sub.Flags().String("name", "", "")
	root.AddCommand(sub)
	return root
}

func TestOutputFormatArg(t *testing.T) {
	cases := []struct {
		args  []string
		want  string
		found bool
	}{
		{args: []string{"traces", "list"}},
		{args: []string{"traces", "-o", "json"}, want: "json", found: true},
		{args: []string{"--output-format", "yaml", "traces"}, want: "yaml", found: true},
		{args: []string{"--output-format=json"}, want: "json", found: true},
		{args: []string{"-o=json"}, want: "json", found: true},
		{args: []string{"-ojson"}, want: "json", found: true},
		{args: []string{"-o", "json", "-o", "toon"}, want: "toon", found: true},
		{args: []string{"traces", "--bogus", "-o", "json"}, want: "json", found: true},
		{args: []string{"traces", "-vo", "json"}, want: "json", found: true},
		{args: []string{"traces", "--name", "-o", "x"}},
		{args: []string{"traces", "--name", "-o", "-o", "json"}, want: "json", found: true},
		{args: []string{"--", "-o", "json"}},
	}
	for _, tc := range cases {
		got, found := outputFormatArg(formatTestRoot(), tc.args)
		if got != tc.want || found != tc.found {
			t.Errorf("outputFormatArg(%q) = %q,%v want %q,%v", tc.args, got, found, tc.want, tc.found)
		}
	}
}

func TestChildExitError(t *testing.T) {
	var buf bytes.Buffer
	err := &ChildExitError{Code: 3, Err: errors.New("agent failed")}
	PrintError(&buf, err, true)
	if got := decodeErrorLine(t, buf.String()); got["exit_code"] != float64(3) || got["message"] != "agent failed" {
		t.Fatalf("payload = %v", got)
	}
	if ExitCode(err) != 3 {
		t.Fatalf("ExitCode = %d, want 3", ExitCode(err))
	}
	buf.Reset()
	PrintError(&buf, &ChildExitError{Code: 4}, true)
	PrintError(&buf, &ChildExitError{Code: 4}, false)
	if buf.Len() != 0 {
		t.Fatalf("a bare child status printed %q; the child already reported", buf.String())
	}
}

func TestDeclinedConfirmationPrintsNoJSONError(t *testing.T) {
	var buf bytes.Buffer
	PrintError(&buf, bartolocli.ErrDestructiveRefused, true)
	if buf.Len() != 0 {
		t.Fatalf("exit-0 refusal printed %q", buf.String())
	}
}

func TestErrorOutputFormat(t *testing.T) {
	previous := viper.Get("output-format")
	t.Cleanup(func() { viper.Set("output-format", previous) })

	cases := []struct {
		name          string
		viperValue    string // what flag/env/config resolved to through viper
		config        string
		args          []string
		serialization string
		terminal      bool
		want          string
	}{
		{name: "default at a terminal is table", viperValue: "table", serialization: "toon", terminal: true, want: "table"},
		{name: "the flag on the command line", viperValue: "table", args: []string{"-o", "json"}, serialization: "toon", terminal: true, want: "json"},
		{name: "a flag cobra never parsed still counts", viperValue: "table", args: []string{"--bogus", "-o", "json"}, serialization: "toon", terminal: true, want: "json"},
		{name: "the resolved value (flag, env)", viperValue: "json", serialization: "toon", terminal: true, want: "json"},
		{name: "an invalid flag value leaves the resolved one", viperValue: "json", args: []string{"-o", "nope"}, serialization: "toon", terminal: true, want: "json"},
		{name: "the config file", config: "json", serialization: "toon", terminal: true, want: "json"},
		{name: "table off a terminal serializes as the default", viperValue: "table", serialization: "toon", want: "toon"},
		{name: "a json non-terminal default carries over", viperValue: "table", serialization: "json", want: "json"},
		{name: "an explicit table off a terminal follows the formatter", viperValue: "table", args: []string{"-o", "table"}, serialization: "json", want: "json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config != "" {
				writeOutputFormatConfig(t, tc.config)
			} else {
				viper.Set("output-format", tc.viperValue)
			}
			if got := ErrorOutputFormat(formatTestRoot(), tc.args, tc.serialization, tc.terminal); got != tc.want {
				t.Fatalf("ErrorOutputFormat = %q, want %q", got, tc.want)
			}
		})
	}
}
