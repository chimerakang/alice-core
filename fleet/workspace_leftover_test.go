package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/worktree"
)

// leftover makes what an interrupted `git worktree add` used to leave for a
// task: a registered, locked checkout on the task's branch with a tracked
// file missing, and nothing recorded on the task. It returns the checkout's
// path, its branch and the missing file.
func (e *runnerEnv) leftover(task Task) (path, branch, missing string) {
	e.t.Helper()
	project, err := e.store.GetProject(ctx, task.ProjectID)
	if err != nil {
		e.t.Fatal(err)
	}
	if path, err = e.runner.Worktrees.Path(project.ID, task.ID); err != nil {
		e.t.Fatal(err)
	}
	branch = project.BranchName(task.ID)
	gitT(e.t, e.repo, "worktree", "add", "-q", "-b", branch, path)
	gitT(e.t, e.repo, "worktree", "lock", path)
	tracked := strings.Fields(gitT(e.t, path, "ls-files"))
	if len(tracked) == 0 {
		e.t.Fatal("the test repository has no tracked file")
	}
	missing = filepath.Join(path, tracked[0])
	if err := os.Remove(missing); err != nil {
		e.t.Fatal(err)
	}
	return path, branch, missing
}

func stallWorktreeAdds(t *testing.T, repo string) (undo func()) {
	t.Helper()
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(hook) }
}

func branchPresent(t *testing.T, repo, branch string) bool {
	t.Helper()
	return gitT(t, repo, "branch", "--list", branch) != ""
}

// A checkout the task never recorded is not trusted: the run starts from a
// whole one, not from the half that an interrupted attempt left.
func TestRun_DoesNotReuseALeftoverCheckout(t *testing.T) {
	e := newRunnerEnv(t)
	task := e.task(NewTask{})
	path, branch, missing := e.leftover(task)
	e.script(lineInit, lineResultOK)

	res := e.run(task.ID, RunOptions{})
	if res.Task.WorktreePath != path || res.Task.Branch != branch {
		t.Fatalf("workspace = %q on %q, want %q on %q", res.Task.WorktreePath, res.Task.Branch, path, branch)
	}
	if _, err := os.Stat(missing); err != nil {
		t.Fatalf("the run reused the incomplete checkout: %v", err)
	}
	if out := gitT(t, path, "status", "--porcelain"); strings.Contains(out, " D ") || strings.HasPrefix(out, "D ") {
		t.Fatalf("the checkout still reports deleted files:\n%s", out)
	}
}

// A leftover whose branch has a commit of its own may be someone's work: the
// run is refused and nothing is removed.
func TestRun_KeepsALeftoverThatHoldsWork(t *testing.T) {
	e := newRunnerEnv(t)
	task := e.task(NewTask{})
	path, branch, _ := e.leftover(task)
	if err := os.WriteFile(filepath.Join(path, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, path, "add", "work.txt")
	gitT(t, path, "commit", "-q", "-m", "work")
	e.script(lineInit, lineResultOK)

	res := e.run(task.ID, RunOptions{})
	if res.Outcome != OutcomeFailed || !strings.Contains(res.Reason, "has commits of its own") {
		t.Fatalf("outcome = %s (%q), want the branch to be protected", res.Outcome, res.Reason)
	}
	if _, err := os.Stat(filepath.Join(path, "work.txt")); err != nil || !branchPresent(t, e.repo, branch) {
		t.Fatal("a refused run must leave the checkout and its branch")
	}
	if e.invocations() != 0 {
		t.Fatal("no agent may start in a checkout that was not prepared")
	}
}

// An add that runs out of time leaves nothing, and the next attempt gets a
// whole checkout.
func TestRun_InterruptedCheckoutLeavesNothingAndCanBeRetried(t *testing.T) {
	e := newRunnerEnv(t)
	task := e.task(NewTask{})
	project, _ := e.store.GetProject(ctx, task.ProjectID)
	path, _ := e.runner.Worktrees.Path(project.ID, task.ID)
	branch := project.BranchName(task.ID)
	undo := stallWorktreeAdds(t, e.repo)
	defer undo()
	e.runner.Worktrees.AddTimeout = 500 * time.Millisecond
	e.script(lineInit, lineResultOK)

	failed := e.run(task.ID, RunOptions{})
	if failed.Outcome != OutcomeFailed || !strings.Contains(failed.Reason, "prepare workspace") {
		t.Fatalf("outcome = %s (%q), want the workspace to fail", failed.Outcome, failed.Reason)
	}
	if e.invocations() != 0 {
		t.Fatal("no agent may start without a checkout")
	}
	if _, err := os.Stat(path); err == nil || branchPresent(t, e.repo, branch) {
		t.Fatal("the interrupted add left its checkout or its branch behind")
	}
	if list := gitT(t, e.repo, "worktree", "list"); strings.Contains(list, task.ID) {
		t.Fatalf("the interrupted add is still registered:\n%s", list)
	}
	if got, _ := e.store.GetTask(ctx, task.ID); got.WorktreePath != "" || got.Branch != "" {
		t.Fatalf("a failed preparation recorded a workspace: %q on %q", got.WorktreePath, got.Branch)
	}

	undo()
	e.runner.Worktrees.AddTimeout = 0
	if got, _ := e.store.GetTask(ctx, task.ID); got.Status != StatusQueued {
		if _, err := e.store.Transition(ctx, task.ID, StatusQueued, "retry"); err != nil {
			t.Fatalf("requeue from %s: %v", got.Status, err)
		}
	}
	res := e.run(task.ID, RunOptions{})
	tracked := strings.Fields(gitT(t, res.Task.WorktreePath, "ls-files"))
	for _, name := range tracked {
		if _, err := os.Stat(filepath.Join(res.Task.WorktreePath, name)); err != nil {
			t.Fatalf("the retried checkout lacks %s", name)
		}
	}
}

// Discarding a task that failed before it recorded a workspace removes what
// that attempt left, found where the runner would have put it.
func TestCommander_DiscardRemovesAnUnrecordedLeftover(t *testing.T) {
	e := newRunnerEnv(t)
	c := &Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}
	task := e.task(NewTask{})
	path, branch, _ := e.leftover(task)
	for _, s := range []Status{StatusRunning, StatusFailed} {
		if _, err := e.store.Transition(ctx, task.ID, s, "prepare workspace: git worktree add"); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := c.Discard(ctx, owner, task.ID); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(path); err == nil || branchPresent(t, e.repo, branch) {
		t.Fatal("the leftover checkout or its branch is still there")
	}
	if list := gitT(t, e.repo, "worktree", "list"); strings.Contains(list, task.ID) {
		t.Fatalf("the leftover is still registered:\n%s", list)
	}
	if ev := e.eventPayloads(task.ID, EventDiscarded); len(ev) != 1 || ev[0]["checkout_removed"] != true {
		t.Fatalf("discarded event = %v", ev)
	}

	// Nothing left: discarding again removes nothing and does not fail.
	if _, err := c.Discard(ctx, owner, task.ID); err != nil {
		t.Fatalf("second Discard: %v", err)
	}
	if ev := e.eventPayloads(task.ID, EventDiscarded); len(ev) != 2 || ev[1]["checkout_removed"] != false {
		t.Fatalf("second discarded event = %v", ev)
	}
}

// A leftover that holds a commit is not thrown away by Discard either.
func TestCommander_DiscardRefusesALeftoverThatHoldsWork(t *testing.T) {
	e := newRunnerEnv(t)
	c := &Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}
	task := e.task(NewTask{})
	path, branch, _ := e.leftover(task)
	if err := os.WriteFile(filepath.Join(path, "work.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, path, "add", "work.txt")
	gitT(t, path, "commit", "-q", "-m", "work")
	for _, s := range []Status{StatusRunning, StatusFailed} {
		if _, err := e.store.Transition(ctx, task.ID, s, "failed"); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := c.Discard(ctx, owner, task.ID); !errors.Is(err, worktree.ErrBranchExists) {
		t.Fatalf("err = %v, want the branch to be protected", err)
	}
	if _, err := os.Stat(filepath.Join(path, "work.txt")); err != nil || !branchPresent(t, e.repo, branch) {
		t.Fatal("a refused discard must leave the checkout and its branch")
	}
}
