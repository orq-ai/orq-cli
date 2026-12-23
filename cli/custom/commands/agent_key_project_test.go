package commands

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"orq/cli/custom/auth"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const (
	oldAgentKey = "sk-orq-OLDPROJECT"
	newAgentKey = "sk-orq-NEWPROJECT"
)

// agentKeyServer records every api-key call: the mints (with the projects each
// asked for) and anything that would revoke a key. mintStatus lets a test make
// the mint fail.
type agentKeyServer struct {
	*httptest.Server
	mu         sync.Mutex
	mintedFor  [][]string
	revokes    int
	mintStatus int
}

func newAgentKeyServer(t *testing.T, projectRows string) *agentKeyServer {
	t.Helper()
	s := &agentKeyServer{mintStatus: http.StatusOK}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"user@example.com","workspaces":[{"key":"acme","name":"acme"},{"key":"beta","name":"beta"}]}}`)
		case r.URL.Path == "/v2/projects":
			fmt.Fprintf(w, `{"data":[%s],"has_more":false}`, projectRows)
		case r.Method == http.MethodPost && r.URL.Path == "/v2/api-keys":
			var body struct {
				Projects []string `json:"projects"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			s.mu.Lock()
			s.mintedFor = append(s.mintedFor, body.Projects)
			status := s.mintStatus
			s.mu.Unlock()
			if status != http.StatusOK {
				w.WriteHeader(status)
				fmt.Fprint(w, `{"error":"mint refused"}`)
				return
			}
			fmt.Fprintf(w, `{"token":%q,"id":"key-new"}`, newAgentKey)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "api-keys"):
			s.mu.Lock()
			s.revokes++
			s.mu.Unlock()
			fmt.Fprint(w, `{}`)
		case strings.Contains(r.URL.Path, "model"):
			fmt.Fprint(w, codingModelCatalogueJSON)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *agentKeyServer) mints() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.mintedFor...)
}

const agentKeyProjects = `{"project_id":"id-1","key":"banking","name":"Banking"},{"project_id":"id-2","key":"other","name":"Other","is_default":true}`

// agentKeyHarness is a machine set up by an earlier `orq setup`: logged in to
// acme with project Banking active, a gateway key minted for Banking, kimi wired
// with that key, and (when withEnv) the env file exporting it. Returns $HOME.
func agentKeyHarness(t *testing.T, srv *agentKeyServer, withEnv bool) string {
	t.Helper()
	home := connectHarness(t, srv.Server)
	resetSetupMemos(t)
	prevNoInput := viper.GetBool("no-input")
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("no-input", prevNoInput) })
	saveConnectSession(t, srv.URL, "acme", oldAgentKey, "acme")
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	session.ActiveProjectID, session.ActiveProjectName, session.GatewayProject = "id-1", "Banking", "id-1"
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}

	connect := NewConnectCommand()
	connect.SetArgs([]string{"kimi"})
	captureOutput(t, func() {
		if err := connect.Execute(); err != nil {
			t.Fatalf("wiring kimi for the fixture: %v", err)
		}
	})
	if !strings.Contains(kimiConfig(t, home), oldAgentKey) {
		t.Fatal("fixture: kimi was not wired with the old key")
	}
	resetSetupMemos(t)
	if withEnv {
		if err := os.WriteFile(envFilePath(t), []byte("export ORQ_API_KEY="+oldAgentKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func kimiConfig(t *testing.T, home string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatalf("kimi config: %v", err)
	}
	return string(data)
}

func envFilePath(t *testing.T) string {
	t.Helper()
	return detectShell(viper.GetString("config-directory")).EnvFile
}

func runSwitch(t *testing.T, args ...string) string {
	t.Helper()
	cmd := NewSwitchCommand()
	cmd.SetArgs(args)
	return captureOutput(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatalf("switch %v: %v", args, err)
		}
	})
}

// The point of the change: after `orq switch` to another project, a new agent
// session must run in that project. That needs a key scoped to it, in every
// place the old key was written — and only there.
func TestSwitchMovesTheAgentKeyToTheNewProject(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, true)

	out := runSwitch(t, "acme", "other")

	mints := srv.mints()
	if len(mints) != 1 || len(mints[0]) != 1 || mints[0][0] != "id-2" {
		t.Fatalf("mints = %v, want one key scoped to id-2\n%s", mints, out)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) || strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
	env, err := os.ReadFile(envFilePath(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(env), newAgentKey) {
		t.Errorf("env file still exports the old key:\n%s", env)
	}
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.GatewayKey != newAgentKey || session.GatewayProject != "id-2" {
		t.Errorf("session gateway key = %q for project %q, want %q for id-2", session.GatewayKey, session.GatewayProject, newAgentKey)
	}
	// Running sessions hold the old key; revoking it would kill them.
	if srv.revokes != 0 {
		t.Errorf("the previous key was revoked %d times", srv.revokes)
	}
	// Nothing that was not wired gets wired.
	if _, err := os.Stat(filepath.Join(home, ".codex")); !os.IsNotExist(err) {
		t.Error("a key change wired codex, which was never connected")
	}
}

// Staying on the key's own project changes nothing and mints nothing.
func TestSwitchToTheKeysOwnProjectKeepsTheKey(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, true)

	runSwitch(t, "acme", "banking")

	if mints := srv.mints(); len(mints) != 0 {
		t.Fatalf("minted %v for a switch that did not change the key's project", mints)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config changed:\n%s", cfg)
	}
}

// A machine where nothing carries the key gets no new key: it would be minted
// for nobody, and would linger on the platform until it expired.
func TestSwitchWithNothingWiredMintsNothing(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	connectHarness(t, srv.Server)
	resetSetupMemos(t)
	prevNoInput := viper.GetBool("no-input")
	viper.Set("no-input", true)
	t.Cleanup(func() { viper.Set("no-input", prevNoInput) })
	saveConnectSession(t, srv.URL, "acme", oldAgentKey, "acme")
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	session.ActiveProjectID, session.ActiveProjectName, session.GatewayProject = "id-1", "Banking", "id-1"
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}

	runSwitch(t, "acme", "other")

	if mints := srv.mints(); len(mints) != 0 {
		t.Fatalf("minted %v with no agent and no env file to give it to", mints)
	}
}

// The project change is the command's job; the key following it is a courtesy.
// A refused mint must leave the switch in place, the agents on their old,
// still-valid key, and say how to finish the move.
func TestSwitchStandsWhenTheKeyCannotFollow(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	srv.mintStatus = http.StatusForbidden
	home := agentKeyHarness(t, srv, false)

	out := runSwitch(t, "acme", "other")

	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.ActiveProjectID != "id-2" {
		t.Errorf("active project = %q, want the switch to stand at id-2", session.ActiveProjectID)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config lost its working key after a failed mint:\n%s", cfg)
	}
	if !strings.Contains(out, "orq connect") {
		t.Errorf("a failed key move did not point at `orq connect`:\n%s", out)
	}
}

// `orq projects use` changes the project the same way, so the key follows it too.
func TestProjectsUseMovesTheAgentKey(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)

	cmd := NewProjectsUseCommand()
	cmd.SetArgs([]string{"other"})
	out := captureOutput(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatalf("projects use: %v", err)
		}
	})

	if mints := srv.mints(); len(mints) != 1 || mints[0][0] != "id-2" {
		t.Fatalf("mints = %v, want one key scoped to id-2\n%s", mints, out)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
}

// `orq workspace use` moves workspace and clears the project. Agent keys are
// always scoped to a project, so it mints nothing and says how to move the
// agents; the next project choice in the new workspace then moves the key there.
func TestWorkspaceUseDefersTheAgentKeyToTheProjectChoice(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)
	// A cached token for beta, so the move needs no token exchange.
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	session.WorkspaceTokens["beta"] = session.WorkspaceTokens["acme"]
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}

	use := newWorkspaceUseCommand()
	use.SetArgs([]string{"beta"})
	out := captureOutput(t, func() {
		if err := use.Execute(); err != nil {
			t.Fatalf("workspace use: %v", err)
		}
	})
	if mints := srv.mints(); len(mints) != 0 {
		t.Fatalf("workspace use minted %v with no project to scope the key to", mints)
	}
	if !strings.Contains(out, "orq projects use") {
		t.Errorf("workspace use did not say how to move the agents:\n%s", out)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config changed without a new key:\n%s", cfg)
	}

	projects := NewProjectsUseCommand()
	projects.SetArgs([]string{"other"})
	captureOutput(t, func() {
		if err := projects.Execute(); err != nil {
			t.Fatalf("projects use: %v", err)
		}
	})
	if mints := srv.mints(); len(mints) != 1 || mints[0][0] != "id-2" {
		t.Fatalf("mints = %v, want one key scoped to id-2 in the new workspace", mints)
	}
	session, err = auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.GatewayWorkspace != "beta" || session.GatewayProject != "id-2" {
		t.Errorf("gateway key is for %s/%s, want beta/id-2", session.GatewayWorkspace, session.GatewayProject)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
}

// A login that lands on another project than the agents' key moves them too.
func TestLoginProjectStepMovesTheAgentKey(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)
	setProjectFlag(t, "other")
	loginPromptSeams(t, false, pickerMustNotRun(t))

	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	if _, err := loginProjectStep(cmd, session, false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}

	if mints := srv.mints(); len(mints) != 1 || mints[0][0] != "id-2" {
		t.Fatalf("mints = %v, want one key scoped to id-2", mints)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
}

// setKeyAndProject rewrites which project the saved key and the session are on,
// for machines an older CLI left in a state this one no longer produces.
func setKeyAndProject(t *testing.T, keyProject, activeID, activeName string) {
	t.Helper()
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	session.GatewayProject = keyProject
	session.ActiveProjectID, session.ActiveProjectName = activeID, activeName
	if err := auth.SaveSession(session); err != nil {
		t.Fatal(err)
	}
}

// A key minted before scoping existed, or by `orq setup --no-project`, belongs
// to no project, so its calls land in one the router picks. Choosing a project
// replaces it, even when that project was already the active one.
func TestSwitchReplacesAWorkspaceWideKey(t *testing.T) {
	for _, tc := range []struct{ ref, wantID string }{
		{"other", "id-2"},
		{"banking", "id-1"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			srv := newAgentKeyServer(t, agentKeyProjects)
			home := agentKeyHarness(t, srv, false)
			setKeyAndProject(t, "", "id-1", "Banking")

			out := runSwitch(t, "acme", tc.ref)

			if mints := srv.mints(); len(mints) != 1 || len(mints[0]) != 1 || mints[0][0] != tc.wantID {
				t.Fatalf("mints = %v, want one key scoped to %s\n%s", mints, tc.wantID, out)
			}
			if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) {
				t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
			}
		})
	}
}

// An older CLI could change the project and leave the key behind. Logging in
// again keeps the project without asking, and brings the key to it.
func TestReloginMovesAKeyLeftInAnotherProject(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)
	setKeyAndProject(t, "id-1", "id-2", "Other")
	setProjectFlag(t, "")
	loginPromptSeams(t, true, pickerMustNotRun(t))

	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	got, err := loginProjectStep(cmd, session, false)
	if err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}

	if mints := srv.mints(); len(mints) != 1 || len(mints[0]) != 1 || mints[0][0] != "id-2" {
		t.Fatalf("mints = %v, want one key scoped to id-2", mints)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
	if got.ActiveProjectID != "id-2" || got.GatewayProject != "id-2" {
		t.Errorf("returned session is on project %q with a key for %q, want id-2 for both", got.ActiveProjectID, got.GatewayProject)
	}
}

func runConnectForKey(t *testing.T, args ...string) (string, error) {
	t.Helper()
	resetSetupMemos(t)
	cmd := NewConnectCommand()
	cmd.SetArgs(args)
	var err error
	out := captureOutput(t, func() { err = cmd.Execute() })
	return out, err
}

// A refused mint during a switch points at `orq connect`, so connect has to
// finish the move rather than wire the previous project's key again.
func TestConnectFinishesAMoveTheSwitchCouldNot(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	srv.mintStatus = http.StatusForbidden
	home := agentKeyHarness(t, srv, true)
	runSwitch(t, "acme", "other")
	srv.mintStatus = http.StatusOK

	out, err := runConnectForKey(t, "kimi")
	if err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	mints := srv.mints()
	if last := mints[len(mints)-1]; len(mints) != 2 || len(last) != 1 || last[0] != "id-2" {
		t.Fatalf("mints = %v, want the refused one and one scoped to id-2\n%s", mints, out)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) || strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config was not moved to the new key:\n%s", cfg)
	}
	if env, err := os.ReadFile(envFilePath(t)); err != nil || !strings.Contains(string(env), newAgentKey) {
		t.Errorf("env file still exports the old key (%v):\n%s", err, env)
	}
}

// The saved key is shared by every wired agent. Connecting one of them must not
// leave the others behind: once the saved key matches the project, no later
// switch or login would move them.
func TestConnectMovesTheOtherWiredAgentsToo(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)
	setKeyAndProject(t, "id-2", "id-1", "Banking")

	if out, err := runConnectForKey(t, "codex", "gateway"); err != nil {
		t.Fatalf("connect: %v\n%s", err, out)
	}

	if mints := srv.mints(); len(mints) != 1 || len(mints[0]) != 1 || mints[0][0] != "id-1" {
		t.Fatalf("mints = %v, want one key scoped to the active project id-1", mints)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, newAgentKey) || strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi was left on the old key when codex was connected:\n%s", cfg)
	}
}

// Wiring the old key after a refused mint would report success for agents that
// run in the wrong project.
func TestConnectFailsWhenTheKeyCannotMove(t *testing.T) {
	srv := newAgentKeyServer(t, agentKeyProjects)
	home := agentKeyHarness(t, srv, false)
	setKeyAndProject(t, "id-2", "id-1", "Banking")
	srv.mintStatus = http.StatusForbidden

	if out, err := runConnectForKey(t, "kimi", "gateway"); err == nil {
		t.Errorf("connect reported success on another project's key:\n%s", out)
	}
	if cfg := kimiConfig(t, home); !strings.Contains(cfg, oldAgentKey) {
		t.Errorf("kimi config lost its working key after a failed mint:\n%s", cfg)
	}
}

// Reconnecting in the key's own project reuses it, as does a login with no
// project: there is nothing to move the key to.
func TestConnectReusesTheKeyWhenItNeedNotMove(t *testing.T) {
	for name, active := range map[string]string{"same project": "id-1", "no active project": ""} {
		t.Run(name, func(t *testing.T) {
			srv := newAgentKeyServer(t, agentKeyProjects)
			home := agentKeyHarness(t, srv, false)
			setKeyAndProject(t, "id-1", active, "")

			if out, err := runConnectForKey(t, "kimi"); err != nil {
				t.Fatalf("connect: %v\n%s", err, out)
			}
			if mints := srv.mints(); len(mints) != 0 {
				t.Errorf("minted %v with nothing to move", mints)
			}
			if cfg := kimiConfig(t, home); !strings.Contains(cfg, oldAgentKey) {
				t.Errorf("kimi config changed:\n%s", cfg)
			}
		})
	}
}

// connect and launch mint a first key through the same helper, and it belongs
// to the active project like the one setup mints.
func TestFirstKeyFromConnectAndLaunchIsScopedToTheActiveProject(t *testing.T) {
	create := func() *setupOptions {
		return &setupOptions{
			chooseFn:  func(string, []string) int { return int(keyCreate) },
			confirmFn: func(string, bool) bool { return true },
		}
	}
	for name, mint := range map[string]func() error{
		"connect": func() error {
			_, _, err := resolveConnectAuth(NewConnectCommand(), newReporter(true), create())
			return err
		},
		"launch": func() error {
			cmd := NewLaunchCommand()
			cmd.SetContext(context.Background())
			_, err := offerLaunchKey(cmd, create())
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newAgentKeyServer(t, agentKeyProjects)
			connectHarness(t, srv.Server)
			resetSetupMemos(t)
			t.Setenv("ORQ_API_KEY", "")
			ResetUserEnvAPIKey()
			t.Cleanup(ResetUserEnvAPIKey)
			saveConnectSession(t, srv.URL, "acme", "", "")
			setKeyAndProject(t, "", "id-1", "Banking")

			if err := mint(); err != nil {
				t.Fatal(err)
			}

			if mints := srv.mints(); len(mints) != 1 || len(mints[0]) != 1 || mints[0][0] != "id-1" {
				t.Errorf("mints = %v, want one key scoped to id-1", mints)
			}
			session, err := auth.ReadSession()
			if err != nil {
				t.Fatal(err)
			}
			if session.GatewayProject != "id-1" {
				t.Errorf("recorded gateway project = %q, want id-1", session.GatewayProject)
			}
		})
	}
}
