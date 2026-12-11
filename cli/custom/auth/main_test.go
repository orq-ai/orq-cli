package auth

import (
	"os"
	"testing"
)

// TestMain forces the file store for the whole package. Without it, on a dev
// macOS or Linux box with a real secure store, every test that saves or reads a
// session would shell out to `security`/`secret-tool` — touching the user's
// real keychain and, on macOS, blocking on an access prompt. Store behaviour is
// exercised deliberately: credstore tests drive the stubbed runSecretTool, and
// the session-secret tests override activeStore with a fake.
//
// It also lets the test binary stand in for a browser launcher: copied onto
// PATH under a launcher's name, it records the arguments it was started with.
func TestMain(m *testing.M) {
	if out := os.Getenv(standInLauncherOutEnv); out != "" {
		recordLauncherArgs(out)
		os.Exit(0)
	}
	activeStore = func() SecretStore { return nil }
	os.Exit(m.Run())
}
