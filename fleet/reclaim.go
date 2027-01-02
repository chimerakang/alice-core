package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/process"
	"github.com/chimerakang/alice-core/worktree"
)

// ReclaimPolicy says when the checkouts of finished tasks may be removed.
// For each period, zero uses the default and a negative value means never.
type ReclaimPolicy struct {
	// Automatic makes Scheduler.Run reclaim periodically. Off by default:
	// the embedding application decides whether anything is removed without
	// being asked for. Commander.Reclaim works either way.
	Automatic bool
	// Interval is the time between automatic passes.
	Interval time.Duration
	// Done is how long a finished task's checkout is kept.
	Done time.Duration
	// LocalOnlyDone replaces Done for tasks in local-only mode. Their work
	// was never pushed by the fleet, and the checkout is one of the few
	// places to look at it. An application that goes on checking whether
	// the owner has pushed should keep the checkout as long as it checks.
	LocalOnlyDone time.Duration
	// Cancelled is how long a cancelled task's checkout is kept.
	Cancelled time.Duration
	// Failed is how long a failed task's checkout is kept.
	Failed time.Duration
}

// ReclaimPolicy defaults.
const (
	DefaultReclaimInterval = 6 * time.Hour
	DefaultRetainDone      = 7 * 24 * time.Hour
	DefaultRetainLocalOnly = 14 * 24 * time.Hour
	DefaultRetainCancelled = 14 * 24 * time.Hour
	DefaultRetainFailed    = 14 * 24 * time.Hour
)

// retention is how long a task's checkout is kept after the task ended;
// never is true when it is not to be removed automatically at all.
func (p ReclaimPolicy) retention(task Task) (keep time.Duration, never bool) {
	def := time.Duration(0)
	switch {
	case task.Status == StatusDone && task.TrustMode == TrustLocalOnly:
		keep, def = p.LocalOnlyDone, DefaultRetainLocalOnly
	case task.Status == StatusDone:
		keep, def = p.Done, DefaultRetainDone
	case task.Status == StatusCancelled:
		keep, def = p.Cancelled, DefaultRetainCancelled
	case task.Status == StatusFailed:
		keep, def = p.Failed, DefaultRetainFailed
	default:
		return 0, true
	}
	if keep == 0 {
		keep = def
	}
	return keep, keep < 0
}

// Reclaimer removes the checkouts of tasks that have ended, once their
// retention period is over and only when nothing would be lost:
//
//   - the task is done, cancelled or failed, and nothing is working on it;
//   - the checkout has no uncommitted or untracked changes (ignored files,
//     such as build output, do not count and are removed with it);
//   - its commit is on a branch, the task's own included, or on a
//     remote-tracking branch;
//   - a task that can still be retried has its branch to start from again.
//
// A checkout that an interrupted `git worktree add` left half-made is
// recognised by git's own lock and removed too, when every file in it is one
// git was writing.
//
// Whatever does not meet these conditions, or cannot be checked, is kept and
// reported with the reason and its size. A directory that no task of the
// project accounts for is always kept.
//
// Only the checkout goes. The task's branch stays, so the work can still be
// read, and a retried task gets a new checkout of it. The one exception is a
// task that never recorded a branch: the branch its interrupted checkout
// created holds no commit, would block a retry, and is removed with it.
type Reclaimer struct {
	// Store holds the tasks. Taken from the Scheduler when nil.
	Store *Store
	// Runner knows where checkouts live and which tasks are running. Taken
	// from the Scheduler when nil.
	Runner *Runner
	// Policy holds the retention periods.
	Policy ReclaimPolicy
	// OnReclaim, when set, receives the report of every automatic pass that
	// found a checkout or a problem.
	OnReclaim func(ReclaimReport)

	// busy reports tasks a scheduler is still working on.
	busy func(taskID string) bool
}

// Event types written by the Reclaimer.
const (
	// EventWorktreeReclaimed: the task's checkout was removed.
	EventWorktreeReclaimed = "worktree.reclaimed"
	// EventWorktreeKept: the task's checkout was due for removal and was
	// kept. Recorded again only when the reason changes.
	EventWorktreeKept = "worktree.kept"
)

// ReclaimAction is what was decided about one checkout.
type ReclaimAction string

const (
	// ReclaimRemoved: the checkout was removed.
	ReclaimRemoved ReclaimAction = "removed"
	// ReclaimWouldRemove: a preview found that it can be removed now.
	ReclaimWouldRemove ReclaimAction = "would_remove"
	// ReclaimWaiting: it can be removed once its retention period is over.
	ReclaimWaiting ReclaimAction = "waiting"
	// ReclaimKept: it is not safe to remove; Reason says why.
	ReclaimKept ReclaimAction = "kept"
)

// ReclaimItem is one checkout a pass looked at.
type ReclaimItem struct {
	ProjectID string
	// TaskID is the task the path names, whether or not such a task exists.
	TaskID string
	// TaskStatus is that task's status, or "" when there is no such task.
	TaskStatus Status
	Path       string
	// Branch is the branch checked out there, if any.
	Branch string
	Action ReclaimAction
	// Reason explains a checkout that was kept or is waiting.
	Reason string
	// DueAt is when the retention period ends. It is nil when there is no
	// task to count from, or the policy is to keep the checkout for good.
	DueAt *time.Time
	// Unfinished marks a checkout whose creation was interrupted.
	Unfinished bool
	// SizeBytes is the size of the files in it, or -1 when unknown.
	SizeBytes int64
}

// ReclaimRequest narrows a pass. The zero value is the whole fleet.
type ReclaimRequest struct {
	// ProjectID restricts the pass to one project.
	ProjectID string
	// TaskID restricts the pass to one task. A checkout that belongs to an
	// unfinished task is then reported as kept instead of left out.
	TaskID string
	// IgnoreRetention acts on checkouts whose retention period has not
	// ended. Every other condition still holds.
	IgnoreRetention bool
}

// ReclaimReport is what a pass found and did.
type ReclaimReport struct {
	// Preview is true when nothing was changed.
	Preview bool
	// Items are the checkouts of finished tasks and those without a task,
	// by project and then path.
	Items []ReclaimItem
	// Problems are things that could not be read. They do not stop a pass.
	Problems []string
}

// Empty reports whether the pass found nothing at all.
func (r ReclaimReport) Empty() bool { return len(r.Items) == 0 && len(r.Problems) == 0 }

// Removed returns the checkouts that were removed or, in a preview, would be.
func (r ReclaimReport) Removed() []ReclaimItem {
	return r.with(ReclaimRemoved, ReclaimWouldRemove)
}

// Kept returns the checkouts that are not safe to remove.
func (r ReclaimReport) Kept() []ReclaimItem { return r.with(ReclaimKept) }

// FreedBytes is the size of what Removed returns, as far as it is known.
func (r ReclaimReport) FreedBytes() int64 {
	var total int64
	for _, item := range r.Removed() {
		total += max(item.SizeBytes, 0)
	}
	return total
}

func (r ReclaimReport) with(actions ...ReclaimAction) []ReclaimItem {
	var out []ReclaimItem
	for _, item := range r.Items {
		for _, action := range actions {
			if item.Action == action {
				out = append(out, item)
			}
		}
	}
	return out
}

// reclaimedBySystem names the automatic passes in task events.
const reclaimedBySystem = "system"

// Run reclaims until ctx is cancelled: one pass at once, then one every
// Policy.Interval. Scheduler.Run calls it when the policy is Automatic.
func (r *Reclaimer) Run(ctx context.Context) error {
	if err := r.ready(); err != nil {
		return err
	}
	interval := r.Policy.Interval
	if interval <= 0 {
		interval = DefaultReclaimInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		report, err := r.Reclaim(ctx, ReclaimRequest{})
		if err != nil && ctx.Err() == nil {
			report.Problems = append(report.Problems, err.Error())
		}
		if r.OnReclaim != nil && !report.Empty() {
			r.OnReclaim(report)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Reclaim makes one pass and removes what may be removed.
func (r *Reclaimer) Reclaim(ctx context.Context, req ReclaimRequest) (ReclaimReport, error) {
	return r.reclaim(ctx, req, reclaimedBySystem)
}

// Preview reports what Reclaim would do and changes nothing.
func (r *Reclaimer) Preview(ctx context.Context, req ReclaimRequest) (ReclaimReport, error) {
	return r.pass(ctx, req, "", true)
}

func (r *Reclaimer) reclaim(ctx context.Context, req ReclaimRequest, by string) (ReclaimReport, error) {
	return r.pass(ctx, req, by, false)
}

func (r *Reclaimer) ready() error {
	if r.Store == nil || r.Runner == nil {
		return errors.New("fleet: Reclaimer needs a Store and a Runner")
	}
	return nil
}

func (r *Reclaimer) pass(ctx context.Context, req ReclaimRequest, by string, preview bool) (ReclaimReport, error) {
	report := ReclaimReport{Preview: preview}
	if err := r.ready(); err != nil {
		return report, err
	}
	if req.TaskID != "" {
		task, err := r.Store.GetTask(ctx, req.TaskID)
		if err != nil {
			return report, err
		}
		if req.ProjectID != "" && req.ProjectID != task.ProjectID {
			return report, fmt.Errorf("%w: %s in project %s", ErrTaskNotFound, req.TaskID, req.ProjectID)
		}
		req.ProjectID = task.ProjectID
	}
	var projects []Project
	if req.ProjectID != "" {
		project, err := r.Store.GetProject(ctx, req.ProjectID)
		if err != nil {
			return report, err
		}
		projects = []Project{project}
	} else {
		var err error
		if projects, err = r.Store.ListProjects(ctx); err != nil {
			return report, err
		}
	}
	root := strings.TrimSpace(r.Runner.Worktrees.Root)
	if root == "" {
		return report, nil
	}

	for _, project := range projects {
		checkouts, problems := listCheckouts(ctx, root, project)
		report.Problems = append(report.Problems, problems...)
		for _, c := range checkouts {
			if req.TaskID != "" && c.taskID != req.TaskID {
				continue
			}
			if err := ctx.Err(); err != nil {
				return report, err
			}
			item, listed, err := r.consider(ctx, project, c, req, by, preview)
			if err != nil {
				report.Problems = append(report.Problems, fmt.Sprintf("checkout %s: %v", c.path, err))
				continue
			}
			if listed {
				report.Items = append(report.Items, item)
			}
		}
	}
	return report, nil
}

// Reasons for keeping a checkout that do not depend on what is in it.
const (
	keepNoTask = "no task of this project accounts for it"
	keepBusy   = "the task is being worked on"
)

// consider decides about one checkout and, unless it is a preview, acts.
// listed is false for a checkout that an unfinished task owns.
func (r *Reclaimer) consider(ctx context.Context, project Project, c checkout, req ReclaimRequest, by string, preview bool) (item ReclaimItem, listed bool, err error) {
	item = ReclaimItem{
		ProjectID: project.ID, TaskID: c.taskID, Path: c.path, Branch: c.worktree.Branch,
		Unfinished: c.worktree.Initializing(), Action: ReclaimKept, SizeBytes: -1,
	}
	keep := func(reason string) (ReclaimItem, bool, error) {
		item.Action, item.Reason = ReclaimKept, reason
		if item.SizeBytes < 0 {
			item.SizeBytes = dirSize(ctx, c.path)
		}
		return item, true, nil
	}

	if !preview {
		// From here until release no run can make or reuse this checkout,
		// so what is read about the task below holds while it is removed.
		release, _ := r.Runner.tryClaimWorkspace(c.taskID)
		if release == nil {
			return keep(keepBusy)
		}
		defer release()
	}
	task, err := r.Store.GetTask(ctx, c.taskID)
	if errors.Is(err, ErrTaskNotFound) || (err == nil && task.ProjectID != project.ID) {
		return keep(keepNoTask)
	}
	if err != nil {
		return item, false, err
	}
	item.TaskStatus = task.Status
	if !task.Status.IsTerminal() {
		if req.TaskID == "" {
			return item, false, nil
		}
		return keep("the task is " + string(task.Status))
	}
	if r.Runner.Running(task.ID) || (r.busy != nil && r.busy(task.ID)) {
		return keep(keepBusy)
	}

	ended := task.UpdatedAt
	if task.FinishedAt != nil {
		ended = *task.FinishedAt
	}
	retain, never := r.Policy.retention(task)
	if !never {
		due := ended.Add(retain)
		item.DueAt = &due
	}
	due := req.IgnoreRetention || (!never && !r.Store.now().Before(*item.DueAt))

	if !preview {
		// What cannot be put right here is found by the checks below.
		_, _, _ = restoreGitLink(ctx, project.RepoPath, c.path)
	}
	if reason := r.Store.whyKeep(ctx, project, task, c); reason != "" {
		if ctx.Err() != nil {
			return item, false, ctx.Err() // the checks were cut short, not failed
		}
		item, listed, err = keep(reason)
		if due && !preview {
			r.noteKept(ctx, task, item)
		}
		return item, listed, err
	}
	item.SizeBytes = dirSize(ctx, c.path)
	switch {
	case !due && never:
		item.Action, item.Reason = ReclaimWaiting, "the policy keeps checkouts of "+string(task.Status)+" tasks"
		return item, true, nil
	case !due:
		item.Action, item.Reason = ReclaimWaiting, "retention period has not ended"
		return item, true, nil
	case preview:
		item.Action = ReclaimWouldRemove
		return item, true, nil
	}

	// Once begun, a removal is finished even if the host is shutting down:
	// half a checkout looks like one whose files someone deleted.
	recCtx := context.WithoutCancel(ctx)
	if err := removeCheckout(recCtx, project, task, c); err != nil {
		item, listed, _ = keep("could not be removed: " + err.Error())
		r.noteKept(recCtx, task, item)
		return item, listed, nil
	}
	item.Action = ReclaimRemoved
	event := map[string]any{
		"path": c.path, "branch": c.worktree.Branch, "commit": c.worktree.Head,
		"size_bytes": item.SizeBytes, "unfinished": item.Unfinished, "by": by,
	}
	// A retry starts a new session, so nothing will ask for the old one.
	if err := r.Runner.Containment.removeState(project.ID, task.ID); err != nil {
		event["state_error"] = err.Error()
	}
	_, _ = r.Store.AppendEvent(recCtx, task.ID, EventWorktreeReclaimed, event)
	return item, true, nil
}

// noteKept records on the task that its checkout is staying and why, unless
// the last such record says the same.
func (r *Reclaimer) noteKept(ctx context.Context, task Task, item ReclaimItem) {
	if last, ok, err := r.Store.LastEvent(ctx, task.ID, EventWorktreeKept); err == nil && ok {
		var before struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(last.Payload, &before) == nil && before.Reason == item.Reason {
			return
		}
	}
	_, _ = r.Store.AppendEvent(ctx, task.ID, EventWorktreeKept, map[string]any{
		"path": item.Path, "branch": item.Branch, "reason": item.Reason, "size_bytes": item.SizeBytes,
	})
}

// removeCheckout removes a checkout that whyKeep found nothing against.
func removeCheckout(ctx context.Context, project Project, task Task, c checkout) error {
	var err error
	if c.worktree.Initializing() {
		err = worktree.RemoveUnfinished(ctx, project.RepoPath, c.path)
	} else {
		// Not forced: git looks for changes once more as it removes.
		err = worktree.Remove(ctx, c.path, false)
	}
	if err != nil {
		return err
	}
	if branch := unrecordedBranch(project, task, c); branch != "" {
		_, err = worktree.Discard(ctx, project.RepoPath, c.path, branch, baseRef(ctx, task.deliveryProject(project)))
	}
	return err
}

// unrecordedBranch is the branch that the making of a checkout created for a
// task which never came to record it, or "". A retry would try to create it
// again and fail, so it has to go together with the checkout.
func unrecordedBranch(project Project, task Task, c checkout) string {
	if task.Branch != "" {
		return ""
	}
	name := project.BranchName(task.ID)
	if c.worktree.Branch != "" && c.worktree.Branch != name {
		return ""
	}
	return name
}

// whyKeep says what would be lost, or could not be ruled out, if the
// checkout of an ended task were removed. "" means it can go. It only reads.
func (s *Store) whyKeep(ctx context.Context, project Project, task Task, c checkout) string {
	switch {
	case !c.registered:
		return "not a registered git worktree of the project"
	case c.worktree.Main:
		return "it is the repository's main working tree"
	case c.worktree.Locked && !c.worktree.Initializing():
		if c.worktree.LockReason != "" {
			return "the worktree is locked: " + c.worktree.LockReason
		}
		return "the worktree is locked"
	}

	if c.worktree.Initializing() {
		entries, err := os.ReadDir(c.path)
		if err != nil {
			return "could not be read: " + err.Error()
		}
		if len(entries) == 0 || (len(entries) == 1 && entries[0].Name() == ".git") {
			return whyKeepBranch(ctx, project, task, c) // stopped before the first file
		}
	}

	// Without a .git of its own, git would answer for whichever repository
	// the worktree root happens to be in.
	top, err := runGit(ctx, c.path, "rev-parse", "--show-toplevel")
	if err != nil || canonicalPath(top) != canonicalPath(c.path) {
		return "its files no longer form a git checkout"
	}
	head, err := runGit(ctx, c.path, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		if c.worktree.Branch != "" {
			return "its branch " + c.worktree.Branch + " no longer exists"
		}
		return "the commit it has checked out cannot be read"
	}
	holder, err := runGit(ctx, c.path, "for-each-ref", "--count=1", "--format=%(refname)", "--contains", head, "refs/heads", "refs/remotes")
	if err != nil {
		return "could not check where its commit is kept: " + orUnknown(holder)
	}
	if holder == "" {
		return "its commit " + head[:min(len(head), 12)] + " is on no branch and no remote"
	}

	if c.worktree.Initializing() {
		if reason := unfinishedHolds(ctx, c.path); reason != "" {
			return reason
		}
	} else {
		if reason, err := undeliveredWork(ctx, project, c.path); err != nil {
			return "could not check for undelivered work: " + err.Error()
		} else if reason != "" {
			return reason
		}
		inside := task
		inside.WorktreePath = c.path
		nested, err := s.nestedRepository(ctx, inside)
		if err != nil {
			return "could not check for repositories inside it: " + err.Error()
		}
		if nested != "" {
			return "it holds a git repository the agent could have set up: " + nested
		}
		changes, err := worktree.Changes(ctx, c.path)
		if err != nil {
			return "could not check for changes: " + err.Error()
		}
		if len(changes) > 0 {
			return fmt.Sprintf("%d uncommitted or untracked change(s)", len(changes))
		}
	}
	return whyKeepBranch(ctx, project, task, c)
}

// whyKeepBranch checks that a task which can still be retried would get its
// checkout back after this one is removed.
func whyKeepBranch(ctx context.Context, project Project, task Task, c checkout) string {
	exists := func(branch string) (bool, error) {
		_, err := runGit(ctx, project.RepoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
		if err != nil && !isExitError(err) {
			return false, err
		}
		return err == nil, nil
	}
	if task.Branch != "" {
		if !CanTransition(task.Status, StatusQueued) {
			return "" // final: nothing will ask for the branch again
		}
		ok, err := exists(task.Branch)
		if err != nil {
			return "could not check its branch: " + err.Error()
		}
		if !ok {
			return "the task can be retried, and its branch " + task.Branch + " no longer exists"
		}
		return ""
	}
	branch := unrecordedBranch(project, task, c)
	if branch == "" {
		return ""
	}
	ok, err := exists(branch)
	if err != nil {
		return "could not check its branch: " + err.Error()
	}
	if !ok {
		return ""
	}
	base := baseRef(ctx, task.deliveryProject(project))
	own, err := runGit(ctx, project.RepoPath, "rev-list", "--count", "refs/heads/"+branch, "--not", base)
	if err != nil {
		return "could not compare its branch with " + base + ": " + orUnknown(own)
	}
	if own != "0" {
		return "its branch " + branch + " has commits the task never recorded"
	}
	return ""
}

// unfinishedCheckTimeout bounds reading a half-made checkout in full.
const unfinishedCheckTimeout = 5 * time.Minute

// unfinishedHolds says what a half-made checkout holds besides the files git
// was writing when it was stopped, or "".
//
// Its own index may be missing or partial, which makes git report every file
// as changed. The files are therefore compared with the commit through a
// temporary index. Files that are missing were not written yet, and the last
// ones may have been cut short: a file that is the beginning of the
// committed one is the add's, anything else is not.
func unfinishedHolds(ctx context.Context, path string) string {
	tmp, err := os.MkdirTemp("", "fleet-reclaim-")
	if err != nil {
		return "could not check its files: " + err.Error()
	}
	defer os.RemoveAll(tmp)
	git := func(args ...string) ([]byte, error) {
		return process.RunOutput(ctx, process.Options{
			Dir: path, Timeout: unfinishedCheckTimeout, LogPrefix: "fleet",
			Env: append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_INDEX_FILE="+filepath.Join(tmp, "index")),
		}, "git", args...)
	}
	if _, err := git("read-tree", "HEAD"); err != nil {
		return "could not check its files: " + err.Error()
	}
	out, err := git("status", "--porcelain", "-z", "--no-renames", "--untracked-files=all")
	if err != nil {
		return "could not check its files: " + err.Error()
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		if len(entry) < 4 {
			continue
		}
		state, name := entry[:2], entry[3:]
		if state == " D" {
			continue
		}
		if state == " M" {
			file := filepath.Join(path, filepath.FromSlash(name))
			// A link could point anywhere; only plain files are compared.
			if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() {
				written, readErr := os.ReadFile(file)
				committed, gitErr := git("cat-file", "blob", "HEAD:"+name)
				if readErr == nil && gitErr == nil && len(written) < len(committed) &&
					string(committed[:len(written)]) == string(written) {
					continue
				}
			}
		}
		return "creating it was interrupted, and it holds a file that is not from its commit: " + name
	}
	return ""
}

// dirSize returns the size of the files under path, or -1 when they could
// not all be read before ctx ended.
func dirSize(ctx context.Context, path string) int64 {
	var total int64
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return -1
	}
	return total
}
