package custom

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/viper"
	"orq/cli/generated"
)

const (
	jsonlBody = "{\"row\":1}\n{\"row\":2}" // the live API sends no trailing newline
	csvBody   = "row,answer\n1,\"a, b\"\n"
	jsonBody  = `[{"row":1},{"row":2}]`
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
	t.Setenv("ORQ_API_KEY", "sk-test")
	root := buildRoot(t)
	root.SetArgs(append([]string{"--server", srv.URL, "experiments", "export-run"}, args...))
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
