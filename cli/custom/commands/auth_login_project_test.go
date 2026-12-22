package commands

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"orq/cli/custom/auth"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const loginProjectRows = `{"project_id":"id-1","key":"banking","name":"Banking"},{"project_id":"id-2","key":"other","name":"Other","is_default":true}`

// loginProjectServer is switchServer plus a count of /v2/projects calls, so a
// test can tell "kept the project without asking" from "asked and got the same
// answer".
func loginProjectServer(t *testing.T, rows string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var listed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "ProfileService"):
			fmt.Fprint(w, `{"profile":{"id":"u1","email":"a@b.c","display_name":"A","workspaces":[{"key":"acme","name":"acme"}]}}`)
		case strings.HasSuffix(r.URL.Path, "/v2/projects"):
			listed.Add(1)
			fmt.Fprintf(w, `{"data":[%s],"has_more":false}`, rows)
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &listed
}

// runLoginProjectStep seeds a signed-in session on srv with the given active
// project, then runs the step the way `orq auth login` does after the device
// login returns.
func runLoginProjectStep(t *testing.T, srv *httptest.Server, activeID, activeName string, noProject bool) (*auth.Session, error) {
	t.Helper()
	switchSession(t, srv.URL, "acme", []string{"acme"}, activeID, activeName)
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	return loginProjectStep(cmd, session, noProject)
}

func loginPromptSeams(t *testing.T, canPrompt bool, pick func([]auth.Project) (*auth.Project, error)) {
	t.Helper()
	prevCan, prevPick := loginCanPromptFn, loginPickProjectFn
	loginCanPromptFn = func() bool { return canPrompt }
	loginPickProjectFn = pick
	t.Cleanup(func() { loginCanPromptFn, loginPickProjectFn = prevCan, prevPick })
}

func pickerMustNotRun(t *testing.T) func([]auth.Project) (*auth.Project, error) {
	return func([]auth.Project) (*auth.Project, error) {
		t.Fatal("the project picker ran")
		return nil, nil
	}
}

// The case this step exists for: a first login, with nobody to ask, used to
// leave the session without a project, and the router then filed every call
// under a project of its own choosing. The workspace default is recorded instead.
func TestLoginWithoutTerminalRecordsTheWorkspaceDefault(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	loginPromptSeams(t, false, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, loginProjectRows)

	session, err := runLoginProjectStep(t, srv, "", "", false)
	if err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	if session.ActiveProjectID != "id-2" {
		t.Fatalf("active project = %q, want the workspace default id-2", session.ActiveProjectID)
	}
	assertSessionProject(t, "id-2", "Other")
}

// At a terminal the person picks, and the pick is what lands on disk.
func TestLoginAtTerminalRecordsThePickedProject(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	picked := false
	loginPromptSeams(t, true, func(projects []auth.Project) (*auth.Project, error) {
		picked = true
		return &projects[0], nil
	})
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "", "", false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	if !picked {
		t.Fatal("a login with no project and a terminal did not offer the picker")
	}
	assertSessionProject(t, "id-1", "Banking")
}

// --project / ORQ_PROJECT answers the step outright, terminal or not.
func TestLoginProjectFlagAnswersTheStep(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "banking")
	loginPromptSeams(t, true, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "", "", false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	assertSessionProject(t, "id-1", "Banking")
}

// A sole project needs no question.
func TestLoginSoleProjectIsChosenWithoutAsking(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	loginPromptSeams(t, true, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, `{"project_id":"id-1","key":"banking","name":"Banking"}`)

	if _, err := runLoginProjectStep(t, srv, "", "", false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	assertSessionProject(t, "id-1", "Banking")
}

// Logging in again must not reopen a question already answered: the project
// stays and the workspace's projects are not even listed.
func TestReloginKeepsTheActiveProject(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	loginPromptSeams(t, true, pickerMustNotRun(t))
	srv, listed := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "id-1", "Banking", false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	if n := listed.Load(); n != 0 {
		t.Errorf("listed projects %d times for a login that already had one", n)
	}
	assertSessionProject(t, "id-1", "Banking")
}

// A named project on a login that already has one is a deliberate change.
func TestLoginProjectFlagReplacesTheActiveProject(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "other")
	loginPromptSeams(t, false, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "id-1", "Banking", false); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	assertSessionProject(t, "id-2", "Other")
}

// --no-project means what it means in setup: the session ends unscoped, even
// when an earlier run left a project behind.
func TestLoginNoProjectClearsTheActiveProject(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	loginPromptSeams(t, true, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "id-1", "Banking", true); err != nil {
		t.Fatalf("loginProjectStep: %v", err)
	}
	assertSessionProject(t, "", "")
}

// A --project that names nothing is the one failure the step reports: it is a
// typo the person needs to see, not a reason to sign in unscoped.
func TestLoginUnknownProjectFails(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "missing")
	loginPromptSeams(t, false, pickerMustNotRun(t))
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "", "", false); err == nil {
		t.Fatal("an unknown --project was accepted")
	}
	assertSessionProject(t, "", "")
}

// The login itself already succeeded, so a workspace whose projects cannot be
// listed leaves the person signed in, without a project, rather than failing.
func TestLoginProjectListFailureDoesNotFailTheLogin(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	loginPromptSeams(t, false, pickerMustNotRun(t))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom"}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	if _, err := runLoginProjectStep(t, srv, "", "", false); err != nil {
		t.Fatalf("a project list failure failed the login: %v", err)
	}
	assertSessionProject(t, "", "")
}

// A picker the person cancels is not a crash; it surfaces as the picker's error.
func TestLoginPickerCancellationIsReturned(t *testing.T) {
	switchTestEnv(t)
	setProjectFlag(t, "")
	cancelled := errors.New("interrupt")
	loginPromptSeams(t, true, func([]auth.Project) (*auth.Project, error) { return nil, cancelled })
	srv, _ := loginProjectServer(t, loginProjectRows)

	if _, err := runLoginProjectStep(t, srv, "", "", false); !errors.Is(err, cancelled) {
		t.Fatalf("err = %v, want the picker's cancellation", err)
	}
}

func setProjectFlag(t *testing.T, ref string) {
	t.Helper()
	prev := viper.GetString("project")
	viper.Set("project", ref)
	t.Cleanup(func() { viper.Set("project", prev) })
}

func assertSessionProject(t *testing.T, wantID, wantName string) {
	t.Helper()
	session, err := auth.ReadSession()
	if err != nil {
		t.Fatal(err)
	}
	if session.ActiveProjectID != wantID || session.ActiveProjectName != wantName {
		t.Errorf("session project = %q/%q, want %q/%q", session.ActiveProjectID, session.ActiveProjectName, wantID, wantName)
	}
}
