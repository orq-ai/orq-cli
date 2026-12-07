package launch

import (
	"encoding/json"
	"io/fs"
	"testing"
)

func TestEmbeddedOpenCodeSessionPlugin(t *testing.T) {
	plugin := OpenCodeSessionPlugin()

	if _, err := fs.Stat(plugin, "index.js"); err != nil {
		t.Fatalf("index.js missing from the embedded plugin: %v", err)
	}
	raw, err := fs.ReadFile(plugin, "package.json")
	if err != nil {
		t.Fatalf("package.json missing from the embedded plugin: %v", err)
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("package.json is not valid JSON: %v", err)
	}
	if manifest.Version != "0.1.0" {
		t.Fatalf("plugin version = %q, want 0.1.0", manifest.Version)
	}
}
