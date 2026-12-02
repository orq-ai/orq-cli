package custom

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// #179: jsonl and csv exports are files, not one JSON document. They must reach
// stdout byte for byte instead of failing to unmarshal.
func TestExportRunPrintsJSONLAndCSVAsSent(t *testing.T) {
	// The live API ends jsonl without a final newline; stdout adds it.
	bodies := map[string]struct{ contentType, body, want string }{
		"jsonl": {"application/x-ndjson", "{\"row\":1}\n{\"row\":2}", "{\"row\":1}\n{\"row\":2}\n"},
		"csv":   {"text/csv", "row,answer\n1,\"a, b\"\n", "row,answer\n1,\"a, b\"\n"},
	}
	var gotPath, gotFormat string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotFormat = r.URL.Path, r.URL.Query().Get("format")
		b := bodies[gotFormat]
		w.Header().Set("Content-Type", b.contentType)
		_, _ = w.Write([]byte(b.body))
	}))
	t.Cleanup(srv.Close)

	for format, want := range bodies {
		t.Run(format, func(t *testing.T) {
			t.Setenv("ORQ_API_KEY", "sk-test")
			root := buildRoot(t)
			root.SetArgs([]string{"--server", srv.URL, "experiments", "export-run", "EXP", "RUN", "--format", format})
			var err error
			stdout, stderr := captureOutput(t, func() { err = root.Execute() })
			if err != nil {
				t.Fatalf("export-run --format %s: %v (stderr %q)", format, err, stderr)
			}
			if gotPath != "/v3/experiments/EXP/runs/RUN/export" || gotFormat != format {
				t.Errorf("request = %s?format=%s", gotPath, gotFormat)
			}
			if stdout != want.want {
				t.Errorf("stdout = %q, want %q", stdout, want.want)
			}
		})
	}
}
