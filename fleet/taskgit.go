package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/chimerakang/alice-core/process"
)

// A contained task never works in the owner's git directory. While one of its
// processes runs, the checkout's .git file points to a repository of the
// task's own, in its state directory: its own HEAD, index, refs and objects,
// borrowing the owner's objects read-only. When the process ends the file is
// pointed back at git's own directory for the worktree, which the task has
// never been able to write. So git outside the sandbox, Fleet's or anyone
// else's, reads no state the task wrote, and what the task did to refs,
// index or objects stays in a directory that is deleted with it.
//
// Delivery takes one thing from there: the commits of the task's branch,
// fetched as objects that git checks on the way in.

// taskGitMarker is a file in the worktree's own git directory. It names the
// task's repository and the commit the task's branch was at when that was
// last made to agree with the owner's.
const taskGitMarker = "fleet-task-git"

var commitRe = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// worktreeDirs finds the repository's git directory and the one git keeps in
// it for the checkout at path. It goes by the repository's own records and
// not by the checkout's .git file.
func worktreeDirs(ctx context.Context, repoPath, path string) (common, admin string, err error) {
	common, err = runGit(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("inspect repository: %s", orUnknown(common))
	}
	common = realPath(common)
	entries, err := os.ReadDir(filepath.Join(common, "worktrees"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	want := canonicalPath(path)
	for _, entry := range entries {
		dir := filepath.Join(common, "worktrees", entry.Name())
		body, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		link := strings.TrimSpace(string(body))
		if !filepath.IsAbs(link) {
			link = filepath.Join(dir, link)
		}
		if canonicalPath(filepath.Dir(link)) == want {
			return common, dir, nil
		}
	}
	return "", "", fmt.Errorf("%s is not a linked worktree of %s", path, repoPath)
}

// gitLinkTemp is where a new .git file is written before it takes the old
// one's place. The sandbox keeps tasks from writing either.
const gitLinkTemp = ".git.fleet"

// setGitLink points a checkout's .git file at a git directory.
func setGitLink(checkout, gitDir string) error {
	link := filepath.Join(checkout, ".git")
	info, err := os.Lstat(link)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not the file git makes for a worktree", link)
	}
	if body, err := os.ReadFile(link); err == nil {
		if now, ok := strings.CutPrefix(strings.TrimSpace(string(body)), "gitdir: "); ok {
			if !filepath.IsAbs(now) {
				now = filepath.Join(checkout, now)
			}
			if canonicalPath(now) == canonicalPath(gitDir) {
				return nil
			}
		}
	}
	temp := filepath.Join(checkout, gitLinkTemp)
	if err := os.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString("gitdir: " + gitDir + "\n")
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(temp, link)
}

// restoreGitLink points the checkout back at the owner's repository, which a
// crash may have left undone. It returns the repository's git directory and
// the worktree's.
func restoreGitLink(ctx context.Context, repoPath, checkout string) (common, admin string, err error) {
	if common, admin, err = worktreeDirs(ctx, repoPath, checkout); err != nil {
		return "", "", err
	}
	return common, admin, setGitLink(checkout, admin)
}

// onBranch returns nil when HEAD, as the given git arguments find it, is a
// symbolic ref to the branch, and the branch is a ref of its own: git follows
// one that is only another name. Anything else would make a commit there move
// some other ref, or none.
func onBranch(ctx context.Context, dir, branch string, args ...string) error {
	git := func(more ...string) (string, error) {
		return runGit(ctx, dir, append(append([]string{}, args...), more...)...)
	}
	want := "refs/heads/" + branch
	head, err := git("symbolic-ref", "--quiet", "HEAD")
	switch {
	case err != nil && isExitError(err):
		return fmt.Errorf("the checkout is not on the task's branch %s: HEAD is detached or unreadable", branch)
	case err != nil:
		return err
	case head != want:
		return fmt.Errorf("the checkout is not on the task's branch %s but on %s", branch, clip(head, 200))
	}
	return nil
}

func readMarker(admin string) (base, gitDir string, ok bool) {
	body, err := os.ReadFile(filepath.Join(admin, taskGitMarker))
	if err != nil {
		return "", "", false
	}
	base, gitDir, ok = strings.Cut(strings.TrimSuffix(string(body), "\n"), "\n")
	return base, gitDir, ok && commitRe.MatchString(base) && filepath.IsAbs(gitDir)
}

// taskGit is the repository a contained task works in.
type taskGit struct {
	dir      string // the task's repository
	common   string // the owner's
	admin    string // the owner's, for this worktree
	checkout string
	// reused is true when it has been used before, so its copy of the
	// owner's other refs may be out of date.
	reused bool
}

// protected are the paths that decide what git runs and where it looks when
// it is pointed at the task's repository. The task may not write them.
func (g taskGit) protected() []string {
	out := []string{filepath.Join(realPath(g.checkout), ".git"), filepath.Join(realPath(g.checkout), gitLinkTemp), g.dir}
	for _, name := range []string{"config", "config.worktree", "commondir", "gitdir", ".git", "hooks", "shallow", "info", "info/grafts", "objects", "objects/info", "objects/info/alternates"} {
		out = append(out, filepath.Join(g.dir, filepath.FromSlash(name)))
	}
	return out
}

func (g taskGit) enter() error { return setGitLink(g.checkout, g.dir) }

func (g taskGit) leave() {
	// Every use outside the sandbox makes sure of this again.
	_ = setGitLink(g.checkout, g.admin)
}

// openTaskGit returns the task's repository, made from the owner's when there
// is none yet or the task's branch has moved since, as delivery moves it.
func openTaskGit(ctx context.Context, project Project, task Task, run sandboxRun) (taskGit, error) {
	ctx = withoutHooks(ctx)
	g := taskGit{dir: run.dirs.git, checkout: task.WorktreePath}
	var err error
	if g.common, g.admin, err = restoreGitLink(ctx, project.RepoPath, task.WorktreePath); err != nil {
		return g, err
	}
	if err := onBranch(ctx, task.WorktreePath, task.Branch); err != nil {
		return g, err
	}
	tip, err := runGit(ctx, task.WorktreePath, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil || !commitRe.MatchString(tip) {
		return g, fmt.Errorf("read the task's branch: %s", orUnknown(tip))
	}
	if base, dir, ok := readMarker(g.admin); ok && base == tip && dir == g.dir {
		if info, err := os.Lstat(g.dir); err == nil && info.IsDir() {
			g.reused = true
			return g, nil
		}
	}
	if err := g.build(ctx, task, run); err != nil {
		return g, fmt.Errorf("make the task's repository: %w", err)
	}
	return g, os.WriteFile(filepath.Join(g.admin, taskGitMarker), []byte(tip+"\n"+g.dir+"\n"), 0o600)
}

func (g taskGit) build(ctx context.Context, task Task, run sandboxRun) error {
	if err := os.RemoveAll(g.dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(run.dirs.task)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(g.dir)
	for _, sub := range []string{"", "objects", "objects/info", "refs", "refs/heads", "info"} {
		if err := root.Mkdir(filepath.Join(name, sub), 0o700); err != nil {
			return err
		}
	}
	write := func(file, body string) error { return run.writeFile(filepath.Join(name, file), []byte(body)) }

	config, err := g.config(ctx)
	if err != nil {
		return err
	}
	// The branches and tags are a copy: the task can move them and the
	// owner's stay where they are.
	listed, err := runGit(ctx, g.common, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return fmt.Errorf("list refs: %s", orUnknown(listed))
	}
	var refs strings.Builder
	for _, line := range strings.Split(listed, "\n") {
		id, ref, _ := strings.Cut(line, " ")
		if commitRe.MatchString(id) && strings.HasPrefix(ref, "refs/") && ref != "refs/stash" {
			refs.WriteString(line + "\n")
		}
	}
	for file, body := range map[string]string{
		"config": config, "packed-refs": refs.String(), "HEAD": "ref: refs/heads/" + task.Branch + "\n",
		"objects/info/alternates": filepath.Join(g.common, "objects") + "\n",
	} {
		if err := write(file, body); err != nil {
			return err
		}
	}
	copies := map[string]string{
		filepath.Join(g.common, "shallow"):                "shallow",
		filepath.Join(g.common, "info", "exclude"):        "info/exclude",
		filepath.Join(g.common, "info", "attributes"):     "info/attributes",
		filepath.Join(g.admin, "info", "sparse-checkout"): "info/sparse-checkout",
		filepath.Join(g.admin, "index"):                   "index",
	}
	shared, _ := filepath.Glob(filepath.Join(g.admin, "sharedindex.*"))
	for _, file := range shared {
		copies[file] = filepath.Base(file)
	}
	for from, to := range copies {
		body, err := os.ReadFile(from)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = write(to, string(body))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// config is the configuration of the task's repository: the owner's, read
// where it is, and what has to differ.
func (g taskGit) config(ctx context.Context) (string, error) {
	quote := func(s string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	get := func(key string) string {
		v, err := runGit(ctx, g.checkout, "config", "--get", key)
		if err != nil {
			return ""
		}
		return v
	}
	format, err := runGit(ctx, g.checkout, "rev-parse", "--show-object-format")
	if err != nil {
		return "", fmt.Errorf("read the object format: %s", orUnknown(format))
	}
	// Git reads these from the file itself and not from an included one.
	version, extensions := "0", ""
	if format != "sha1" {
		version, extensions = "1", extensions+"\tobjectFormat = "+quote(format)+"\n"
	}
	if promisor := get("extensions.partialclone"); promisor != "" {
		version, extensions = "1", extensions+"\tpartialClone = "+quote(promisor)+"\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[core]\n\trepositoryformatversion = %s\n\tbare = false\n\tlogallrefupdates = true\n\thooksPath = %s\n",
		version, quote(filepath.Join(g.common, "hooks")))
	if extensions != "" {
		b.WriteString("[extensions]\n" + extensions)
	}
	fmt.Fprintf(&b, "[include]\n\tpath = %s\n", quote(filepath.Join(g.common, "config")))
	if get("extensions.worktreeconfig") == "true" {
		fmt.Fprintf(&b, "\tpath = %s\n", quote(filepath.Join(g.admin, "config.worktree")))
	}
	// An identity chosen by the repository's location would not be found
	// from here.
	b.WriteString("[core]\n\tbare = false\n")
	name, email := get("user.name"), get("user.email")
	if name != "" && email != "" {
		fmt.Fprintf(&b, "[user]\n\tname = %s\n\temail = %s\n", quote(name), quote(email))
	}
	return b.String(), nil
}

// refreshArgs updates the task's copy of the owner's refs, all but its own
// branch. It is run in the sandbox: it writes where the task has written.
func (g taskGit) refreshArgs(branch string) []string {
	return []string{"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", g.common,
		"+refs/heads/*:refs/heads/*", "+refs/remotes/*:refs/remotes/*", "^refs/heads/" + branch}
}

// git runs a command that only reads the task's repository.
func (g taskGit) git(ctx context.Context, args ...string) (string, error) {
	return runGit(withoutHooks(ctx), g.checkout, append(g.readArgs(), args...)...)
}

func (g taskGit) readArgs() []string {
	// No locks: an index the task made a link would have git write its
	// refreshed copy to where the link leads.
	return []string{"--git-dir=" + g.dir, "--no-optional-locks", "--no-replace-objects", "-c", "core.commitGraph=false", "-c", "core.multiPackIndex=false"}
}

// pendingTaskGit returns the task's repository when it may hold work that
// has not been taken in. ok is false when the task never ran contained, or
// its branch has moved since, which is what taking the work in does.
func pendingTaskGit(ctx context.Context, common, admin, checkout string) (g taskGit, base string, ok bool, err error) {
	base, dir, ok := readMarker(admin)
	if !ok {
		return g, "", false, nil
	}
	tip, err := runGit(ctx, checkout, "--git-dir="+admin, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return g, "", false, fmt.Errorf("read the task's branch: %s", orUnknown(tip))
	}
	if tip != base {
		return g, "", false, nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return g, "", false, nil // the files are still in the checkout
	} else if err != nil {
		return g, "", false, err
	}
	return taskGit{dir: dir, common: common, admin: admin, checkout: checkout}, base, true, nil
}

// unfinished are the files git keeps while an operation waits to be
// continued.
var unfinished = []struct{ file, what string }{
	{"MERGE_HEAD", "merge"}, {"CHERRY_PICK_HEAD", "cherry-pick"}, {"REVERT_HEAD", "revert"},
	{"rebase-merge", "rebase"}, {"rebase-apply", "rebase"},
}

// takeInCommits brings what a contained task committed on its branch into the
// owner's repository, and moves the task's branch there. It does nothing when
// there is nothing to take in. Nothing of the task's repository is used but
// the objects its branch needs; git checks each one, and that none is
// missing, before any ref moves.
func takeInCommits(ctx context.Context, project Project, task Task) error {
	ctx = withoutHooks(ctx)
	common, admin, err := restoreGitLink(ctx, project.RepoPath, task.WorktreePath)
	if err != nil {
		return err
	}
	g, base, ok, err := pendingTaskGit(ctx, common, admin, task.WorktreePath)
	if err != nil || !ok {
		return err
	}
	if err := onBranch(ctx, task.WorktreePath, task.Branch); err != nil {
		return err
	}
	if err := onBranch(ctx, task.WorktreePath, task.Branch, g.readArgs()...); err != nil {
		return err
	}
	for _, op := range unfinished {
		if _, err := os.Lstat(filepath.Join(g.dir, op.file)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("the task left a %s unfinished", op.what)
		}
	}
	tip, err := g.git(ctx, "rev-parse", "--verify", "--quiet", "refs/heads/"+task.Branch+"^{commit}")
	if err != nil || !commitRe.MatchString(tip) {
		return fmt.Errorf("the task's branch cannot be read in its own repository: %s", orUnknown(tip))
	}
	// Files the agent added although they are ignored: git add -A would
	// leave them out.
	staged, err := runGitRaw(ctx, g.checkout, append(g.readArgs(), "diff", "--cached", "--no-ext-diff", "--name-only", "--no-renames",
		"--diff-filter=A", "--ignore-submodules=all", "-z", tip)...)
	if err != nil {
		return fmt.Errorf("the task's index cannot be read: %s", orUnknown(staged))
	}

	if tip != base {
		if err := g.fetch(ctx, project, task, tip, base); err != nil {
			return err
		}
		// HEAD was just seen to be the task's branch, so that is what moves.
		if out, err := runGit(ctx, task.WorktreePath, "reset", "--quiet", "--mixed", tip); err != nil {
			return fmt.Errorf("move the task's branch: %s", orUnknown(out))
		}
	}

	// Only their names: what may be committed is decided by the caller.
	var forced []string
	for _, name := range strings.Split(staged, "\x00") {
		if name == "" {
			continue
		}
		if info, err := os.Lstat(filepath.Join(task.WorktreePath, filepath.FromSlash(name))); err == nil && !info.IsDir() {
			forced = append(forced, name)
		}
	}
	for len(forced) > 0 {
		n := min(len(forced), 200)
		if out, err := runGit(ctx, task.WorktreePath, append([]string{"--literal-pathspecs", "add", "-f", "-N", "--"}, forced[:n]...)...); err != nil {
			return fmt.Errorf("add the files the task had added: %s", orUnknown(out))
		}
		forced = forced[n:]
	}
	return nil
}

// intakeDir, in the worktree's own git directory, holds a task's objects
// until they have been checked.
const intakeDir = "fleet-intake"

// fetch copies the commits between base and tip, and all they need, into the
// owner's object store. They arrive in a directory beside it that no task can
// write, and are moved over only when git has checked every object and found
// none missing: a fetch that fails halfway would leave its pack behind.
func (g taskGit) fetch(ctx context.Context, project Project, task Task, tip, base string) error {
	intake := filepath.Join(g.admin, intakeDir)
	if err := os.RemoveAll(intake); err != nil {
		return err
	}
	defer os.RemoveAll(intake)
	packs := filepath.Join(intake, "pack")
	if err := os.MkdirAll(packs, 0o700); err != nil {
		return err
	}
	git := func(args ...string) error {
		out, err := process.RunCombinedOutput(ctx, process.Options{
			Dir: project.RepoPath, Timeout: gitTimeout, LogPrefix: "fleet",
			Env: append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_NO_LAZY_FETCH=1", "GIT_OBJECT_DIRECTORY="+intake,
				"GIT_ALTERNATE_OBJECT_DIRECTORIES="+filepath.Join(g.common, "objects")),
		}, "git", append([]string{"--no-replace-objects", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)...)
		if err != nil {
			return fmt.Errorf("the task's commits could not be taken in: %s", orUnknown(strings.TrimSpace(string(out))))
		}
		return nil
	}
	if err := git("-c", "fetch.unpackLimit=1", "-c", "transfer.unpackLimit=1", "-c", "fetch.fsckObjects=true",
		"-c", "gc.auto=0", "-c", "maintenance.auto=false",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		"--upload-pack", "git --no-replace-objects -c core.hooksPath=/dev/null -c core.commitGraph=false -c core.multiPackIndex=false upload-pack --strict",
		g.dir, "refs/heads/"+task.Branch); err != nil {
		return err
	}
	if err := git("rev-list", "--objects", "--quiet", tip, "--not", base); err != nil {
		return err
	}
	files, err := os.ReadDir(packs)
	if err != nil {
		return err
	}
	// Git looks for the .idx, so that goes last.
	for _, last := range []bool{false, true} {
		for _, file := range files {
			if (filepath.Ext(file.Name()) == ".idx") != last {
				continue
			}
			if err := os.Rename(filepath.Join(packs, file.Name()), filepath.Join(g.common, "objects", "pack", file.Name())); err != nil {
				return fmt.Errorf("store the task's commits: %w", err)
			}
		}
	}
	return nil
}

// undeliveredWork says what a contained task committed or stashed that exists
// only in its own repository, or "".
func undeliveredWork(ctx context.Context, project Project, checkout string) (string, error) {
	common, admin, err := worktreeDirs(ctx, project.RepoPath, checkout)
	if err != nil {
		return "", err
	}
	g, _, ok, err := pendingTaskGit(ctx, common, admin, checkout)
	if err != nil || !ok {
		return "", err
	}
	listed, err := g.git(ctx, "for-each-ref", "--format=%(objectname)", "refs/heads", "refs/stash")
	if err != nil {
		return "", fmt.Errorf("read the task's repository: %s", orUnknown(listed))
	}
	head, err := g.git(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil && !isExitError(err) {
		return "", fmt.Errorf("read the task's repository: %w", err)
	}
	known, err := runGit(ctx, project.RepoPath, "for-each-ref", "--format=%(objectname)")
	if err != nil {
		return "", fmt.Errorf("list refs: %s", orUnknown(known))
	}
	seen := map[string]bool{"": true}
	for _, id := range strings.Fields(known) {
		seen[id] = true
	}
	// What the owner's repository has no copy of was made by the task.
	for _, id := range append(strings.Fields(listed), head) {
		if seen[id] {
			continue
		}
		seen[id] = true
		if !commitRe.MatchString(id) {
			return "", fmt.Errorf("read the task's repository: %s", clip(id, 200))
		}
		if _, err := runGit(ctx, project.RepoPath, "cat-file", "-e", id); err == nil {
			continue
		} else if !isExitError(err) {
			return "", err
		}
		return "the task committed or stashed work that was never delivered", nil
	}
	return "", nil
}

// inOwnersGit makes every runGit under the returned context use the owner's
// git directory for the task's checkout, whatever the .git file says. It is
// for looking at a task that may be running.
func inOwnersGit(ctx context.Context, project Project, checkout string) (context.Context, []string, error) {
	_, admin, err := worktreeDirs(ctx, project.RepoPath, checkout)
	if err != nil {
		return nil, nil, err
	}
	args := []string{"--git-dir=" + admin, "--work-tree=" + checkout}
	return context.WithValue(ctx, ownGitKey{}, args), args, nil
}
