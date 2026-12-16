package commands

import (
	"encoding/base64"
	"os"
	"path/filepath"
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
