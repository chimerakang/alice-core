package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chimerakang/alice-core/worktree"
)

const day = 24 * time.Hour

type reclaimEnv struct {
	*runnerEnv
	offset    time.Duration // how far the store's clock is ahead
	reclaimer *Reclaimer
}

func newReclaimEnv(t *testing.T) *reclaimEnv {
	t.Helper()
	e := &reclaimEnv{runnerEnv: newRunnerEnv(t)}
	e.store.now = func() time.Time { return time.Now().Add(e.offset) }
	e.reclaimer = &Reclaimer{Store: e.store, Runner: e.runner}
	e.script(lineInit, lineResultOK)
	return e
}

// worked runs a task's agent, commits a file on its branch and walks the
// task on from verifying.
func (e *reclaimEnv) worked(path ...Status) Task {
	e.t.Helper()
	task := e.run(e.task(NewTask{}).ID, RunOptions{}).Task
	e.write(task, "work.txt", "work\n")
	gitT(e.t, task.WorktreePath, "add", "-A")
	gitT(e.t, task.WorktreePath, "commit", "-q", "-m", "work")
	if len(path) > 0 {
		task = walk(e.t, e.store, task.ID, path...)
	}
	return task
}

func (e *reclaimEnv) write(task Task, name, content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(task.WorktreePath, name), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// interrupted leaves a failed task with the half-made checkout of a killed
// `git worktree add`: locked by git, no index, one file missing and one cut
// short. The task recorded nothing.
func (e *reclaimEnv) interrupted() (task Task, path, branch string) {
	e.t.Helper()
	for name, content := range map[string]string{"a.txt": "first\n", "b.txt": "second file\n"} {
		if err := os.WriteFile(filepath.Join(e.repo, name), []byte(content), 0o644); err != nil {
			e.t.Fatal(err)
		}
	}
	gitT(e.t, e.repo, "add", "-A")
	gitT(e.t, e.repo, "commit", "-q", "-m", "more files")

	task = e.task(NewTask{})
	path, _ = e.runner.Worktrees.Path(task.ProjectID, task.ID)
	branch = "alice/" + task.ID
	gitT(e.t, e.repo, "worktree", "add", "-q", "-b", branch, path)
	gitT(e.t, e.repo, "worktree", "lock", "--reason", "initializing", path)
	if err := os.Remove(gitT(e.t, path, "rev-parse", "--path-format=absolute", "--git-path", "index")); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(path, "a.txt")); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "b.txt"), []byte("second"), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return walk(e.t, e.store, task.ID, StatusRunning, StatusFailed), path, branch
}

// one makes a pass over a single task and returns its only item.
func (e *reclaimEnv) one(taskID string) ReclaimItem {
	e.t.Helper()
	report, err := e.reclaimer.Reclaim(ctx, ReclaimRequest{TaskID: taskID})
	if err != nil || len(report.Problems) != 0 || len(report.Items) != 1 {
		e.t.Fatalf("Reclaim = %+v, %v; want one item", report, err)
	}
	return report.Items[0]
}

func (e *reclaimEnv) wantKept(task Task, reason string) {
	e.t.Helper()
	path, _ := e.runner.Worktrees.Path(task.ProjectID, task.ID)
	item := e.one(task.ID)
	if item.Action != ReclaimKept || !strings.Contains(item.Reason, reason) {
		e.t.Fatalf("item = %+v, want it kept because %q", item, reason)
	}
	if item.SizeBytes <= 0 {
		e.t.Errorf("size = %d, want it measured", item.SizeBytes)
	}
	if !onDisk(path) {
		e.t.Fatal("a kept checkout was removed")
	}
}

func onDisk(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func registered(t *testing.T, repo, taskID string) bool {
	t.Helper()
	return strings.Contains(gitT(t, repo, "worktree", "list"), taskID)
}

func TestReclaim_RemovesAfterRetentionAndKeepsTheBranch(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusReviewReady, StatusDone)
	head := gitT(t, task.WorktreePath, "rev-parse", "HEAD")

	e.offset = DefaultRetainLocalOnly - time.Hour
	if item := e.one(task.ID); item.Action != ReclaimWaiting || item.DueAt == nil || !onDisk(task.WorktreePath) {
		t.Fatalf("before the period ends: %+v", item)
	}

	e.offset = DefaultRetainLocalOnly + time.Hour
	item := e.one(task.ID)
	if item.Action != ReclaimRemoved || item.SizeBytes <= 0 {
		t.Fatalf("item = %+v, want it removed", item)
	}
	if onDisk(task.WorktreePath) || registered(t, e.repo, task.ID) {
		t.Fatal("the checkout or git's record of it is still there")
	}
	if got := gitT(t, e.repo, "rev-parse", task.Branch); got != head {
		t.Fatalf("branch is at %s, want %s", got, head)
	}
	if ev := e.eventPayloads(task.ID, EventWorktreeReclaimed); len(ev) != 1 || ev[0]["commit"] != head || ev[0]["by"] != "system" {
		t.Fatalf("event = %v", ev)
	}
	// The committed work can still be read.
	diff, err := (&Commander{Store: e.store}).TaskDiff(ctx, task.ID)
	if err != nil || !strings.Contains(diff.Patch, "work.txt") {
		t.Fatalf("TaskDiff = %+v, %v", diff, err)
	}
}

func TestReclaimPolicy_Retention(t *testing.T) {
	set := ReclaimPolicy{Done: 1 * day, LocalOnlyDone: 2 * day, Cancelled: 3 * day, Failed: 4 * day}
	for _, tc := range []struct {
		status  Status
		trust   TrustMode
		def     time.Duration
		changed time.Duration
	}{
		{StatusDone, TrustDirectPR, 7 * day, 1 * day},
		{StatusDone, TrustLocalOnly, 14 * day, 2 * day},
		{StatusCancelled, TrustLocalOnly, 14 * day, 3 * day},
		{StatusFailed, TrustDirectPR, 14 * day, 4 * day},
	} {
		task := Task{Status: tc.status, TrustMode: tc.trust}
		if got, never := (ReclaimPolicy{}).retention(task); got != tc.def || never {
			t.Errorf("%s/%s default = %v, %v", tc.status, tc.trust, got, never)
		}
		if got, never := set.retention(task); got != tc.changed || never {
			t.Errorf("%s/%s configured = %v, %v", tc.status, tc.trust, got, never)
		}
	}
	if _, never := (ReclaimPolicy{Failed: -1}).retention(Task{Status: StatusFailed}); !never {
		t.Error("a negative period must mean never")
	}
	for _, s := range AllStatuses {
		if _, never := set.retention(Task{Status: s}); never == s.IsTerminal() {
			t.Errorf("%s: never = %v", s, never)
		}
	}
}

func TestReclaim_NeverByPolicy(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusFailed)
	e.reclaimer.Policy.Failed = -1
	e.offset = 1000 * day
	if item := e.one(task.ID); item.Action != ReclaimWaiting || item.DueAt != nil || !onDisk(task.WorktreePath) {
		t.Fatalf("item = %+v", item)
	}
}

func TestReclaim_KeepsUncommittedAndUntrackedWork(t *testing.T) {
	for name, file := range map[string]string{"untracked": "notes.txt", "modified": "work.txt"} {
		t.Run(name, func(t *testing.T) {
			e := newReclaimEnv(t)
			task := e.worked(StatusCancelled)
			e.write(task, file, "not committed\n")
			e.offset = 30 * day
			e.wantKept(task, "1 uncommitted or untracked change")
			e.wantKept(task, "1 uncommitted or untracked change")
			if ev := e.eventPayloads(task.ID, EventWorktreeKept); len(ev) != 1 || !strings.Contains(ev[0]["reason"].(string), "uncommitted") {
				t.Fatalf("kept events = %v, want the reason recorded once", ev)
			}
		})
	}
}

func TestReclaim_IgnoredFilesDoNotCount(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusCancelled)
	e.write(task, ".gitignore", "build.out\n")
	gitT(t, task.WorktreePath, "add", "-A")
	gitT(t, task.WorktreePath, "commit", "-q", "-m", "ignore")
	e.write(task, "build.out", "artifact")
	e.offset = 30 * day
	if item := e.one(task.ID); item.Action != ReclaimRemoved {
		t.Fatalf("item = %+v", item)
	}
}

func TestReclaim_CommitMustExistElsewhere(t *testing.T) {
	// orphaned detaches the checkout and deletes the task's branch, leaving
	// the checkout's HEAD as the only thing that names the commit.
	orphaned := func(e *reclaimEnv) (Task, string) {
		task := e.worked(StatusCancelled)
		head := gitT(e.t, task.WorktreePath, "rev-parse", "HEAD")
		gitT(e.t, task.WorktreePath, "checkout", "-q", "--detach")
		gitT(e.t, e.repo, "branch", "-D", task.Branch)
		e.offset = 30 * day
		return task, head
	}
	t.Run("nowhere", func(t *testing.T) {
		e := newReclaimEnv(t)
		task, _ := orphaned(e)
		e.wantKept(task, "on no branch and no remote")
	})
	t.Run("branch deleted under the checkout", func(t *testing.T) {
		e := newReclaimEnv(t)
		task := e.worked(StatusCancelled)
		gitT(t, e.repo, "update-ref", "-d", "refs/heads/"+task.Branch)
		e.offset = 30 * day
		e.wantKept(task, "no longer exists")
	})
	for name, ref := range map[string]string{"another branch": "refs/heads/merged", "a remote": "refs/remotes/origin/merged"} {
		t.Run(name, func(t *testing.T) {
			e := newReclaimEnv(t)
			task, head := orphaned(e)
			gitT(t, e.repo, "update-ref", ref, head)
			if item := e.one(task.ID); item.Action != ReclaimRemoved {
				t.Fatalf("item = %+v", item)
			}
		})
	}
}

func TestReclaim_HalfMadeCheckout(t *testing.T) {
	e := newReclaimEnv(t)
	task, path, branch := e.interrupted()
	if item := e.one(task.ID); item.Action != ReclaimWaiting || !item.Unfinished {
		t.Fatalf("item = %+v, want it recognised and waiting", item)
	}
	e.offset = 30 * day
	if item := e.one(task.ID); item.Action != ReclaimRemoved || !item.Unfinished {
		t.Fatalf("item = %+v, want it removed", item)
	}
	if onDisk(path) || registered(t, e.repo, task.ID) || branchPresent(t, e.repo, branch) {
		t.Fatal("something of the half-made checkout is left")
	}

	// The task can be retried and gets a whole checkout.
	walk(t, e.store, task.ID, StatusQueued)
	res := e.run(task.ID, RunOptions{})
	if res.Outcome != OutcomeFinished || !onDisk(filepath.Join(path, "a.txt")) {
		t.Fatalf("retry = %s (%s)", res.Outcome, res.Reason)
	}
}

func TestReclaim_HalfMadeCheckoutStoppedBeforeItsFiles(t *testing.T) {
	e := newReclaimEnv(t)
	task, path, _ := e.interrupted()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	e.offset = 30 * day
	if item := e.one(task.ID); item.Action != ReclaimRemoved || onDisk(path) || registered(t, e.repo, task.ID) {
		t.Fatalf("item = %+v", item)
	}
}

func TestReclaim_HalfMadeCheckoutHoldingSomethingElse(t *testing.T) {
	for name, file := range map[string]string{"new file": "mine.txt", "edited file": "README.md"} {
		t.Run(name, func(t *testing.T) {
			e := newReclaimEnv(t)
			task, path, branch := e.interrupted()
			if err := os.WriteFile(filepath.Join(path, file), []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
			e.offset = 30 * day
			e.wantKept(task, file)
			if !branchPresent(t, e.repo, branch) {
				t.Error("the branch of a kept checkout was removed")
			}
		})
	}
}

func TestReclaim_KeepsALockedWorktree(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusCancelled)
	gitT(t, e.repo, "worktree", "lock", "--reason", "still looking", task.WorktreePath)
	e.offset = 30 * day
	e.wantKept(task, "locked: still looking")
}

func TestReclaim_LeavesUnfinishedTasksAlone(t *testing.T) {
	for status, path := range map[Status][]Status{
		StatusQueued:        {StatusNeedsDecision, StatusQueued},
		StatusRunning:       {StatusRunning},
		StatusVerifying:     nil,
		StatusReviewReady:   {StatusReviewReady},
		StatusNeedsDecision: {StatusNeedsDecision},
	} {
		t.Run(string(status), func(t *testing.T) {
			e := newReclaimEnv(t)
			task := e.worked(path...)
			e.offset = 1000 * day
			report, err := e.reclaimer.Reclaim(ctx, ReclaimRequest{IgnoreRetention: true})
			if err != nil || !report.Empty() {
				t.Fatalf("report = %+v, %v; want nothing considered", report, err)
			}
			e.wantKept(task, "the task is "+string(status))
		})
	}
}

// A task can be stored as ended while something still works in its checkout.
func TestReclaim_KeepsWhatIsInUse(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusCancelled)
	e.offset = 30 * day

	e.reclaimer.busy = func(id string) bool { return id == task.ID }
	e.wantKept(task, keepBusy)
	e.reclaimer.busy = nil

	run := &activeRun{}
	e.runner.register(task.ID, run)
	e.wantKept(task, keepBusy)
	e.runner.unregister(task.ID, run)

	release, _ := e.runner.tryClaimWorkspace(task.ID)
	e.wantKept(task, keepBusy) // and does not wait
	release()
	if item := e.one(task.ID); item.Action != ReclaimRemoved {
		t.Fatalf("item = %+v", item)
	}
}

// Making a checkout waits for a removal of the same one, and only for that.
func TestClaimWorkspace(t *testing.T) {
	r := &Runner{}
	release, _ := r.tryClaimWorkspace("a")
	other, err := r.claimWorkspace(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	other()

	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := r.claimWorkspace(short, "a"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want it to wait for the holder", err)
	}
	got := make(chan error, 1)
	go func() {
		again, err := r.claimWorkspace(ctx, "a")
		if err == nil {
			again()
		}
		got <- err
	}()
	release()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func TestReclaim_ARetriedTaskGetsItsWorkBack(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusFailed)
	e.offset = 30 * day
	if item := e.one(task.ID); item.Action != ReclaimRemoved {
		t.Fatalf("item = %+v", item)
	}
	walk(t, e.store, task.ID, StatusQueued)
	res := e.run(task.ID, RunOptions{})
	if res.Outcome != OutcomeFinished || res.Task.WorktreePath != task.WorktreePath || !onDisk(filepath.Join(task.WorktreePath, "work.txt")) {
		t.Fatalf("retry = %s (%s), want the branch checked out again", res.Outcome, res.Reason)
	}
}

// Its commit is safe, but a retry would have no branch to start from.
func TestReclaim_KeepsARetryableTaskWithoutItsBranch(t *testing.T) {
	e := newReclaimEnv(t)
	task := e.worked(StatusFailed)
	gitT(t, task.WorktreePath, "checkout", "-q", "-b", "elsewhere")
	gitT(t, e.repo, "branch", "-D", task.Branch)
	e.offset = 30 * day
	e.wantKept(task, "can be retried")
}

func TestReclaim_RecoveryReportsFewerOrphans(t *testing.T) {
	e := newReclaimEnv(t)
	clean := e.worked(StatusReviewReady, StatusDone)
	dirty := e.worked(StatusCancelled)
	e.write(dirty, "notes.txt", "x")
	e.interrupted()
	stray := filepath.Join(e.runner.Worktrees.Root, "app", "feedfacecafe")
	if _, err := worktree.Create(ctx, e.repo, stray, "alice/stray", "main"); err != nil {
		t.Fatal(err)
	}
	e.offset = 30 * day

	before, err := e.runner.Recover(ctx)
	if err != nil || len(before.Orphans) != 4 {
		t.Fatalf("before = %+v, %v", before, err)
	}
	report, err := e.reclaimer.Reclaim(ctx, ReclaimRequest{})
	if err != nil || len(report.Removed()) != 2 || len(report.Kept()) != 2 || report.FreedBytes() <= 0 {
		t.Fatalf("report = %+v, %v", report, err)
	}
	after, err := e.runner.Recover(ctx)
	if err != nil || len(after.Orphans) != 2 {
		t.Fatalf("after = %+v, %v", after, err)
	}
	want := map[string]string{dirty.ID: "uncommitted", "feedfacecafe": keepNoTask}
	for _, o := range after.Orphans {
		if want[o.TaskID] == "" || !strings.Contains(o.KeepReason, want[o.TaskID]) || o.SizeBytes <= 0 {
			t.Errorf("orphan = %+v", o)
		}
	}
	if onDisk(clean.WorktreePath) {
		t.Error("the clean checkout is still there")
	}
}

func TestCommander_PreviewAndReclaim(t *testing.T) {
	e := newReclaimEnv(t)
	c := &Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}
	first := e.worked(StatusReviewReady, StatusDone)
	second := e.worked(StatusCancelled)

	now := ReclaimRequest{ProjectID: "app", IgnoreRetention: true}
	preview, err := c.PreviewReclaim(ctx, now)
	if err != nil || !preview.Preview || len(preview.Removed()) != 2 || preview.Items[0].Action != ReclaimWouldRemove {
		t.Fatalf("preview = %+v, %v", preview, err)
	}
	if !onDisk(first.WorktreePath) || !onDisk(second.WorktreePath) || len(e.eventPayloads(first.ID, EventWorktreeReclaimed)) != 0 {
		t.Fatal("a preview changed something")
	}

	// Without the waiver the retention period holds for a request by hand.
	report, err := c.Reclaim(ctx, owner, ReclaimRequest{TaskID: first.ID})
	if err != nil || len(report.Removed()) != 0 || !onDisk(first.WorktreePath) {
		t.Fatalf("report = %+v, %v", report, err)
	}
	// By task: only that one.
	report, err = c.Reclaim(ctx, owner, ReclaimRequest{TaskID: first.ID, IgnoreRetention: true})
	if err != nil || len(report.Removed()) != 1 || onDisk(first.WorktreePath) || !onDisk(second.WorktreePath) {
		t.Fatalf("report = %+v, %v", report, err)
	}
	// By project: the rest.
	if report, err = c.Reclaim(ctx, owner, now); err != nil || len(report.Removed()) != 1 || onDisk(second.WorktreePath) {
		t.Fatalf("report = %+v, %v", report, err)
	}
	if ev := e.eventPayloads(first.ID, EventWorktreeReclaimed); len(ev) != 1 || ev[0]["by"] != owner.ID {
		t.Fatalf("event = %v", ev)
	}
	entries, _ := c.Audit(ctx, AuditFilter{})
	if len(entries) != 3 || entries[0].Command != CmdReclaim || !strings.Contains(entries[0].Detail, "removed 1") {
		t.Fatalf("audit = %+v", entries)
	}

	if _, err := c.Reclaim(ctx, Actor{}, now); !errors.Is(err, ErrNoActor) {
		t.Errorf("err = %v, want ErrNoActor", err)
	}
	if _, err := c.PreviewReclaim(ctx, ReclaimRequest{TaskID: "nope"}); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("err = %v, want ErrTaskNotFound", err)
	}
	if _, err := c.PreviewReclaim(ctx, ReclaimRequest{ProjectID: "nope"}); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("err = %v, want ErrProjectNotFound", err)
	}
}

func TestScheduler_ReclaimsOnlyWhenAutomatic(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		e := newReclaimEnv(t)
		task := e.worked(StatusReviewReady, StatusDone)
		e.offset = 30 * day
		reports := make(chan ReclaimReport, 1)
		sched := &Scheduler{Store: e.store, Runner: e.runner, Reclaimer: &Reclaimer{
			Policy:    ReclaimPolicy{Automatic: automatic},
			OnReclaim: func(r ReclaimReport) { reports <- r },
		}}
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- sched.Run(runCtx) }()
		if automatic {
			select {
			case r := <-reports:
				if len(r.Removed()) != 1 {
					t.Errorf("report = %+v", r)
				}
			case <-time.After(20 * time.Second):
				t.Error("no automatic pass was made")
			}
		} else {
			time.Sleep(300 * time.Millisecond)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if onDisk(task.WorktreePath) == automatic {
			t.Errorf("automatic = %v: checkout on disk = %v", automatic, !automatic)
		}
	}
}

// dirForge remembers where the forge was asked from.
type dirForge struct {
	fakeForge
	dirs []string
}

func (f *dirForge) MergePullRequest(ctx context.Context, dir string, number int) error {
	f.dirs = append(f.dirs, dir)
	return f.fakeForge.MergePullRequest(ctx, dir, number)
}

func (f *dirForge) PullRequestChecks(ctx context.Context, dir string, number int) ([]Check, error) {
	f.dirs = append(f.dirs, dir)
	return f.fakeForge.PullRequestChecks(ctx, dir, number)
}

// A direct-pr task is done once its pull request is open. Merging it later
// must not depend on the checkout still being there.
func TestMerge_AfterTheCheckoutWasReclaimed(t *testing.T) {
	e := newReclaimEnv(t)
	if _, err := e.store.db.Exec(`UPDATE fleet_projects SET trust_mode = 'direct-pr'`); err != nil {
		t.Fatal(err)
	}
	task := e.worked(StatusReviewReady, StatusDone)
	if err := e.store.SetPullRequest(ctx, task.ID, "https://example.test/pull/7", 7); err != nil {
		t.Fatal(err)
	}
	e.offset = 8 * day
	if item := e.one(task.ID); item.Action != ReclaimRemoved {
		t.Fatalf("item = %+v", item)
	}
	forge := &dirForge{}
	if _, err := (&Deliverer{Store: e.store, Forge: forge}).Merge(ctx, task.ID, "ck"); err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if len(forge.dirs) != 2 || forge.dirs[0] != e.repo || forge.dirs[1] != e.repo {
		t.Fatalf("forge was asked from %v, want the project's repository", forge.dirs)
	}
}
