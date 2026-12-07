package custom

import (
	"bytes"
	"testing"

	bartolocli "github.com/orq-ai/bartolo/cli"
)

// renderUnflagged initialises bartolo as Run does for a stdout that is (or is
// not) a terminal, then renders a list with format named only by -o, or by
// nothing when format is empty.
func renderUnflagged(t *testing.T, stdoutIsTerminal bool, format string) string {
	t.Helper()
	previous := serializationFormat
	serializationFormat = defaultSerialization(stdoutIsTerminal)
	t.Cleanup(func() { serializationFormat = previous })
	bartolocli.Init(&bartolocli.Config{AppName: "orq", EnvPrefix: "ORQ", APIKeyEnvVar: "ORQ_API_KEY", SerializationFormat: serializationFormat, Version: "test"})
	bartolocli.Formatter = humanFormatter{inner: bartolocli.NewDefaultFormatter(false, false)}
	var out bytes.Buffer
	bartolocli.Stdout = &out
	if format != "" {
		restore, err := bartolocli.SetOutputFormat(format)
		if err != nil {
			t.Fatal(err)
		}
		defer restore()
	}
	data := map[string]any{"data": []any{map[string]any{"id": "openai/gpt-4o", "created": "1712345678", "context_window": "128000"}}}
	if err := bartolocli.FormatList(data); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestUnflaggedOutputOffATerminalIsExactlyTheJSONOfOJSON(t *testing.T) {
	if got, want := renderUnflagged(t, false, ""), renderUnflagged(t, false, "json"); got != want {
		t.Fatalf("unflagged piped output:\n%s\nwant what -o json prints:\n%s", got, want)
	}
}

func TestUnflaggedOutputAtATerminalStaysHumanizedTOON(t *testing.T) {
	if got, want := renderUnflagged(t, true, ""), renderUnflagged(t, true, "toon"); got != want {
		t.Fatalf("unflagged terminal output:\n%s\nwant what -o toon prints:\n%s", got, want)
	}
}

func TestOutputFormatEnvKeepsTOONOffATerminal(t *testing.T) {
	want := renderUnflagged(t, false, "toon")
	t.Setenv("ORQ_OUTPUT_FORMAT", "toon")
	if got := renderUnflagged(t, false, ""); got != want {
		t.Fatalf("ORQ_OUTPUT_FORMAT=toon piped output:\n%s\nwant what -o toon prints:\n%s", got, want)
	}
}
