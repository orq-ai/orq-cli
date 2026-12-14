package launch

import (
	"embed"
	"io/fs"
)

// antigravityTracePlugin is the orq-trace-antigravity plugin vendored from
// orq-ai/assistant-plugins. Its SOURCE.json records the plugin ref.
//
//go:embed all:assets/orq-trace-antigravity
var antigravityTracePlugin embed.FS

// AntigravityTracePlugin returns the embedded plugin with plugin.json at its root.
func AntigravityTracePlugin() fs.FS {
	plugin, err := fs.Sub(antigravityTracePlugin, "assets/orq-trace-antigravity")
	if err != nil {
		panic(err)
	}
	return plugin
}
