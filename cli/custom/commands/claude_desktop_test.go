package commands

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopProfile(t *testing.T) {
	const id = "01234567-abcd-4567-9876-123456789abc"
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := claudeDesktopRoot(dir)
	managed := filepath.Join(dir, "managed")
	write := func(name, value string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "claude_desktop_config.json"), `{"deploymentMode":"3p"}`)
	write(filepath.Join(root, "config.json"), `{"lastKnownAccountUuid":"`+id+`"}`)
	write(filepath.Join(root, "ant-did"), base64.StdEncoding.EncodeToString([]byte(id)))
	write(filepath.Join(root, "configLibrary", "_meta.json"), `{"appliedId":"`+id+`"}`)
	path := filepath.Join(root, "configLibrary", id+".json")
	write(path, `{"inferenceProvider":"gateway","inferenceGatewayBaseUrl":"https://gateway.example","inferenceCredentialKind":"helper-script"}`)
	write(filepath.Join(root, "claude-code-sessions", id, localDesktopOrg+".profile-origin.json"), `{"mode":"local","org":"`+localDesktopOrg+`"}`)
	store := filepath.Join(root, "local-agent-mode-sessions", id[:8], localDesktopOrg[:8])
	if err := os.MkdirAll(store, 0700); err != nil {
		t.Fatal(err)
	}
	load := func() (*desktopProfile, error) { return readDesktopProfile(root, managed, "tester") }
	if p, err := load(); err != nil || p.store != store || p.path != path {
		t.Fatalf("wrong profile: %v %v", p, err)
	}
	for _, policy := range []string{`{"enabled":false}`, `{"enabled":true,"allowedOrganizationUuids":[]}`, `{"enabled":true,"allowedOrganizationUuids":["org"]}`, `null`} {
		write(path, `{"inferenceProvider":"gateway","inferenceGatewayBaseUrl":"https://gateway.example","claudeAiImport":`+policy+`}`)
		if _, err := load(); err == nil {
			t.Fatalf("accepted %s", policy)
		}
	}
	write(path, `{"inferenceProvider":"gateway","inferenceGatewayBaseUrl":"https://gateway.example","claudeAiImport":{"enabled":true}}`)
	if _, err := load(); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "ant-did"), "mismatched")
	if _, err := load(); err == nil {
		t.Fatal("accepted a different account")
	}
	write(filepath.Join(root, "ant-did"), base64.StdEncoding.EncodeToString([]byte(id)))
	write(filepath.Join(managed, "tester", "com.anthropic.claudefordesktop.plist"), "policy")
	if _, err := load(); err == nil {
		t.Fatal("ignored managed profile")
	}
}

func TestDesktopTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.json")
	const unset = `{"inferenceProvider":"gateway"}`
	const set = `{"inferenceProvider":"gateway","claudeAiImport":{"enabled":true}}`
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	unchanged := func(want string) {
		t.Helper()
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("profile changed: %s %v", b, err)
		}
	}
	load := func() (*desktopProfile, error) {
		settings, err := readJSONConfig(path)
		return &desktopProfile{path: path, store: "store", host: "gateway.example", settings: settings}, err
	}
	running := errors.New("running")
	var desktop error
	closed := func() error { return desktop }
	var out bytes.Buffer

	write(unset)
	if _, err := desktopTarget(load, closed, false, false, &out); err == nil || !strings.Contains(err.Error(), "--enable-desktop-import") {
		t.Fatalf("unset without the flag: %v", err)
	}
	desktop = running
	if _, err := desktopTarget(load, closed, false, true, &out); !errors.Is(err, running) {
		t.Fatalf("Desktop running: %v", err)
	}
	if _, err := desktopTarget(load, closed, true, false, &out); err != nil {
		t.Fatalf("preview needs Desktop closed: %v", err)
	}
	unchanged(unset)

	desktop = nil
	out.Reset()
	store, err := desktopTarget(load, closed, false, true, &out)
	if err != nil || store.Directory != "store" {
		t.Fatalf("%+v %v", store, err)
	}
	unchanged(unset)
	if strings.Contains(out.String(), "nabled local import") {
		t.Fatalf("announced a change before making it: %s", out.String())
	}
	desktop = running
	if err := store.Prepare(); !errors.Is(err, running) {
		t.Fatalf("Desktop opened during conversion: %v", err)
	}
	unchanged(unset)
	desktop = nil
	const edited = `{"inferenceProvider":"gateway","chatTabEnabled":true}`
	write(edited)
	if err := store.Prepare(); err == nil {
		t.Fatal("ignored a profile change")
	}
	unchanged(edited)

	write(unset)
	if err := store.Prepare(); err != nil {
		t.Fatal(err)
	}
	profile, err := load()
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := profile.settings["claudeAiImport"].(map[string]any)
	if policy["enabled"] != true || profile.settings["inferenceProvider"] != "gateway" {
		t.Fatalf("settings = %v", profile.settings)
	}
	if b, err := os.ReadFile(path + ".orq-bak"); err != nil || string(b) != unset {
		t.Fatalf("backup: %s %v", b, err)
	}
	if !strings.Contains(out.String(), "Enabled local import") {
		t.Fatalf("change not announced: %s", out.String())
	}

	write(set)
	out.Reset()
	store, err = desktopTarget(load, closed, false, false, &out)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Prepare(); err != nil {
		t.Fatal(err)
	}
	unchanged(set)
	if strings.Contains(out.String(), "nabled local import") {
		t.Fatalf("announced a change that was not made: %s", out.String())
	}
}

func TestDesktopImportConsent(t *testing.T) {
	aborted := errors.New("interrupt")
	for _, tc := range []struct {
		name            string
		settings        map[string]any
		loadErr, askErr error
		answer          bool
		asked           bool
		enable, proceed bool
	}{
		{name: "accepted", answer: true, asked: true, enable: true, proceed: true},
		{name: "declined", asked: true},
		{name: "aborted", askErr: aborted, asked: true},
		{name: "already set", settings: map[string]any{"claudeAiImport": map[string]any{"enabled": true}}, proceed: true},
		{name: "unreadable profile", loadErr: errors.New("managed"), proceed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			enable, proceed, err := desktopImportConsent(
				func() (*desktopProfile, error) { return &desktopProfile{settings: tc.settings}, tc.loadErr },
				func(string) (bool, error) { asked = true; return tc.answer, tc.askErr })
			if asked != tc.asked || enable != tc.enable || proceed != tc.proceed || !errors.Is(err, tc.askErr) {
				t.Fatalf("asked %v enable %v proceed %v err %v", asked, enable, proceed, err)
			}
		})
	}
}
