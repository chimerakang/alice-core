// Package worktree manages git worktrees: one isolated checkout per task, so
// agents working in parallel on the same repository never share a working
// directory.
//
// A worktree's branch is never deleted here. Removing a worktree discards only
// the checkout; committed work stays on its branch.
package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/process"
)

var (
	// ErrDirty is returned by Remove when the worktree has uncommitted or
	// untracked changes and force was not requested.
	ErrDirty = errors.New("worktree: uncommitted changes")
	// ErrMainWorktree is returned by Remove for a repository's main working
	// tree, which must never be removed.
	ErrMainWorktree = errors.New("worktree: refusing to remove the main working tree")
	// ErrNotWorktree is returned when a path is not a git worktree.
	ErrNotWorktree = errors.New("worktree: not a git worktree")
	// ErrNotInitializing is returned by RemoveUnfinished for a worktree whose
	// creation did complete.
	ErrNotInitializing = errors.New("worktree: checkout is not half-made")
	// ErrBranchExists is returned by Create when the branch already exists.
	ErrBranchExists = errors.New("worktree: branch already exists")
	// ErrPathExists is returned when the target path exists and is not empty.
	ErrPathExists = errors.New("worktree: target path already exists")
	// ErrInvalidName is returned by Layout.Path for an ID that cannot be used
	// as a single path component.
	ErrInvalidName = errors.New("worktree: invalid path component")
)

const gitTimeout = 60 * time.Second

// DefaultAddTimeout is how long `git worktree add` may take when the caller
// sets no limit of its own. Checking out a tree takes time in proportion to
// its size and the disk, unlike the short commands gitTimeout is for.
const DefaultAddTimeout = 10 * time.Minute

// removeTimeout bounds `git worktree remove`, which deletes a whole tree. An
// interrupted removal leaves a checkout that looks like one with deleted
// files, so it gets as long as making the checkout does.
const removeTimeout = DefaultAddTimeout

// cleanupTimeout bounds the tidying after a failed add. It runs on its own
// clock, because the add usually failed by running out of time.
const cleanupTimeout = 60 * time.Second

// Worktree describes one entry of `git worktree list`.
type Worktree struct {
	// Path is the absolute path of the working tree.
	Path string
	// Head is the commit checked out.
	Head string
	// Branch is the short branch name, or "" when HEAD is detached.
	Branch string
	// Main is true for the repository's main working tree.
	Main bool
	// Detached reports a detached HEAD.
	Detached bool
	// Locked reports that the worktree is locked against pruning.
	Locked bool
	// LockReason is the reason given when the worktree was locked, if any.
	LockReason string
	// Prunable reports that git considers the entry stale, typically because
	// its directory no longer exists.
	Prunable bool
}

// initializingReason is the lock git itself puts on a worktree while
// `git worktree add` is filling it, and takes off when the add completes.
const initializingReason = "initializing"

// Initializing reports that `git worktree add` has not completed for this
// worktree: it is still running, or it was killed and left a half-made
// checkout behind.
func (w Worktree) Initializing() bool {
	return w.Locked && w.LockReason == initializingReason
}

// Layout places worktrees under a single root as <root>/<projectID>/<taskID>.
type Layout struct {
	Root string
	// AddTimeout is how long `git worktree add` may take. Zero uses
	// DefaultAddTimeout.
	AddTimeout time.Duration
}

// Create is the package's Create with the layout's time limit.
func (l Layout) Create(ctx context.Context, repo, path, branch, base string) (Worktree, error) {
	return create(ctx, repo, path, branch, base, l.AddTimeout)
}

// Attach is the package's Attach with the layout's time limit.
func (l Layout) Attach(ctx context.Context, repo, path, branch string) (Worktree, error) {
	return attach(ctx, repo, path, branch, l.AddTimeout)
}

// Path returns the worktree directory for a task. Both IDs must be plain
// names: no path separators, no "." or "..", and not empty.
func (l Layout) Path(projectID, taskID string) (string, error) {
	if strings.TrimSpace(l.Root) == "" {
		return "", fmt.Errorf("%w: empty root", ErrInvalidName)
	}
	for _, name := range []string{projectID, taskID} {
		if !validComponent(name) {
			return "", fmt.Errorf("%w: %q", ErrInvalidName, name)
		}
	}
	return filepath.Join(l.Root, projectID, taskID), nil
}

func validComponent(name string) bool {
	if name == "" || name == "." || name == ".." || strings.TrimSpace(name) != name {
		return false
	}
	return !strings.ContainsAny(name, `/\`+"\x00")
}

// Create adds a worktree at path on a new branch that starts at base (a
// branch, tag or commit; "" means the repository's current HEAD).
//
// It fails with ErrBranchExists if the branch is already present, and with
// ErrPathExists if path exists and is not an empty directory. Use Attach to
// check out an existing branch.
//
// A failed add leaves nothing behind: the half-made checkout, its
// registration and the new branch are removed again, also when the failure
// is a timeout or a cancelled context.
func Create(ctx context.Context, repo, path, branch, base string) (Worktree, error) {
	return create(ctx, repo, path, branch, base, 0)
}

func create(ctx context.Context, repo, path, branch, base string, timeout time.Duration) (Worktree, error) {
	if strings.TrimSpace(branch) == "" {
		return Worktree{}, errors.New("worktree: branch is required")
	}
	if err := checkTarget(path); err != nil {
		return Worktree{}, err
	}
	if branchExists(ctx, repo, branch) {
		return Worktree{}, fmt.Errorf("%w: %s", ErrBranchExists, branch)
	}
	args := []string{"worktree", "add", "-b", branch, path}
	if strings.TrimSpace(base) != "" {
		args = append(args, base)
	}
	if out, err := gitWithin(ctx, repo, addTimeout(timeout), args...); err != nil {
		cleanupFailedAdd(ctx, repo, path, branch)
		return Worktree{}, gitError("worktree add", out, err)
	}
	return find(ctx, repo, path)
}

// Attach adds a worktree at path for a branch that already exists, for
// example to resume a task whose checkout was removed.
//
// A failed add removes the half-made checkout and its registration. The
// branch is kept: it was there before and may hold work.
func Attach(ctx context.Context, repo, path, branch string) (Worktree, error) {
	return attach(ctx, repo, path, branch, 0)
}

func attach(ctx context.Context, repo, path, branch string, timeout time.Duration) (Worktree, error) {
	if strings.TrimSpace(branch) == "" {
		return Worktree{}, errors.New("worktree: branch is required")
	}
	if err := checkTarget(path); err != nil {
		return Worktree{}, err
	}
	if out, err := gitWithin(ctx, repo, addTimeout(timeout), "worktree", "add", path, branch); err != nil {
		cleanupFailedAdd(ctx, repo, path, "")
		return Worktree{}, gitError("worktree add", out, err)
	}
	return find(ctx, repo, path)
}

func addTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultAddTimeout
	}
	return d
}

// cleanupFailedAdd removes what an interrupted `git worktree add` left at
// path: the registration, the directory, and branch when one is named (the
// caller made it and it holds nothing). The target was missing or empty
// before the add, so everything in it is the add's own. Errors are ignored:
// this is best effort after another failure, and Discard covers what remains.
func cleanupFailedAdd(ctx context.Context, repo, path, branch string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	// Twice --force: an add that did not finish leaves its entry locked.
	_, _ = git(ctx, repo, "worktree", "remove", "--force", "--force", path)
	_ = os.RemoveAll(path)
	_, _ = git(ctx, repo, "worktree", "prune")
	if branch != "" {
		_, _ = git(ctx, repo, "branch", "-D", branch)
	}
}

// Discard removes a leftover checkout at path and, when branch is named and
// has no commit that base lacks, that branch too. It is for a checkout nobody
// recorded, such as one an interrupted add left behind before this package
// cleaned up after itself. It reports whether anything was removed.
//
// A branch with commits of its own is refused with ErrBranchExists and
// nothing is removed: those commits may be someone's work.
func Discard(ctx context.Context, repo, path, branch, base string) (bool, error) {
	hasBranch := branch != "" && branchExists(ctx, repo, branch)
	if hasBranch {
		out, err := git(ctx, repo, "rev-list", "--count", branch, "--not", firstNonEmptyRef(base, "HEAD"))
		if err != nil {
			return false, gitError("rev-list", out, err)
		}
		if strings.TrimSpace(string(out)) != "0" {
			return false, fmt.Errorf("%w: %s has commits of its own", ErrBranchExists, branch)
		}
	}
	registered := false
	if list, err := List(ctx, repo); err == nil {
		for _, wt := range list {
			if samePath(wt.Path, path) {
				if wt.Main {
					return false, fmt.Errorf("%w: %s", ErrMainWorktree, path)
				}
				registered = true
			}
		}
	} else {
		return false, err
	}
	_, statErr := os.Stat(path)
	onDisk := statErr == nil
	if !registered && !onDisk && !hasBranch {
		return false, nil
	}
	if registered {
		if out, err := gitWithin(ctx, repo, removeTimeout, "worktree", "remove", "--force", "--force", path); err != nil && onDisk {
			return false, gitError("worktree remove", out, err)
		}
	}
	if err := os.RemoveAll(path); err != nil {
		return false, fmt.Errorf("worktree: remove %s: %w", path, err)
	}
	_, _ = git(ctx, repo, "worktree", "prune")
	if hasBranch {
		if out, err := git(ctx, repo, "branch", "-D", branch); err != nil {
			return true, gitError("branch -D", out, err)
		}
	}
	return true, nil
}

// Present reports whether there is a checkout at path: a directory on disk
// or an entry in the repository's worktree list.
func Present(ctx context.Context, repo, path string) (bool, error) {
	if _, err := os.Stat(path); err == nil {
		return true, nil
	}
	list, err := List(ctx, repo)
	if err != nil {
		return false, err
	}
	for _, wt := range list {
		if samePath(wt.Path, path) {
			return true, nil
		}
	}
	return false, nil
}

func firstNonEmptyRef(refs ...string) string {
	for _, ref := range refs {
		if strings.TrimSpace(ref) != "" {
			return ref
		}
	}
	return ""
}

// Remove deletes the worktree at path. The branch is kept.
//
// A worktree with uncommitted or untracked changes is refused with ErrDirty
// unless force is true. The main working tree is always refused.
func Remove(ctx context.Context, path string, force bool) error {
	main, err := mainWorktree(ctx, path)
	if err != nil {
		return err
	}
	top, err := toplevel(ctx, path)
	if err != nil {
		return err
	}
	if samePath(top, main) {
		return fmt.Errorf("%w: %s", ErrMainWorktree, path)
	}
	if !samePath(top, path) {
		// path is a subdirectory of a worktree, not the worktree itself.
		return fmt.Errorf("%w: %s", ErrNotWorktree, path)
	}
	if !force {
		dirty, err := IsDirty(ctx, path)
		if err != nil {
			return err
		}
		if dirty {
			return fmt.Errorf("%w: %s", ErrDirty, path)
		}
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, top)
	if out, err := gitWithin(ctx, main, removeTimeout, args...); err != nil {
		return gitError("worktree remove", out, err)
	}
	return nil
}

// RemoveUnfinished removes a checkout whose `git worktree add` never
// completed (see Worktree.Initializing), overriding the lock the add left.
// The branch is kept. Any other worktree is refused: with ErrNotWorktree
// when it is not registered, ErrNotInitializing when it is complete.
//
// It does not look at what the checkout holds, and it cannot tell an add
// that was killed from one still running; both are the caller's to rule out.
func RemoveUnfinished(ctx context.Context, repo, path string) error {
	wt, err := find(ctx, repo, path)
	if err != nil {
		return err
	}
	if wt.Main {
		return fmt.Errorf("%w: %s", ErrMainWorktree, path)
	}
	if !wt.Initializing() {
		return fmt.Errorf("%w: %s", ErrNotInitializing, path)
	}
	// An add killed before it wrote the checkout's .git file leaves an empty
	// directory, which git refuses to remove. This deletes nothing else: it
	// fails on a directory that has anything in it.
	_ = os.Remove(path)
	// Twice --force unlocks and removes in one step, so a removal that fails
	// leaves the lock, and with it the sign of what this checkout is.
	if out, err := gitWithin(ctx, repo, removeTimeout, "worktree", "remove", "--force", "--force", wt.Path); err != nil {
		return gitError("worktree remove", out, err)
	}
	return nil
}

// IsDirty reports whether the working tree at path has uncommitted changes or
// untracked files. Ignored files do not count.
func IsDirty(ctx context.Context, path string) (bool, error) {
	changes, err := Changes(ctx, path)
	return len(changes) > 0, err
}

// Check returns nil when path is the top of a working tree, and
// ErrNotWorktree when it is not. Unlike Changes it does not look at the files,
// so nothing that is configured inside the tree is run.
func Check(ctx context.Context, path string) error {
	_, err := toplevel(ctx, path)
	return err
}

// Changes returns the `git status --porcelain` lines for the working tree at
// path: one entry per modified, staged or untracked file.
func Changes(ctx context.Context, path string) ([]string, error) {
	if _, err := toplevel(ctx, path); err != nil {
		return nil, err
	}
	out, err := git(ctx, path, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return nil, gitError("status", out, err)
	}
	var changes []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) != "" {
			changes = append(changes, line)
		}
	}
	return changes, nil
}

// List returns every worktree of the repository, main working tree first.
func List(ctx context.Context, repo string) ([]Worktree, error) {
	out, err := git(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		if isNotRepo(out) {
			return nil, fmt.Errorf("%w: %s", ErrNotWorktree, repo)
		}
		return nil, gitError("worktree list", out, err)
	}
	return parseList(string(out)), nil
}

// Prune drops git's records of worktrees whose directories no longer exist.
func Prune(ctx context.Context, repo string) error {
	if out, err := git(ctx, repo, "worktree", "prune"); err != nil {
		return gitError("worktree prune", out, err)
	}
	return nil
}

// parseList parses `git worktree list --porcelain`. Entries are separated by
// blank lines and the first entry is the main working tree.
func parseList(out string) []Worktree {
	var list []Worktree
	var cur *Worktree
	flush := func() {
		if cur != nil {
			cur.Main = len(list) == 0
			list = append(list, *cur)
			cur = nil
		}
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			flush()
			continue
		}
		key, value, _ := strings.Cut(line, " ")
		if key == "worktree" {
			flush()
			cur = &Worktree{Path: value}
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "HEAD":
			cur.Head = value
		case "branch":
			cur.Branch = strings.TrimPrefix(value, "refs/heads/")
		case "detached":
			cur.Detached = true
		case "locked":
			cur.Locked, cur.LockReason = true, value
		case "prunable":
			cur.Prunable = true
		}
	}
	flush()
	return list
}

func find(ctx context.Context, repo, path string) (Worktree, error) {
	list, err := List(ctx, repo)
	if err != nil {
		return Worktree{}, err
	}
	for _, wt := range list {
		if samePath(wt.Path, path) {
			return wt, nil
		}
	}
	return Worktree{}, fmt.Errorf("%w: %s was not registered", ErrNotWorktree, path)
}

// checkTarget allows a missing path or an empty directory.
func checkTarget(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("worktree: path is required")
	}
	entries, err := os.ReadDir(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		// Exists but is not a readable directory (for example a file).
		return fmt.Errorf("%w: %s", ErrPathExists, path)
	case len(entries) > 0:
		return fmt.Errorf("%w: %s", ErrPathExists, path)
	}
	return nil
}

func branchExists(ctx context.Context, repo, branch string) bool {
	_, err := git(ctx, repo, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

// toplevel returns the root of the working tree containing path.
func toplevel(ctx context.Context, path string) (string, error) {
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%w: %s", ErrNotWorktree, path)
	}
	out, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		if isNotRepo(out) {
			return "", fmt.Errorf("%w: %s", ErrNotWorktree, path)
		}
		return "", gitError("rev-parse", out, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// mainWorktree returns the main working tree of the repository that the
// worktree at path belongs to.
func mainWorktree(ctx context.Context, path string) (string, error) {
	if _, err := toplevel(ctx, path); err != nil {
		return "", err
	}
	list, err := List(ctx, path)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", fmt.Errorf("%w: %s", ErrNotWorktree, path)
	}
	return list[0].Path, nil
}

func samePath(a, b string) bool {
	return canonical(a) == canonical(b)
}

func canonical(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

func isNotRepo(out []byte) bool {
	return strings.Contains(strings.ToLower(string(out)), "not a git repository")
}

func gitError(op string, out []byte, err error) error {
	msg := meaningfulOutput(out)
	var exitErr *exec.ExitError
	if msg == "" || !errors.As(err, &exitErr) {
		return fmt.Errorf("git %s: %w", op, err)
	}
	return fmt.Errorf("git %s: %s", op, msg)
}

// meaningfulOutput drops git's progress meter from its output. The meter
// rewrites one line with carriage returns, which in a captured buffer is
// thousands of characters of "Updating files: N%"; only its last state says
// anything.
func meaningfulOutput(out []byte) string {
	var lines []string
	progress := -1
	for _, line := range strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' || r == '\r' }) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Updating files:") {
			if progress >= 0 {
				lines[progress] = line
				continue
			}
			progress = len(lines)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitWithin(ctx, dir, gitTimeout, args...)
}

func gitWithin(ctx context.Context, dir string, timeout time.Duration, args ...string) ([]byte, error) {
	return process.RunCombinedOutput(ctx, process.Options{
		Dir:       dir,
		Timeout:   timeout,
		Env:       append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"),
		LogPrefix: "worktree",
	}, "git", args...)
}
