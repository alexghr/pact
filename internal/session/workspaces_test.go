package session

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexghr/pact/internal/state"
)

func TestWorkspaceCannotExposeClaudeProfile(t *testing.T) {
	home := t.TempDir()
	harnessRoot := filepath.Join(home, "harness")
	alias := filepath.Join(t.TempDir(), "home-alias")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	for _, workspace := range []string{home, alias, filepath.Join(harnessRoot, "claude", "profile")} {
		if _, err := protectClaudeProfile(harnessRoot, workspace); err == nil {
			t.Errorf("workspace %s would expose Claude credentials", workspace)
		}
	}
	if _, err := protectClaudeProfile(harnessRoot, filepath.Join(home, "checkout")); err != nil {
		t.Fatalf("ordinary checkout rejected: %v", err)
	}
}

func openSessionStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(t.Context(), filepath.Join(os.Getenv("XDG_STATE_HOME"), "pact", "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func TestManagedWorkspaceLifecycle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, other := openSessionStore(t), openSessionStore(t)
	root := filepath.Join(t.TempDir(), "managed")
	results := make(chan state.Session, 2)
	for _, connection := range []*state.Store{store, other} {
		go func() {
			launch, err := createRecord(t.Context(), connection, root, Options{})
			if err != nil {
				t.Error(err)
			}
			results <- launch
		}()
	}
	a, b := <-results, <-results
	if t.Failed() {
		t.FailNow()
	}
	if a.Workspace == b.Workspace || a.Storage.StateVolume == b.Storage.StateVolume {
		t.Fatal("independent launches share workspace or agent state")
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, launch := range []state.Session{a, b} {
		parentInfo, err := os.Stat(filepath.Dir(launch.Workspace))
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(rootInfo, parentInfo) {
			t.Fatalf("managed workspace %s is not directly under %s", launch.Workspace, root)
		}
		entries, err := os.ReadDir(launch.Workspace)
		if err != nil || len(entries) != 0 {
			t.Fatalf("workspace was not initially empty: %v, %v", entries, err)
		}
		info, err := os.Stat(launch.Workspace)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("workspace is not private: %v, %v", info, err)
		}
	}
	repo := filepath.Join(a.Workspace, "project")
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "-C", repo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git("init", "-b", "main")
	for _, step := range []struct{ branch, text string }{{"main", "base"}, {"side", "side"}, {"main", "main"}} {
		if step.branch == "side" {
			git("checkout", "-b", "side")
		} else if step.text != "base" {
			git("checkout", "main")
		}
		if err := os.WriteFile(filepath.Join(repo, "file"), []byte(step.text), 0600); err != nil {
			t.Fatal(err)
		}
		git("add", "file")
		git("commit", "-m", step.text)
	}
	output, err := exec.CommandContext(t.Context(), "git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "-C", repo, "merge", "side").CombinedOutput()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("expected an unfinished conflicting merge: %v: %s", err, output)
	}
	if err := os.WriteFile(filepath.Join(a.Workspace, "build-output"), []byte("retained"), 0600); err != nil {
		t.Fatal(err)
	}
	before := git("status", "--porcelain") + git("rev-parse", "HEAD", "MERGE_HEAD")
	if err := store.FinishExecution(t.Context(), a.ExecutionID, state.StartupFailed, 1, "runtime unavailable", ""); err != nil {
		t.Fatal(err)
	}
	resumed, err := restoreRecord(t.Context(), store, a.ID)
	if err != nil || resumed.Workspace != a.Workspace || resumed.Storage != a.Storage {
		t.Fatalf("resume lost workspace or environment: %+v, %v", resumed, err)
	}
	if after := git("status", "--porcelain") + git("rev-parse", "HEAD", "MERGE_HEAD"); after != before {
		t.Fatal("resume changed local commits or unfinished Git state")
	}
	if data, err := os.ReadFile(filepath.Join(resumed.Workspace, "build-output")); err != nil || string(data) != "retained" {
		t.Fatalf("resume lost untracked build output: %q, %v", data, err)
	}
	// Explicit checkouts remain the operator's choice, even when they contain
	// the catalogue. Only the configured managed root has a layout constraint.
	checkout, err := createRecord(t.Context(), store, root, Options{Workspace: filepath.Dir(store.Path())})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restoreRecord(t.Context(), store, checkout.ID); err != nil {
		t.Fatalf("could not resume an operator-selected checkout: %v", err)
	}
	if err := os.Rename(a.Workspace, a.Workspace+"-original"); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreRecord(t.Context(), store, a.ID); err == nil {
		t.Fatal("resume replaced a missing retained directory")
	}
}

func TestManagedAllocationFailureIsRetained(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openSessionStore(t)
	root := filepath.Join(filepath.Dir(store.Path()), "workspaces")
	if err := os.Mkdir(root, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0700) })
	_, err := createRecord(t.Context(), store, root, Options{})
	if err == nil || !strings.Contains(err.Error(), "needs recovery") {
		t.Fatalf("allocation failure: %v", err)
	}
	sessions, err := store.Sessions(t.Context(), state.SessionFilter{})
	if err != nil || len(sessions) != 1 || sessions[0].Status != "startupFailed" || !sessions[0].WorkspaceManaged || sessions[0].WorkspaceStatus != "allocating" {
		t.Fatalf("failure lost allocation records: %+v, %v", sessions, err)
	}
	if _, err := restoreRecord(t.Context(), store, sessions[0].ID); err == nil {
		t.Fatal("resume silently completed a failed allocation")
	}
}

func TestResumeRetainsSettingsAndRejectsMovedWorkspace(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store := openSessionStore(t)
	workspace := filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	original, err := createRecord(t.Context(), store, "", Options{Workspace: workspace, Backend: "agy", Model: "original", Effort: "high", Capabilities: Capabilities{DIND: true, HostNetwork: true}})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := restoreRecord(t.Context(), store, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ID != original.ID || resumed.Storage != original.Storage || resumed.Workspace != original.Workspace || resumed.ExecutionID <= original.ExecutionID {
		t.Fatalf("resume allocated new state or reused execution: %+v", resumed)
	}
	if resumed.Backend != "agy" || resumed.Settings.Model != "original" || resumed.Settings.Effort != "high" || !resumed.Settings.Capabilities.DIND || !resumed.Settings.Capabilities.HostNetwork {
		t.Fatalf("resume did not retain harness and settings: %s, %+v", resumed.Backend, resumed.Settings)
	}
	next, err := restoreRecord(t.Context(), store, original.ID)
	if err != nil || next.ID != original.ID || next.Storage != original.Storage {
		t.Fatalf("repeated restore lost session or storage: %+v, %+v, %v", next, next.Settings, err)
	}
	// Finishing an older run must not finish the newer one of the same session.
	previous := &Session{Record: resumed, store: store}
	if err := previous.Cleanup(nil, "detachedIdle"); err != nil {
		t.Fatal(err)
	}
	latest, err := store.Session(t.Context(), original.ID)
	if err != nil || latest.ExecutionID != next.ExecutionID || latest.Status != "starting" || latest.StopReason != "" || latest.StoppedAt != 0 {
		t.Fatalf("older cleanup changed the current run: %+v, %v", latest, err)
	}
	if err := os.Rename(workspace, workspace+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workspace+"-moved", workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := restoreRecord(t.Context(), store, original.ID); err == nil {
		t.Fatal("resume followed a redirected saved workspace")
	}
	after, err := store.Session(t.Context(), original.ID)
	if err != nil || after.ExecutionID != next.ExecutionID {
		t.Fatalf("invalid workspace created an execution: %+v, %v", after, err)
	}
	if _, err := restoreRecord(t.Context(), store, original.ID+1); err == nil {
		t.Fatal("resume invented a missing session")
	}
}
