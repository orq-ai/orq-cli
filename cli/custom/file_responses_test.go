package custom

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"orq/cli/custom/auth"
	"orq/cli/custom/commands"
	"orq/cli/generated"
)

const (
	jsonlBody = "{\"row\":1}\n{\"row\":2}" // the live API sends no trailing newline
	csvBody   = "row,answer\n1,\"a, b\"\n"
	jsonBody  = `[{"row":1},{"row":2}]`
	batchBody = "{\"custom_id\":\"a\"}\n{\"custom_id\":\"b\"}"
)

type exportServer struct {
	*httptest.Server
	requests atomic.Int32
	path     atomic.Value
	format   atomic.Value
}

func newExportServer(t *testing.T) *exportServer {
	t.Helper()
	s := &exportServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests.Add(1)
		s.path.Store(r.URL.Path)
		s.format.Store(r.URL.Query().Get("format"))
		if r.URL.Path == "/v3/router/batches/B/results" {
			w.Header().Set("Content-Type", "application/jsonl")
			_, _ = w.Write([]byte(batchBody))
			return
		}
		if strings.Contains(r.URL.Path, "/MISSING/") {
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
			return
		}
		switch r.URL.Query().Get("format") {
		case "jsonl":
			w.Header().Set("Content-Type", "application/x-ndjson")
			_, _ = w.Write([]byte(jsonlBody))
		case "csv":
			w.Header().Set("Content-Type", "text/csv")
			_, _ = w.Write([]byte(csvBody))
		case "json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(jsonBody))
		default:
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func runExport(t *testing.T, srv *exportServer, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return executeIsolated(t, append([]string{"--server", srv.URL, "experiments", "export-run"}, args...)...)
}

// executeIsolated runs the real command tree under a throwaway HOME. Execute
// leaves package globals behind (the resolved --server, which picks the session
// file later auth tests read, viper, the explicit-key flag, bartolocli.Creds).
func executeIsolated(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ORQ_API_KEY", "sk-test")
	prevCreds, prevExplicit := bartolocli.Creds, commands.UsingExplicitAPIKey()
	prevServer, prevSource := auth.Server(), auth.ServerSource()
	t.Cleanup(func() {
		viper.Reset()
		bartolocli.Creds = prevCreds
		commands.SetExplicitAPIKey(prevExplicit)
		auth.SetServer(prevServer, prevSource)
	})
	root := buildRoot(t)
	root.SetArgs(args)
	stdout, stderr = captureOutput(t, func() { err = root.Execute() })
	return
}

// #179: jsonl and csv are files, not one JSON document. The formatter prints
// them unquoted (raw) and ends them with exactly one newline, which for jsonl
// is the only byte it adds to what the API sent.
func TestExportRunPrintsJSONLAndCSV(t *testing.T) {
	srv := newExportServer(t)
	for format, want := range map[string]string{"jsonl": jsonlBody + "\n", "csv": csvBody} {
		t.Run(format, func(t *testing.T) {
			stdout, stderr, err := runExport(t, srv, "EXP", "RUN", "--format", format)
			if err != nil {
				t.Fatalf("export-run --format %s: %v (stderr %q)", format, err, stderr)
			}
			if got := srv.path.Load(); got != "/v3/experiments/EXP/runs/RUN/export" {
				t.Errorf("path = %v", got)
			}
			if got := srv.format.Load(); got != format {
				t.Errorf("format query = %v, want %s", got, format)
			}
			if stdout != want {
				t.Errorf("stdout = %q, want %q", stdout, want)
			}
		})
	}
}

func TestExportRunJSONFormatKeepsJSONPath(t *testing.T) {
	srv := newExportServer(t)
	stdout, stderr, err := runExport(t, srv, "EXP", "RUN", "--format", "json")
	if err != nil {
		t.Fatalf("export-run --format json: %v (stderr %q)", err, stderr)
	}
	// Decoded and re-encoded by the formatter, not passed through as text.
	if strings.Contains(stdout, `[{"row":1},{"row":2}]`) || !strings.Contains(stdout, "row") {
		t.Errorf("json output was not decoded: %q", stdout)
	}
	if raw := viper.GetBool("raw"); raw {
		t.Error("raw leaked after the command ran")
	}
}

func TestExportRunHTTPErrorIsReturned(t *testing.T) {
	srv := newExportServer(t)
	_, _, err := runExport(t, srv, "MISSING", "RUN", "--format", "jsonl")
	if err == nil {
		t.Fatal("want an error for a 404")
	}
}

func TestExportRunEmptyParameterSendsNoRequest(t *testing.T) {
	srv := newExportServer(t)
	_, _, err := runExport(t, srv, "", "RUN", "--format", "csv")
	if err == nil || !strings.Contains(err.Error(), "experiment_id cannot be empty") {
		t.Fatalf("err = %v", err)
	}
	if n := srv.requests.Load(); n != 0 {
		t.Errorf("%d requests sent, want 0", n)
	}
}

// The MCP tool calls the generated op directly with the tool's params.
func TestExportRunGeneratedOpReturnsBodyString(t *testing.T) {
	srv := newExportServer(t)
	t.Setenv("ORQ_API_KEY", "sk-test")
	buildRoot(t)
	viper.Set("server", srv.URL)
	t.Cleanup(func() { viper.Set("server", nil) })
	for format, want := range map[string]string{"jsonl": jsonlBody, "csv": csvBody} {
		t.Run(format, func(t *testing.T) {
			params := viper.New()
			params.Set("format", format)
			_, decoded, err := generated.OpenapiExperimentRunExport("EXP", "RUN", params)
			if err != nil {
				t.Fatal(err)
			}
			if decoded != want {
				t.Errorf("decoded = %#v, want %q", decoded, want)
			}
		})
	}
}

// --output-file writes what stdout would get for jsonl and csv, and JSON (not
// TOON or a table) for --format json; stdout stays empty.
func TestExportRunOutputFile(t *testing.T) {
	srv := newExportServer(t)
	for format, want := range map[string]string{"jsonl": jsonlBody + "\n", "csv": csvBody} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "run."+format)
			stdout, stderr, err := runExport(t, srv, "EXP", "RUN", "--format", format, "--output-file", path)
			if err != nil {
				t.Fatalf("export-run: %v (stderr %q)", err, stderr)
			}
			got, _ := os.ReadFile(path)
			if string(got) != want || stdout != "" {
				t.Errorf("file = %q, stdout = %q; want file %q and no stdout", got, stdout, want)
			}
			if !strings.Contains(stderr, "Wrote") {
				t.Errorf("stderr = %q, want a Wrote line", stderr)
			}
		})
	}
	t.Run("json", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "run.json")
		if _, stderr, err := runExport(t, srv, "EXP", "RUN", "--format", "json", "--output-file", path); err != nil {
			t.Fatalf("export-run: %v (stderr %q)", err, stderr)
		}
		got, _ := os.ReadFile(path)
		var rows []map[string]any
		if err := json.Unmarshal(got, &rows); err != nil || len(rows) != 2 {
			t.Errorf("file = %q, want a JSON array of 2 rows (%v)", got, err)
		}
	})
	t.Run("error writes no file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "run.csv")
		if _, _, err := runExport(t, srv, "MISSING", "RUN", "--format", "csv", "--output-file", path); err == nil {
			t.Fatal("want an error for a 404")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("file exists after a failed export: %v", err)
		}
	})
}

// batches download-results is the other file-response operation: its body is
// always jsonl, through the CLI, --output-file and the generated op (MCP).
func TestBatchDownloadResultsIsAFile(t *testing.T) {
	srv := newExportServer(t)
	run := func(args ...string) (string, string, error) {
		return executeIsolated(t, append([]string{"--server", srv.URL, "batches", "download-results", "B"}, args...)...)
	}
	stdout, stderr, err := run()
	if err != nil || stdout != batchBody+"\n" {
		t.Fatalf("stdout = %q, err = %v (stderr %q)", stdout, err, stderr)
	}
	path := filepath.Join(t.TempDir(), "results.jsonl")
	if _, stderr, err := run("--output-file", path); err != nil {
		t.Fatalf("--output-file: %v (stderr %q)", err, stderr)
	}
	if got, _ := os.ReadFile(path); string(got) != batchBody+"\n" {
		t.Errorf("file = %q", got)
	}
	_, decoded, err := generated.OpenapiDownloadBatchResults("B", viper.New())
	if err != nil || decoded != batchBody {
		t.Errorf("generated op: decoded = %#v, err = %v", decoded, err)
	}
}

// A tree generated by bartolo v0.27.0 or later already has --output-file on
// these commands. Adding it again panics at startup, so they are left alone.
func TestFileCommandsWithTheirOwnOutputFileFlagAreLeftAlone(t *testing.T) {
	prevHooks := fileHooks
	fileHooks = map[string]bool{}
	t.Cleanup(func() { fileHooks = prevHooks })

	for _, op := range fileResponses {
		t.Run(strings.Join(op.command, " "), func(t *testing.T) {
			root, group := &cobra.Command{Use: "orq"}, &cobra.Command{Use: op.command[0]}
			ran := false
			leaf := &cobra.Command{Use: op.command[1], RunE: func(*cobra.Command, []string) error {
				ran = true
				return nil
			}}
			bartolocli.AddOutputFileFlag(leaf)
			group.AddCommand(leaf)
			root.AddCommand(group)

			passThroughFileResponses(root)

			if fileHooks[op.handler] {
				t.Error("the request hook was registered")
			}
			// Our wrapper would write this file itself.
			path := filepath.Join(t.TempDir(), "out")
			root.SetArgs(append(append([]string{}, op.command...), "--output-file", path))
			if err := root.Execute(); err != nil || !ran {
				t.Fatalf("err = %v, ran = %v", err, ran)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Errorf("the command was wrapped: %v", err)
			}
		})
	}
}
