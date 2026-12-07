package custom

import "testing"

func TestDefaultSerializationIsJSONOffTerminal(t *testing.T) {
	if got := defaultSerialization(true); got != "toon" {
		t.Errorf("at a terminal = %q, want toon", got)
	}
	if got := defaultSerialization(false); got != "json" {
		t.Errorf("off a terminal = %q, want json", got)
	}
}
