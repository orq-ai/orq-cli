package custom

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// A failing run whose output format resolves to json prints its error as one
// JSON object on stderr, from every source that can name the format, at every
// site Run prints an error from; text mode is untouched. Run end to end
// because the format sources (flag, environment, config file) and the print
// sites (unknownSubcommand, the passthrough global parse, cobra's own flag
// errors) only meet in the binary.
func TestFailingRunPrintsJSONErrorWhenFormatIsJSON(t *testing.T) {
	bin := buildOrqBinary(t)

	run := func(t *testing.T, home string, env []string, args ...string) (stdout, stderr string, code int) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = t.TempDir()
		cmd.Env = append(os.Environ(), "HOME="+home, "ORQ_API_KEY=", "ORQ_TOKEN=", "ORQ_AUTHORIZATION=",
			"ORQ_PROFILE=", "ORQ_OUTPUT_FORMAT=", "NO_COLOR=1")
		cmd.Env = append(cmd.Env, env...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &ee):
			code = ee.ExitCode()
		default:
			t.Fatalf("running %v: %v", args, err)
		}
		return out.String(), errOut.String(), code
	}
	decode := func(t *testing.T, stderr string) map[string]any {
		t.Helper()
		if strings.Count(stderr, "\n") != 1 {
			t.Fatalf("stderr is not one line: %q", stderr)
		}
		var doc map[string]map[string]any
		if err := json.Unmarshal([]byte(stderr), &doc); err != nil {
			t.Fatalf("stderr is not JSON: %v\n%s", err, stderr)
		}
		return doc["error"]
	}

	cases := []struct {
		name     string
		env      []string
		config   string
		args     []string
		wantCode string
		wantExit int
	}{
		{name: "flag, unknown subcommand", args: []string{"traces", "bogus", "-o", "json"}, wantCode: "usage_error", wantExit: 2},
		{name: "flag after an unknown flag", args: []string{"traces", "--bogusflag", "-o", "json"}, wantCode: "usage_error", wantExit: 2},
		{name: "flag, unknown root command", args: []string{"-o", "json", "definitely-not-a-command"}, wantCode: "usage_error", wantExit: 2},
		{name: "flag, bad global before a passthrough command", args: []string{"-o", "json", "--no-input=notabool", "launch", "echo", "hi"}, wantCode: "usage_error", wantExit: 2},
		{name: "environment", env: []string{"ORQ_OUTPUT_FORMAT=json"}, args: []string{"traces", "bogus"}, wantCode: "usage_error", wantExit: 2},
		{name: "unflagged off a terminal", args: []string{"traces", "bogus"}, wantCode: "usage_error", wantExit: 2},
		{name: "config file", config: "json", args: []string{"traces", "bogus"}, wantCode: "usage_error", wantExit: 2},
		{name: "command error", args: []string{"traces", "list-spans", "abc", "-o", "json"}, wantCode: "error", wantExit: 1},
		{name: "passthrough command failure", args: []string{"-o", "json", "launch", "claude"}, wantCode: "error", wantExit: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.config != "" {
				if _, stderr, code := run(t, home, nil, "default-format", tc.config); code != 0 {
					t.Fatalf("default-format %s: exit %d: %s", tc.config, code, stderr)
				}
			}
			stdout, stderr, code := run(t, home, tc.env, tc.args...)
			if stdout != "" {
				t.Errorf("stdout = %q, want empty", stdout)
			}
			if code != tc.wantExit {
				t.Errorf("exit = %d, want %d", code, tc.wantExit)
			}
			got := decode(t, stderr)
			if got["code"] != tc.wantCode || got["exit_code"] != float64(code) || got["message"] == "" {
				t.Errorf("error = %v, want code %q and exit_code %d", got, tc.wantCode, code)
			}
			if strings.Contains(stderr, "Usage:") {
				t.Errorf("usage block in JSON mode: %s", stderr)
			}
		})
	}

	t.Run("text mode is unchanged", func(t *testing.T) {
		_, stderr, code := run(t, t.TempDir(), []string{"ORQ_OUTPUT_FORMAT=toon"}, "traces", "bogus")
		want := "Error: unknown command \"bogus\" for \"orq traces\"\n\nRun 'orq traces --help' for usage.\n"
		if stderr != want || code != 2 {
			t.Fatalf("stderr = %q exit %d, want %q exit 2", stderr, code, want)
		}
	})
	t.Run("another format named on the command line wins over the environment", func(t *testing.T) {
		_, stderr, _ := run(t, t.TempDir(), []string{"ORQ_OUTPUT_FORMAT=json"}, "traces", "bogus", "-o", "yaml")
		if !strings.HasPrefix(stderr, "Error: ") {
			t.Fatalf("stderr = %q, want the text form", stderr)
		}
	})
}
