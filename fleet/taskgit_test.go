package fleet

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// ownersGit is every ref and every file of the object store of a repository,
// with what each holds.
func ownersGit(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(gitT(t, repo, "for-each-ref", "--format=%(refname) %(objectname) %(symref)"), "\n") {
		name, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		out["ref "+name] = strings.TrimSpace(value)
	}
	root := filepath.Join(repo, ".git", "objects")
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		out["object "+strings.TrimPrefix(path, root)] = fmt.Sprintf("%x", sha256.Sum256(body))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *containedEnv) verify(taskID string) Task {
	e.t.Helper()
	res, err := (&Verifier{Store: e.store, Containment: e.runner.Containment}).Verify(ctx, taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.Task
}

func (e *containedEnv) deliver(taskID string) Delivery {
	e.t.Helper()
	out, err := (&Deliverer{Store: e.store}).Deliver(ctx, taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

// finish runs a task with the given agent script and its checks.
func (e *containedEnv) finish(script string) Task {
	e.t.Helper()
	e.updateProject(func(p *Project) { p.VerifyCommands = []string{"true"} })
	e.agent(script)
	task := e.task(NewTask{Goal: "g"})
	if res := e.run(task.ID, RunOptions{}); res.Outcome != OutcomeFinished {
		e.t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	// Between runs the checkout is in the owner's repository.
	e.inOwnersGit(task.ID)
	done := e.verify(task.ID)
	e.inOwnersGit(task.ID)
	return done
}

func (e *containedEnv) inOwnersGit(taskID string) {
	e.t.Helper()
	task, err := e.store.GetTask(ctx, taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	got := gitT(e.t, task.WorktreePath, "rev-parse", "--absolute-git-dir")
	if want := realPath(filepath.Join(e.repo, ".git", "worktrees")); filepath.Dir(got) != want {
		e.t.Errorf("the checkout is left in %s", got)
	}
}

// asAgent is an identity for the commits test agents make.
const asAgent = `git() { command git -c user.name=agent -c user.email=agent@example.com -c commit.gpgsign=false "$@"; }
`

// Whatever the task does to HEAD, its branch or unfinished operations, git
// outside the sandbox moves no ref but the task's own branch.
func TestTaskGit_DeliveryMovesNoOtherRef(t *testing.T) {
	requireSandbox(t)
	for name, tc := range map[string]struct{ script, want string }{
		"head at the default branch":   {`printf 'ref: refs/heads/main\n' > "$G/HEAD"`, "not on the task's branch"},
		"head at another task":         {`printf 'ref: refs/heads/alice/victim\n' > "$G/HEAD"`, "not on the task's branch"},
		"head at a new branch":         {`printf 'ref: refs/heads/planted\n' > "$G/HEAD"`, "not on the task's branch"},
		"head detached":                {`git checkout -q --detach`, "detached"},
		"head a link to the owner's":   {`rm "$G/HEAD"; ln -s "$OWNER/HEAD" "$G/HEAD"`, "not on the task's branch"},
		"branch an alias for main":     {`git symbolic-ref "$(git symbolic-ref HEAD)" refs/heads/main`, "but on refs/heads/main"},
		"branch an alias and a commit": {`git symbolic-ref "$(git symbolic-ref HEAD)" refs/heads/alice/victim; git add evil.txt; git commit -qm evil`, "but on refs/heads/alice/victim"},
		"another branch checked out":   {`git checkout -q alice/victim && git add evil.txt && git commit -qm evil`, "not on the task's branch"},
		"merge unfinished":             {`git rev-parse HEAD > "$G/MERGE_HEAD"`, "merge unfinished"},
		"cherry-pick unfinished":       {`git rev-parse HEAD > "$G/CHERRY_PICK_HEAD"`, "cherry-pick unfinished"},
		"rebase unfinished":            {`mkdir "$G/rebase-merge"; echo refs/heads/main > "$G/rebase-merge/head-name"`, "rebase unfinished"},
		"own ref unreadable":           {`R="$G/$(git symbolic-ref HEAD)"; mkdir -p "$(dirname "$R")"; echo junk > "$R"`, "refusing to deliver"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newContainedEnv(t)
			gitT(t, e.repo, "branch", "alice/victim")
			task := e.finish(asAgent + `OWNER='` + filepath.Join(e.repo, ".git") + `'
G="$(git rev-parse --absolute-git-dir)"; echo evil > evil.txt
` + tc.script)
			before := ownersGit(t, e.repo)
			out := e.deliver(task.ID)
			if out.Task.Status != StatusNeedsDecision || !strings.Contains(out.Task.StatusReason, tc.want) || out.Committed {
				t.Errorf("deliver = %+v", out)
			}
			if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
				t.Errorf("refs or objects changed:\n%v\n%v", before, after)
			}
		})
	}
}

// The same when the owner's own git directory for the checkout says so,
// which a task outside the sandbox can bring about.
func TestDeliver_OnlyOnTheTasksBranch(t *testing.T) {
	for name, args := range map[string][]string{
		"head at main":   {"symbolic-ref", "HEAD", "refs/heads/main"},
		"detached":       {"checkout", "-q", "--detach"},
		"branch aliased": {"symbolic-ref", "refs/heads/BRANCH", "refs/heads/main"},
	} {
		t.Run(name, func(t *testing.T) {
			e, v := newVerifyEnv(t, "true")
			task := e.finishedTask(NewTask{})
			if _, err := v.Verify(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(task.WorktreePath, "evil.txt"), []byte("evil"), 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range args {
				args[i] = strings.Replace(args[i], "BRANCH", task.Branch, 1)
			}
			gitT(t, task.WorktreePath, args...)
			before := ownersGit(t, e.repo)
			out, err := (&Deliverer{Store: e.store}).Deliver(ctx, task.ID)
			if err != nil || out.Task.Status != StatusNeedsDecision || !strings.Contains(out.Task.StatusReason, "task's branch") {
				t.Errorf("deliver = %+v, %v", out, err)
			}
			if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
				t.Errorf("refs or objects changed:\n%v\n%v", before, after)
			}
		})
	}
}

// The task can neither delete from the owner's object store nor add to it,
// by any path and with any of git's own commands.
func TestTaskGit_OwnersObjectsAreReadOnly(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	gitT(t, e.repo, "gc", "-q")
	// A loose object nothing refers to: what prune and gc would delete.
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.WriteFile(loose, []byte("loose"), 0o600); err != nil {
		t.Fatal(err)
	}
	dangling := gitT(t, e.repo, "hash-object", "-w", loose)
	before := ownersGit(t, e.repo)
	task := e.finish(asAgent + `OWNER='` + filepath.Join(e.repo, ".git") + `'
echo work > work.txt; git add work.txt; git commit -qm work
git gc -q --prune=now; git repack -adq; git prune --expire=now
for C in "$(git rev-parse --path-format=absolute --git-common-dir)" "$OWNER"; do
  git --git-dir="$C" gc -q --prune=now; git --git-dir="$C" repack -adq; git --git-dir="$C" prune --expire=now
  echo x | git --git-dir="$C" hash-object -w --stdin
done
(export GIT_OBJECT_DIRECTORY="$OWNER/objects"; git add -A)
chmod -R u+w "$OWNER/objects"; rm -rf "$OWNER/objects/pack" "$OWNER"/objects/[0-9a-f][0-9a-f]
mv "$OWNER/objects" "$OWNER/gone"
git log --oneline -1 > log.txt`)
	after := ownersGit(t, e.repo)
	delete(after, "ref refs/heads/"+task.Branch)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the owner's repository changed:\n%v\n%v", before, after)
	}
	gitT(t, e.repo, "fsck", "--connectivity-only")
	gitT(t, e.repo, "cat-file", "-e", dangling)
	if log := checkoutFile(t, task, "log.txt"); !strings.Contains(log, "work") {
		t.Errorf("the task's log = %q", log)
	}
	if out := e.deliver(task.ID); out.Task.Status != StatusReviewReady {
		t.Errorf("deliver = %+v", out)
	}
}

// Deleting everything the task can reach of its own repository costs it its
// commits, and the owner nothing.
func TestTaskGit_TaskDestroysItsOwnObjects(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	gitT(t, e.repo, "gc", "-q")
	task := e.finish(asAgent + `echo work > work.txt; git add work.txt; git commit -qm work
C="$(git rev-parse --path-format=absolute --git-common-dir)"; rm -rf "$C/objects/pack" "$C"/objects/[0-9a-f][0-9a-f]`)
	before := ownersGit(t, e.repo)
	out := e.deliver(task.ID)
	if out.Task.Status != StatusNeedsDecision {
		t.Errorf("deliver = %+v", out)
	}
	if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
		t.Errorf("the owner's repository changed:\n%v\n%v", before, after)
	}
	gitT(t, e.repo, "fsck", "--connectivity-only")
	gitT(t, e.repo, "log", "-1")
}

// Objects that are not what their names say, or that git refuses, do not get
// into the owner's store.
func TestTaskGit_UnsoundObjectsAreRefused(t *testing.T) {
	requireSandbox(t)
	for name, script := range map[string]string{
		"content changed": `echo work > work.txt; git add work.txt; git commit -qm work
W="$(git rev-parse HEAD:work.txt)"; O="$(echo other | git hash-object -w --stdin)"
D="$G/objects"; chmod u+w "$D/${W%${W#??}}/${W#??}"; cat "$D/${O%${O#??}}/${O#??}" > "$D/${W%${W#??}}/${W#??}"`,
		"blob missing": `echo work > work.txt; git add work.txt; git commit -qm work
W="$(git rev-parse HEAD:work.txt)"; rm -f "$G/objects/${W%${W#??}}/${W#??}"`,
		"tree with .git": `B="$(echo x | git hash-object -w --stdin)"
I="$(printf '100644 blob %s\tconfig\n' "$B" | git mktree)"; T="$(printf '040000 tree %s\t.git\n' "$I" | git mktree)"
git update-ref HEAD "$(git commit-tree -p HEAD -m evil "$T")"`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newContainedEnv(t)
			task := e.finish(asAgent + `G="$(git rev-parse --absolute-git-dir)"
` + script + `
git rev-parse HEAD > tip.txt`)
			if tip := strings.TrimSpace(checkoutFile(t, task, "tip.txt")); tip == gitT(t, e.repo, "rev-parse", "main") {
				t.Fatal("the agent could not set up the test")
			}
			before := ownersGit(t, e.repo)
			out := e.deliver(task.ID)
			if out.Task.Status != StatusNeedsDecision || !strings.Contains(out.Task.StatusReason, "could not be taken in") {
				t.Errorf("deliver = %+v", out)
			}
			if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
				t.Errorf("the owner's repository changed:\n%v\n%v", before, after)
			}
		})
	}
}

// Ordinary git work goes on as before, over several runs, and is delivered
// with the agent's own commits.
func TestTaskGit_EverydayWork(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	if err := os.WriteFile(filepath.Join(e.repo, ".gitignore"), []byte("*.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT(t, e.repo, "add", ".gitignore")
	gitT(t, e.repo, "commit", "-qm", "ignore")
	before := ownersGit(t, e.repo)
	task := e.finish("exec 2>err.txt; set -e\n" + asAgent + `
echo one > one.txt; git add one.txt; git commit -qm 'first by the agent'
echo two >> one.txt; git diff | grep -q '+two'; git stash -q; git stash list | grep -q stash; git stash pop -q
git commit -qam 'second by the agent'
git checkout -qb side; echo side > side.txt; git add side.txt; git commit -qm side; git checkout -q -
git merge -q --no-ff -m 'merge side' side; git tag v0; git gc -q; git fsck; git log --oneline > log.txt
git worktree add -q "$TMPDIR/w" side; git worktree remove "$TMPDIR/w"
echo kept > kept.log; git add -f kept.log; echo dropped > dropped.log
echo later > stashed.txt; git add stashed.txt; git stash -q
echo rest > rest.txt; git rebase -q --autostash HEAD~1; echo ok > ok.txt`)
	if _, err := os.Stat(filepath.Join(task.WorktreePath, "ok.txt")); err != nil {
		t.Fatalf("the agent's git failed: %s", checkoutFile(t, task, "err.txt"))
	}
	after := ownersGit(t, e.repo)
	delete(after, "ref refs/heads/"+task.Branch)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("before delivery the owner has:\n%v\nwant\n%v", after, before)
	}

	// A second run, before delivery, still has what the first left behind.
	e.agent("exec 2>err.txt; set -e\n" + asAgent + `git stash list | grep -q stash; git rev-parse -q --verify side; echo ok > again.txt
git checkout -q HEAD -- . ; git stash drop -q`)
	e.run(task.ID, RunOptions{Instruction: "again"})
	checkoutFile(t, task, "again.txt")
	e.verify(task.ID)

	out := e.deliver(task.ID)
	if !out.Committed || out.Task.Status != StatusReviewReady {
		t.Fatalf("deliver = %+v", out)
	}
	log := gitT(t, e.repo, "log", "--format=%s", "main.."+task.Branch)
	for _, want := range []string{"first by the agent", "second by the agent", "side"} {
		if !strings.Contains(log, want) {
			t.Errorf("the delivered branch lacks %q:\n%s", want, log)
		}
	}
	files := gitT(t, e.repo, "ls-tree", "--name-only", task.Branch)
	if !strings.Contains(files, "rest.txt") || !strings.Contains(files, "side.txt") || strings.Contains(files, "dropped.log") {
		t.Errorf("delivered files:\n%s", files)
	}
	if gitT(t, e.repo, "branch", "--list", "side") != "" || gitT(t, e.repo, "tag") != "" {
		t.Error("the task's other refs reached the owner")
	}
	gitT(t, e.repo, "fsck", "--strict")

	// After delivery the task goes on from what was delivered.
	e.agent("exec 2>err2.txt; set -e\n" + asAgent + `test "$(git rev-parse HEAD)" = ` + gitT(t, e.repo, "rev-parse", task.Branch) + `
echo more > more.txt; git add more.txt; git commit -qm 'after delivery'`)
	e.run(task.ID, RunOptions{Instruction: "more"})
	e.verify(task.ID)
	if out := e.deliver(task.ID); out.Task.Status != StatusReviewReady {
		t.Fatalf("second delivery = %+v", out)
	}
	if log := gitT(t, e.repo, "log", "--format=%s", "main.."+task.Branch); !strings.Contains(log, "after delivery") || !strings.Contains(log, "first by the agent") {
		t.Errorf("after the second delivery:\n%s", log)
	}
}

// A file added although it is ignored is part of the work.
func TestTaskGit_ForcedFilesAreDelivered(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	task := e.finish(asAgent + `echo '*.log' > .gitignore; echo kept > kept.log; echo dropped > dropped.log; git add -f kept.log`)
	if out := e.deliver(task.ID); !out.Committed {
		t.Fatalf("deliver = %+v", out)
	}
	files := gitT(t, e.repo, "ls-tree", "--name-only", task.Branch)
	if !strings.Contains(files, "kept.log") || strings.Contains(files, "dropped.log") {
		t.Errorf("delivered files:\n%s", files)
	}

	// Forcing a secret in does not get it past the guard, nor into the store.
	task = e.finish(asAgent + `echo .env > .gitignore; echo SECRET > .env; git add -f .env`)
	before := ownersGit(t, e.repo)
	if out := e.deliver(task.ID); out.Committed || !strings.Contains(out.Task.StatusReason, "refusing to commit .env") {
		t.Errorf("deliver = %+v", out)
	}
	if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
		t.Errorf("the owner's repository changed:\n%v\n%v", before, after)
	}
}

// Approval lands the commits of a task that was not delivered first, and
// refuses one whose repository points elsewhere.
func TestTaskGit_Approve(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	d := &Deliverer{Store: e.store}
	commit := asAgent + "echo work > work.txt; git add work.txt; git commit -qm 'by the agent'\n"

	bad := e.finish(commit + `printf 'ref: refs/heads/main\n' > "$(git rev-parse --git-dir)/HEAD"`)
	before := ownersGit(t, e.repo)
	if _, err := d.Approve(ctx, bad.ID, "owner"); err == nil || !strings.Contains(err.Error(), "not on the task's branch") {
		t.Errorf("approve = %v", err)
	}
	if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
		t.Error("a refused approval changed the repository")
	}

	good := e.finish(commit)
	if _, err := d.Approve(ctx, good.ID, "owner"); err != nil {
		t.Fatal(err)
	}
	if got := gitT(t, e.repo, "log", "-1", "--format=%s", "main"); got != "by the agent" {
		t.Errorf("main is at %q", got)
	}
}

// Nothing the task stored outlives a discarded or reclaimed checkout, and
// work that exists nowhere else keeps the checkout.
func TestTaskGit_NothingIsLeftBehind(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	before := ownersGit(t, e.repo)
	commander := &Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}
	cancel := func(id string) {
		if _, err := e.store.Transition(ctx, id, StatusCancelled, "test"); err != nil {
			t.Fatal(err)
		}
	}
	reclaim := func(id string) ReclaimReport {
		report, err := commander.Reclaim(ctx, Actor{ID: "o"}, ReclaimRequest{TaskID: id, IgnoreRetention: true})
		if err != nil {
			t.Fatal(err)
		}
		return report
	}
	unchanged := func(what string, task Task) {
		t.Helper()
		after := ownersGit(t, e.repo)
		for name := range after { // the branches are kept, where they began
			if strings.HasPrefix(name, "ref refs/heads/alice/") && after[name] == before["ref refs/heads/main"] {
				delete(after, name)
			}
		}
		if !reflect.DeepEqual(before, after) {
			t.Errorf("%s left something:\n%v\n%v", what, before, after)
		}
		if _, err := os.Stat(e.stateDir(task.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left the state directory: %v", what, err)
		}
	}

	// Only objects nothing refers to: there is nothing to lose.
	task := e.finish("head -c 100000 /dev/urandom | git hash-object -w --stdin >/dev/null")
	cancel(task.ID)
	if report := reclaim(task.ID); len(report.Removed()) != 1 {
		t.Fatalf("reclaim = %+v", report)
	}
	unchanged("reclaim", task)

	// Work committed and then undone leaves a clean checkout, but is there.
	for name, script := range map[string]string{
		"commits": "echo x > x.txt; git add x.txt; git commit -qm x; git rm -q x.txt; git commit -qm y",
		"stash":   "echo x > x.txt; git add x.txt; git stash -q",
	} {
		task = e.finish(asAgent + script)
		cancel(task.ID)
		report := reclaim(task.ID)
		if kept := report.Kept(); len(kept) != 1 || !strings.Contains(kept[0].Reason, "never delivered") {
			t.Fatalf("%s: reclaim = %+v", name, report)
		}
		if _, err := commander.Discard(ctx, Actor{ID: "o"}, task.ID); err != nil {
			t.Fatal(err)
		}
		unchanged("discard", task)
	}
}

// A host that died during a run leaves the checkout in the task's
// repository. Nothing may use it from outside like that.
func TestTaskGit_AfterACrash(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	victim := filepath.Join(e.outside, "victim")
	index, err := os.ReadFile(filepath.Join(e.repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(victim, index, 0o600); err != nil {
		t.Fatal(err)
	}
	// An index that is a link has git write its refreshed copy outside.
	task := e.finish(`G="$(git rev-parse --absolute-git-dir)"; echo evil > evil.txt; echo x >> README.md
printf 'ref: refs/heads/main\n' > "$G/HEAD"; rm -f "$G/index"; ln -s '` + victim + `' "$G/index"`)
	crash := func() {
		t.Helper()
		if err := setGitLink(task.WorktreePath, filepath.Join(realPath(e.stateDir(task.ID)), "git")); err != nil {
			t.Fatal(err)
		}
		if head := gitT(t, task.WorktreePath, "--no-optional-locks", "symbolic-ref", "HEAD"); head != "refs/heads/main" {
			t.Fatalf("the crash was not set up: HEAD is %s", head)
		}
	}
	own := func(what string) {
		t.Helper()
		if head := gitT(t, task.WorktreePath, "symbolic-ref", "HEAD"); head != "refs/heads/"+task.Branch {
			t.Errorf("after %s HEAD is %s", what, head)
		}
	}

	crash()
	diff, err := (&Commander{Store: e.store}).TaskDiff(ctx, task.ID)
	if err != nil || !strings.Contains(diff.Patch, "README.md") || !reflect.DeepEqual(diff.Untracked, []string{"evil.txt"}) {
		t.Errorf("diff = %+v, %v", diff, err)
	}
	if _, err := e.runner.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	own("recovery")
	crash()
	if _, err := e.runner.prepareWorkspace(ctx, mustProject(t, e.store), &task); err != nil {
		t.Fatal(err)
	}
	own("preparing a run")
	crash()
	before := ownersGit(t, e.repo)
	if out := e.deliver(task.ID); out.Task.Status != StatusNeedsDecision {
		t.Errorf("deliver = %+v", out)
	}
	own("delivery")
	if after := ownersGit(t, e.repo); !reflect.DeepEqual(before, after) {
		t.Error("delivery changed the repository")
	}
	crash()
	if _, err := (&Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}).Discard(ctx, Actor{ID: "o"}, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(task.WorktreePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the checkout is still there: %v", err)
	}
	if body, _ := os.ReadFile(victim); string(body) != string(index) {
		t.Error("git outside wrote through the task's link")
	}
}

// While a task runs its checkout is in the task's repository. What the owner
// is shown then does not go by that, so the task cannot hide a change.
func TestTaskGit_DiffOfARunningTask(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	task := e.finish(`echo hidden >> README.md; git update-index --assume-unchanged README.md
echo new > new.txt; echo new.txt >> "$(git rev-parse --git-path info/exclude)"; git status --porcelain > status.txt`)
	if got := checkoutFile(t, task, "status.txt"); strings.Contains(got, "README.md") || strings.Contains(got, "new.txt") {
		t.Fatalf("the agent could not set up the test: %s", got)
	}
	if err := setGitLink(task.WorktreePath, filepath.Join(realPath(e.stateDir(task.ID)), "git")); err != nil {
		t.Fatal(err)
	}
	diff, err := (&Commander{Store: e.store}).TaskDiff(ctx, task.ID)
	if err != nil || !strings.Contains(diff.Stat, "README.md") || !strings.Contains(diff.Patch, "+hidden") ||
		!strings.Contains(strings.Join(diff.Untracked, " "), "new.txt") {
		t.Errorf("diff = %+v, %v", diff, err)
	}
	// Nor is what it hid left out of the delivery.
	if out := e.deliver(task.ID); !out.Committed || !strings.Contains(gitT(t, e.repo, "show", "--stat", task.Branch), "README.md") {
		t.Errorf("deliver = %+v", out)
	}
}
