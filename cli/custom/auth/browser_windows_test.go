//go:build windows

package auth

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// The real Windows launch: ShellExecute, with a throwaway orqtest: protocol
// registered for the current user and pointed at the stand-in. The handler
// has to receive the device URL whole, user_code included. An https URL
// would open the runner's real browser, so the scheme is swapped; the query
// string is the part cmd used to cut.
func TestShellOpenDeliversTheWholeURL(t *testing.T) {
	dir := installStandInLauncher(t, "orqtest-handler.exe", false)
	handler := filepath.Join(dir, "orqtest-handler.exe")

	const root = `Software\Classes\orqtest`
	keys := []struct{ path, name, value string }{
		{root, "", "URL:orqtest"},
		{root, "URL Protocol", ""},
		{root + `\shell\open\command`, "", `"` + handler + `" "%1"`},
	}
	for _, k := range keys {
		key, _, err := registry.CreateKey(registry.CURRENT_USER, k.path, registry.SET_VALUE)
		if err != nil {
			t.Fatalf("create HKCU\\%s: %v", k.path, err)
		}
		err = key.SetStringValue(k.name, k.value)
		key.Close()
		if err != nil {
			t.Fatalf("set HKCU\\%s: %v", k.path, err)
		}
	}
	t.Cleanup(func() {
		for _, p := range []string{root + `\shell\open\command`, root + `\shell\open`, root + `\shell`, root} {
			_ = registry.DeleteKey(registry.CURRENT_USER, p)
		}
	})

	target := strings.Replace(deviceURL, "https://", "orqtest://", 1)
	if err := openURL(target); err != nil {
		t.Fatalf("ShellExecute(%q): %v", target, err)
	}
	if got := launcherArgs(t, dir); strings.Join(got, "\x00") != target {
		t.Fatalf("protocol handler received %q, want only %q", got, target)
	}
}
