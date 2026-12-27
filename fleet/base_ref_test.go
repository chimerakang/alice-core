package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/worktree"
)

// remoteEnv is a runner over a project cloned from a bare remote, with a
// second clone standing in for whoever else pushes to that remote.
type remoteEnv struct {
	*runnerEnv
	other string
}

func newRemoteEnv(t *testing.T, mode TrustMode) *remoteEnv {
	t.Helper()
	store := newStore(t)
	repo := newRepoWithRemote(t, "app")
	if _, err := store.RegisterProject(ctx, Project{RepoPath: repo, TrustMode: mode}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, repo, "clone", "-q", gitT(t, repo, "remote", "get-url", "origin"), other)

	agent := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(agent, []byte(fakeAgentScript), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("FAKE_AGENT_DIR", dir)
	return &remoteEnv{other: other, runnerEnv: &runnerEnv{
		t: t, store: store, repo: repo, dir: dir,
		runner: &Runner{
			Store:      store,
			Worktrees:  worktree.Layout{Root: filepath.Join(t.TempDir(), "worktrees")},
			ReportRoot: filepath.Join(t.TempDir(), "reports"),
			Binary:     agent,
			StopGrace:  5 * time.Second,
		},
	}}
}

// commit adds one commit to main in dir and returns it.
func commitIn(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", name)
	gitT(t, dir, "commit", "-q", "-m", "add "+name)
	return gitT(t, dir, "rev-parse", "HEAD")
}

// pushed adds a commit on the remote's main that the project has not fetched.
func (e *remoteEnv) pushed(name string) string {
	e.t.Helper()
	sha := commitIn(e.t, e.other, name)
	gitT(e.t, e.other, "push", "-q", "origin", "HEAD:main")
	return sha
}

// start runs a new task and returns the commit its branch started from and
// the event that recorded the choice.
func (e *remoteEnv) start() (string, map[string]any) {
	e.t.Helper()
	e.script(lineInit, lineResultOK)
	task := e.task(NewTask{})
	res := e.run(task.ID, RunOptions{})
	if res.Task.WorktreePath == "" {
		e.t.Fatalf("no workspace: %s (%q)", res.Outcome, res.Reason)
	}
	events := e.eventPayloads(task.ID, EventWorkspaceBase)
	if len(events) != 1 {
		e.t.Fatalf("workspace.base events = %v", events)
	}
	return gitT(e.t, e.repo, "merge-base", res.Task.Branch, res.Task.Branch), events[0]
}

func TestRun_StartsFromTheRemoteWhenTheLocalBranchIsBehind(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	localBefore := gitT(t, e.repo, "rev-parse", "main")
	remote := e.pushed("merged-elsewhere.txt")

	started, ev := e.start()
	if started != remote {
		t.Fatalf("task started from %s, want the remote's %s", started, remote)
	}
	if ev["relation"] != BaseBehind || ev["ref"] != "origin/main" || ev["commit"] != remote || ev["fetched"] != true {
		t.Errorf("event = %v", ev)
	}
	// The owner's local branch is not moved.
	if got := gitT(t, e.repo, "rev-parse", "main"); got != localBefore {
		t.Errorf("local main moved from %s to %s", localBefore, got)
	}
}

func TestRun_StartsFromTheLocalBranchWhenItIsAhead(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	local := commitIn(t, e.repo, "not-pushed.txt")

	started, ev := e.start()
	if started != local {
		t.Fatalf("task started from %s, want the unpushed local %s", started, local)
	}
	if ev["relation"] != BaseAhead || ev["ref"] != "main" {
		t.Errorf("event = %v", ev)
	}
}

func TestRun_DivergedBranchesFollowTheTrustMode(t *testing.T) {
	for _, tc := range []struct {
		mode    TrustMode
		wantRef string
	}{
		{TrustDirectPR, "origin/main"},
		{TrustNoMistakes, "origin/main"},
		{TrustLocalOnly, "main"},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			e := newRemoteEnv(t, tc.mode)
			local := commitIn(t, e.repo, "local-only.txt")
			remote := e.pushed("remote-only.txt")
			want := remote
			if tc.wantRef == "main" {
				want = local
			}

			started, ev := e.start()
			if started != want || ev["ref"] != tc.wantRef || ev["relation"] != BaseDiverged {
				t.Fatalf("started from %s, event %v; want %s via %s", started, ev, want, tc.wantRef)
			}
			// Neither side loses its commits.
			if got := gitT(t, e.repo, "rev-parse", "main"); got != local {
				t.Errorf("local main moved to %s", got)
			}
		})
	}
}

func TestRun_StartsFromTheRemoteWhenThereIsNoLocalBranch(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	gitT(t, e.repo, "checkout", "-q", "-b", "feature")
	gitT(t, e.repo, "branch", "-D", "main")
	remote := e.pushed("merged-elsewhere.txt")

	started, ev := e.start()
	if started != remote || ev["relation"] != BaseRemoteOnly || ev["ref"] != "origin/main" {
		t.Fatalf("started from %s, event %v; want the remote's %s", started, ev, remote)
	}
}

// When the remote cannot be read the task still starts, from the refs the
// repository has, and the event says the fetch failed.
func TestRun_StartsFromKnownRefsWhenTheFetchFails(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	local := gitT(t, e.repo, "rev-parse", "main")
	e.pushed("unreachable.txt")
	gitT(t, e.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))

	started, ev := e.start()
	if started != local {
		t.Fatalf("task started from %s, want the known %s", started, local)
	}
	msg, _ := ev["fetch_error"].(string)
	if ev["fetched"] != false || !strings.Contains(msg, "git fetch") {
		t.Errorf("event = %v", ev)
	}
}

func TestRun_NoBaseFetchUsesTheRefsAsTheyAre(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	e.runner.NoBaseFetch = true
	local := gitT(t, e.repo, "rev-parse", "main")
	e.pushed("not-fetched.txt")

	started, ev := e.start()
	if started != local || ev["fetched"] != false || ev["fetch_error"] != nil {
		t.Fatalf("started from %s, event %v; want %s with no fetch", started, ev, local)
	}
}

// A project with no remote is unchanged: it starts from its local branch.
func TestRun_ProjectWithoutRemoteStartsFromTheLocalBranch(t *testing.T) {
	e := newRunnerEnv(t)
	local := gitT(t, e.repo, "rev-parse", "main")
	e.script(lineInit, lineResultOK)
	task := e.task(NewTask{})
	res := e.run(task.ID, RunOptions{})
	ev := e.eventPayloads(task.ID, EventWorkspaceBase)
	if len(ev) != 1 || ev[0]["relation"] != BaseLocalOnly || ev[0]["commit"] != local || ev[0]["fetched"] != false {
		t.Fatalf("event = %v", ev)
	}
	if got := gitT(t, e.repo, "merge-base", res.Task.Branch, "main"); got != local {
		t.Errorf("task started from %s, want %s", got, local)
	}
}

// The ref a finished task is measured against is the one it started from, so
// commits merged on the remote meanwhile are not counted as the task's own.
func TestBaseRef_MeasuresFromTheChosenStart(t *testing.T) {
	e := newRemoteEnv(t, TrustDirectPR)
	e.pushed("merged-elsewhere.txt")
	e.script(lineInit, lineResultOK)
	task := e.task(NewTask{})
	res := e.run(task.ID, RunOptions{})
	project, _ := e.store.GetProject(ctx, task.ProjectID)

	if ref := baseRef(ctx, project); ref != "origin/main" {
		t.Fatalf("baseRef = %q, want origin/main", ref)
	}
	if n := gitT(t, res.Task.WorktreePath, "rev-list", "--count", baseRef(ctx, project)+"..HEAD"); n != "0" {
		t.Errorf("a task with no commits is %s ahead of its base", n)
	}
	if n := gitT(t, res.Task.WorktreePath, "rev-list", "--count", "main..HEAD"); n != "1" {
		t.Errorf("against the stale local branch it should look 1 ahead, got %s", n)
	}
}
