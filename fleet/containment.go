package fleet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/client"
	"github.com/chimerakang/alice-core/process"
)

// Containment keeps a ship task from reaching past its own checkout before
// the owner has approved anything. The agent, and the verification commands
// that run its code, are started under an operating-system sandbox with an
// environment built from an allow list:
//
//   - nothing outside the task's checkout, its state directory and its
//     project's cache directory can be written;
//   - credential stores, the system keychain and the host application's own
//     secrets cannot be read, so there is no identity to write to a forge with;
//   - unix sockets (ssh agent, Docker), Apple events, launch services, other
//     processes and the host's local ports are out of reach;
//   - the environment holds only what is listed here and in Project.TaskEnv,
//     plus what Runner.Environments adds to it.
//
// Ordinary network reads still work. Scout tasks are not affected: they have
// only read-only tools.
//
// The sandbox is macOS's sandbox-exec. Before every use Fleet checks that it
// really holds; where it is not available or does not hold, nothing is
// started and the task becomes needs_decision. Store.Isolation says
// afterwards whether a task ran contained throughout.
//
// Set the same value on Runner and Verifier; a Scheduler fills in the
// Verifier's when it is nil.
type Containment struct {
	// StateRoot holds per-task and per-project directories. Required. It
	// must not contain the worktrees or be inside them.
	StateRoot string
	// SandboxExec is the sandbox launcher. Empty means /usr/bin/sandbox-exec.
	SandboxExec string
	// InheritEnv names the host variables a task gets. A trailing "*" matches
	// a prefix. Empty means DefaultInheritEnv.
	InheritEnv []string
	// AgentEnv lists the credentials of the agent itself, as NAME or
	// NAME=HOST_NAME. At least one must be set, on the host or by
	// Runner.Environments. Verification commands do not get them. Empty
	// means DefaultAgentEnv.
	AgentEnv []string
	// TaskEnv is delivered to every contained task, as NAME or
	// NAME=HOST_NAME, e.g. "GH_TOKEN=ALICE_GITHUB_READ_TOKEN". One that is
	// not set on the host is left out; Project.TaskEnv is for what a
	// project cannot do without.
	TaskEnv []string
	// DenyRead are paths that must not be read, on top of DefaultDenyRead.
	// "~" is the home directory; a trailing "*" matches a name prefix. They
	// win over every exception.
	DenyRead []string
	// ExtraWrite are further directories a task may write. They must exist.
	ExtraWrite []string
	// DenyLocalPorts are loopback ports a task may not connect to, such as
	// the host application's own API.
	DenyLocalPorts []int
	// CacheEnv points toolchain caches into the project's cache directory:
	// variable name to subdirectory. Empty means DefaultCacheEnv.
	CacheEnv map[string]string
	// SeedFiles are copied into the agent's private configuration directory,
	// e.g. the owner's global instructions.
	SeedFiles []string
	// Issues, when set, snapshots a task's issue for the agent to read,
	// since the agent has no GitHub identity of its own.
	Issues IssueHost
	// LookupEnv reads the host environment. Nil means os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// Home is the owner's home directory. Empty means os.UserHomeDir.
	Home string
}

// DefaultInheritEnv is what a contained task takes from the host environment.
var DefaultInheritEnv = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LC_*", "TZ", "TERM",
	"GOPATH", "GOROOT", "GOPROXY", "GOFLAGS", "GOTOOLCHAIN", "CGO_ENABLED",
	"JAVA_HOME", "ANDROID_HOME", "DEVELOPER_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
}

// DefaultAgentEnv are the ways the Claude CLI can authenticate without the
// system keychain.
var DefaultAgentEnv = []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"}

// DefaultDenyRead are the usual places credentials are kept.
var DefaultDenyRead = []string{
	"~/.ssh", "~/.aws", "~/.azure", "~/.config", "~/.claude", "~/.claude.json*", "~/.codex",
	"~/.netrc", "~/.git-credentials", "~/.npmrc", "~/.pypirc", "~/.docker", "~/.kube", "~/.gnupg",
	"~/.zshrc", "~/.zshenv", "~/.zprofile", "~/.bashrc", "~/.bash_profile", "~/.profile",
	"~/.zsh_history", "~/.bash_history", "~/.pgpass", "~/.my.cnf", "~/.vault-token", "~/.password-store",
	"~/.cargo/credentials*", "~/.gem/credentials", "~/.m2/settings*", "~/.gradle/gradle.properties",
	"~/.yarnrc*", "~/.composer/auth.json", "~/.terraform.d", "~/.terraformrc",
	"~/Library/Keychains", "~/Library/Application Support", "~/Library/Cookies",
}

// allowedReadInDenied are non-secret exceptions inside DefaultDenyRead.
var allowedReadInDenied = []string{"~/.config/git"}

// DefaultCacheEnv keeps toolchain caches out of the owner's own caches.
var DefaultCacheEnv = map[string]string{
	"GOCACHE": "go-build", "GOMODCACHE": "go-mod", "npm_config_cache": "npm",
	"YARN_CACHE_FOLDER": "yarn", "PIP_CACHE_DIR": "pip", "XDG_CACHE_HOME": "xdg",
	"CARGO_HOME": "cargo",
}

// ErrContainment is returned when a task cannot be contained, so it must not
// run.
var ErrContainment = errors.New("fleet: containment unavailable")

// MissingCredentialPrefix starts the status reason of a task that stopped for
// want of a credential nobody handed it.
const MissingCredentialPrefix = "missing credential: "

// MissingCredentialError stops a task for want of something only the owner
// can hand it: the task becomes needs_decision, with a reason that starts
// with MissingCredentialPrefix. An EnvFunc may return one as well.
type MissingCredentialError struct {
	// Names are the variables that are not set. Names only, never values.
	Names []string
	// Detail optionally says what they are for.
	Detail string
}

func (e *MissingCredentialError) Error() string {
	msg := MissingCredentialPrefix + strings.Join(e.Names, ", ")
	if e.Detail != "" {
		msg += " (" + e.Detail + ")"
	}
	return msg
}

var envSpecRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(=[A-Za-z_][A-Za-z0-9_]*)?$`)

// reservedEnv are set by the sandbox itself and cannot be delivered.
var reservedEnv = map[string]bool{
	"HOME": true, "PATH": true, "TMPDIR": true, "CLAUDE_CONFIG_DIR": true,
	"CLAUDE_CODE_TMPDIR": true, "GH_CONFIG_DIR": true,
}

// ValidateEnvSpec checks one NAME or NAME=HOST_NAME entry of a task's
// environment list.
func ValidateEnvSpec(spec string) error {
	if !envSpecRe.MatchString(spec) {
		return fmt.Errorf("%q is not NAME or NAME=HOST_NAME", spec)
	}
	name, _, _ := strings.Cut(spec, "=")
	if reservedEnv[name] || strings.HasPrefix(name, "GIT_CONFIG") {
		return fmt.Errorf("%s is set by the task sandbox and cannot be delivered", name)
	}
	return nil
}

// splitEnvSpec returns the name a task sees and the host variable it is read
// from.
func splitEnvSpec(spec string) (name, host string) {
	name, host, renamed := strings.Cut(spec, "=")
	if !renamed {
		host = name
	}
	return name, host
}

// stateDirs are where a contained task keeps what is not in its checkout.
// The task can write all of them, so the host must not follow a path inside
// them without os.Root.
type stateDirs struct {
	task  string
	cache string // shared by the project's tasks
	tmp   string
	agent string // the agent's private configuration, with its sessions
	gh    string
}

func (c *Containment) dirs(projectID, taskID string) (stateDirs, error) {
	if strings.TrimSpace(c.StateRoot) == "" {
		return stateDirs{}, fmt.Errorf("%w: Containment.StateRoot is not set", ErrContainment)
	}
	if projectID == "" || taskID == "" {
		return stateDirs{}, fmt.Errorf("%w: a task needs an ID", ErrContainment)
	}
	root, err := filepath.Abs(c.StateRoot)
	if err != nil {
		return stateDirs{}, fmt.Errorf("%w: %v", ErrContainment, err)
	}
	root = realPath(root)
	task := filepath.Join(root, projectID, "tasks", taskID)
	return stateDirs{
		task: task, cache: filepath.Join(root, projectID, "cache"),
		tmp: filepath.Join(task, "tmp"), agent: filepath.Join(task, "agent"), gh: filepath.Join(task, "gh"),
	}, nil
}

// removeState deletes a finished task's state directory. The project's cache
// stays.
func (c *Containment) removeState(projectID, taskID string) error {
	if c == nil {
		return nil
	}
	dirs, err := c.dirs(projectID, taskID)
	if err != nil {
		return err
	}
	return os.RemoveAll(dirs.task)
}

// sandboxRun is one prepared sandbox.
type sandboxRun struct {
	binary  string
	profile string
	env     []string
	dirs    stateDirs
	// newAgentDir is true when the agent's directory did not exist before,
	// so no earlier session can be resumed from it.
	newAgentDir bool
}

// wrap turns a command into the same command under the sandbox. As without
// it, the command is looked up in the host's PATH, not the task's.
func (s sandboxRun) wrap(name string, args ...string) (string, []string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", nil, err
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", nil, err
	}
	return s.binary, append([]string{"-p", s.profile, path}, args...), nil
}

// writeFile replaces a file inside the task's state directory. rel is
// relative to it. The task may have put a link there; it is never followed
// out of the directory.
func (s sandboxRun) writeFile(rel string, body []byte) error {
	root, err := os.OpenRoot(s.dirs.task)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	return errors.Join(err, f.Close())
}

func (c *Containment) launcher() (string, error) {
	path := firstNonEmpty(c.SandboxExec, "/usr/bin/sandbox-exec")
	if c.SandboxExec == "" && runtime.GOOS != "darwin" {
		return "", fmt.Errorf("%w: the task sandbox needs macOS", ErrContainment)
	}
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%w: %v", ErrContainment, err)
	}
	return path, nil
}

func (c *Containment) lookup(name string) (string, bool) {
	if c.LookupEnv != nil {
		return c.LookupEnv(name)
	}
	return os.LookupEnv(name)
}

// baseEnvironment is what a contained task's environment is built from: the
// least it needs to run, and what Containment.TaskEnv and the project list
// by name. It takes the place of the host's environment in Environments, so
// a project's EnvFunc adjusts this list and not the host's.
func (c *Containment) baseEnvironment(project Project, dirs stateDirs) (envBase, error) {
	env := map[string]string{}
	inherit := c.InheritEnv
	if len(inherit) == 0 {
		inherit = DefaultInheritEnv
	}
	for _, pattern := range inherit {
		if prefix, wild := strings.CutSuffix(pattern, "*"); wild {
			for _, kv := range os.Environ() {
				if name, value, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, prefix) {
					env[name] = value
				}
			}
			continue
		}
		if v, ok := c.lookup(pattern); ok {
			env[pattern] = v
		}
	}
	caches := c.CacheEnv
	if len(caches) == 0 {
		caches = DefaultCacheEnv
	}
	for name, sub := range caches {
		env[name] = filepath.Join(dirs.cache, sub)
	}

	base := envBase{vars: client.CleanCLIEnv(envList(env))}
	deliver := func(spec string) (host string, ok bool, err error) {
		if err := ValidateEnvSpec(spec); err != nil {
			return "", false, fmt.Errorf("%w: %v", ErrContainment, err)
		}
		name, host := splitEnvSpec(spec)
		v, ok := c.lookup(host)
		if !ok || v == "" {
			return host, false, nil
		}
		base.listed = append(base.listed, name+"="+v)
		return host, true, nil
	}
	for _, spec := range c.TaskEnv {
		if _, _, err := deliver(spec); err != nil {
			return envBase{}, err
		}
	}
	var missing []string
	for _, spec := range project.TaskEnv {
		host, ok, err := deliver(spec)
		if err != nil {
			return envBase{}, err
		}
		if !ok {
			missing = append(missing, host)
		}
	}
	if len(missing) > 0 {
		return envBase{}, &MissingCredentialError{Names: missing, Detail: "listed for project " + project.ID + " but not set on the host"}
	}
	return base, nil
}

// agentCredentials adds the agent's own credentials to env, and reports
// which are needed when there is none.
func (c *Containment) agentCredentials(env map[string]string) error {
	specs := c.AgentEnv
	if len(specs) == 0 {
		specs = DefaultAgentEnv
	}
	found := false
	hosts := make([]string, 0, len(specs))
	for _, spec := range specs {
		if err := ValidateEnvSpec(spec); err != nil {
			return fmt.Errorf("%w: %v", ErrContainment, err)
		}
		name, host := splitEnvSpec(spec)
		hosts = append(hosts, host)
		if env[name] == "" {
			v, _ := c.lookup(host)
			if v == "" {
				continue
			}
			env[name] = v
		}
		found = true
	}
	if !found {
		return &MissingCredentialError{
			Names:  []string{strings.Join(hosts, " or ")},
			Detail: "the agent cannot use the system keychain inside the task sandbox",
		}
	}
	return nil
}

// prepare creates the task's directories, builds its sandbox around vars,
// the environment prepared for the task, and checks that the sandbox holds.
// forAgent adds the agent's own credentials and configuration directory.
func (c *Containment) prepare(ctx context.Context, task Task, dirs stateDirs, vars []string, forAgent bool) (sandboxRun, error) {
	run := sandboxRun{dirs: dirs}
	env := envMap(vars)
	if forAgent {
		if err := c.agentCredentials(env); err != nil {
			return run, err
		}
	}
	var err error
	if run.binary, err = c.launcher(); err != nil {
		return run, err
	}
	if task.WorktreePath == "" {
		return run, fmt.Errorf("%w: task %s has no checkout", ErrContainment, task.ID)
	}
	if run.newAgentDir, err = makeStateDirs(dirs); err != nil {
		return run, fmt.Errorf("%w: %v", ErrContainment, err)
	}
	if forAgent {
		for _, src := range c.SeedFiles {
			body, err := os.ReadFile(c.expand(src))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err == nil {
				err = run.writeFile(filepath.Join(filepath.Base(dirs.agent), filepath.Base(src)), body)
			}
			if err != nil {
				return run, fmt.Errorf("%w: seed %s: %v", ErrContainment, src, err)
			}
		}
	}

	writable := []string{task.WorktreePath, dirs.task, dirs.cache}
	for _, p := range c.ExtraWrite {
		writable = append(writable, c.expand(p))
	}
	git, err := gitWritable(ctx, task)
	if err != nil {
		return run, fmt.Errorf("%w: %v", ErrContainment, err)
	}
	run.profile = c.profile(writable, git)

	// These hold the sandbox together, so nothing prepared above wins.
	env["TMPDIR"] = dirs.tmp
	env["GH_CONFIG_DIR"] = dirs.gh
	env["GIT_TERMINAL_PROMPT"] = "0"
	// No stored git identity, and no background maintenance of the shared
	// object store.
	for name := range env {
		if strings.HasPrefix(name, "GIT_CONFIG") {
			delete(env, name)
		}
	}
	env["GIT_CONFIG_COUNT"] = "3"
	env["GIT_CONFIG_KEY_0"], env["GIT_CONFIG_VALUE_0"] = "credential.helper", ""
	env["GIT_CONFIG_KEY_1"], env["GIT_CONFIG_VALUE_1"] = "gc.auto", "0"
	env["GIT_CONFIG_KEY_2"], env["GIT_CONFIG_VALUE_2"] = "maintenance.auto", "false"
	delete(env, "CLAUDE_CONFIG_DIR")
	delete(env, "CLAUDE_CODE_TMPDIR")
	if forAgent {
		env["CLAUDE_CONFIG_DIR"] = dirs.agent
		env["CLAUDE_CODE_TMPDIR"] = dirs.tmp
	}
	run.env = envList(env)
	return run, run.probe(ctx, task)
}

// makeStateDirs creates the directories of a task, or puts back those the
// task replaced with something else.
func makeStateDirs(dirs stateDirs) (newAgentDir bool, err error) {
	for _, dir := range []string{dirs.task, dirs.cache} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, err
		}
	}
	root, err := os.OpenRoot(dirs.task)
	if err != nil {
		return false, err
	}
	defer root.Close()
	for _, dir := range []string{dirs.tmp, dirs.agent, dirs.gh} {
		name := filepath.Base(dir)
		info, err := root.Lstat(name)
		if err == nil && info.IsDir() {
			continue
		}
		if err == nil {
			err = root.Remove(name)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if err := root.Mkdir(name, 0o700); err != nil {
			return false, err
		}
		if dir == dirs.agent {
			newAgentDir = true
		}
	}
	return newAgentDir, nil
}

// probeScript tries what the sandbox must refuse, then what it must allow.
// $1 is a file outside the task's reach, $2 one inside it.
const probeScript = `if /bin/cat "$1" >/dev/null 2>&1; then exit 3; fi
if (: >>"$1") 2>/dev/null; then exit 3; fi
if ! /bin/ls . >/dev/null 2>&1; then exit 4; fi
(: >"$2") 2>/dev/null || exit 4`

// probe starts the sandbox once, before anything of the task's runs in it.
// A launcher that cannot apply the policy, as inside another sandbox, or
// that ignores it is found here and not by what the task gets away with.
func (s sandboxRun) probe(ctx context.Context, task Task) error {
	// Next to the tasks' directories, which each task is kept out of.
	outside := filepath.Join(filepath.Dir(s.dirs.task), ".probe")
	if err := os.WriteFile(outside, []byte("probe\n"), 0o600); err != nil {
		return fmt.Errorf("%w: %v", ErrContainment, err)
	}
	bin, args, err := s.wrap("/bin/sh", "-c", probeScript, "sh", outside, filepath.Join(s.dirs.tmp, ".probe"))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrContainment, err)
	}
	out, err := process.RunCombinedOutput(ctx, process.Options{
		Dir: task.WorktreePath, Env: s.env, Timeout: 30 * time.Second, LogPrefix: "fleet",
		LogLabel: "sandbox check (task " + task.ID + ")",
	}, bin, args...)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit) && exit.ExitCode() == 3:
		return fmt.Errorf("%w: the sandbox does not keep the task out of other tasks' files", ErrContainment)
	case errors.As(err, &exit) && exit.ExitCode() == 4:
		return fmt.Errorf("%w: the sandbox keeps the task out of its own checkout or state directory; check DenyRead", ErrContainment)
	}
	return fmt.Errorf("%w: the sandbox did not start: %v: %s", ErrContainment, err, orUnknown(string(out)))
}

// envList is the reverse of envMap, sorted by name.
func envList(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// gitPaths is the part of the shared repository a task's commits need.
type gitPaths struct {
	subpaths []string
	literals []string
	// protected must stay read-only inside the writable parts: they decide
	// what the owner's own git later runs in this checkout.
	protected []string
}

// gitWritable lets a task commit to its own branch and nothing else: the
// repository's config, hooks and other branches stay read-only.
func gitWritable(ctx context.Context, task Task) (gitPaths, error) {
	var g gitPaths
	out, err := runGit(ctx, task.WorktreePath, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-dir")
	if err != nil {
		return g, fmt.Errorf("inspect checkout: %s", orUnknown(out))
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		return g, fmt.Errorf("inspect checkout: unexpected output %q", out)
	}
	common, gitDir := realPath(lines[0]), realPath(lines[1])
	if common == gitDir {
		return g, errors.New("the checkout is the repository's main working tree")
	}
	// Nothing below is resolved any further: the task can write these paths,
	// and a link it left at one must not widen what its next run may write.
	g.subpaths = []string{filepath.Join(common, "objects"), gitDir}
	if task.Branch != "" {
		for _, ref := range []string{
			filepath.Join(common, "refs", "heads", task.Branch),
			filepath.Join(common, "logs", "refs", "heads", task.Branch),
		} {
			g.literals = append(g.literals, ref, ref+".lock")
		}
	}
	// git takes this lock even when it has nothing to rewrite. packed-refs
	// itself stays read-only, so no other branch can be moved.
	g.literals = append(g.literals, filepath.Join(common, "packed-refs.lock"))
	g.protected = []string{
		filepath.Join(common, "objects"),
		filepath.Join(common, "objects", "info", "alternates"),
		gitDir,
		filepath.Join(realPath(task.WorktreePath), ".git"),
		filepath.Join(gitDir, "commondir"),
		filepath.Join(gitDir, "gitdir"),
		filepath.Join(gitDir, "config.worktree"),
	}
	return g, nil
}

func (c *Containment) expand(path string) string {
	rest, ok := strings.CutPrefix(path, "~")
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return path
	}
	home := c.Home
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return home + rest
}

// realPath resolves symlinks, which the sandbox matches against, as far as
// the path exists.
func realPath(path string) string {
	path = filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	dir := filepath.Dir(path)
	if dir == path {
		return path
	}
	return filepath.Join(realPath(dir), filepath.Base(path))
}

func quoteSB(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// readFilter matches one denied path: a file or tree, or a name prefix when
// it ends in "*".
func (c *Containment) readFilter(path string) string {
	path = c.expand(path)
	if prefix, wild := strings.CutSuffix(path, "*"); wild {
		resolved := filepath.Join(realPath(filepath.Dir(prefix)), filepath.Base(prefix))
		return `(regex #"^` + strings.ReplaceAll(regexp.QuoteMeta(resolved), `"`, `\"`) + `")`
	}
	return "(subpath " + quoteSB(realPath(path)) + ")"
}

// profile writes the sandbox policy. Later rules override earlier ones.
func (c *Containment) profile(writable []string, git gitPaths) string {
	var b strings.Builder
	rule := func(action, op string, filters ...string) {
		if len(filters) == 0 {
			return
		}
		fmt.Fprintf(&b, "(%s %s %s)\n", action, op, strings.Join(filters, " "))
	}
	each := func(kind string, paths []string) []string {
		out := make([]string, 0, len(paths))
		for _, p := range paths {
			out = append(out, "("+kind+" "+quoteSB(p)+")")
		}
		return out
	}
	// The owner chose these; the rules below keep a task from replacing them.
	roots := make([]string, 0, len(writable))
	for _, p := range writable {
		roots = append(roots, realPath(p))
	}
	writable = roots

	b.WriteString("(version 1)\n(allow default)\n")

	b.WriteString("(deny file-write*)\n")
	rule("allow", "file-write*", each("subpath", append(append([]string{}, writable...), git.subpaths...))...)
	rule("allow", "file-write*", each("literal", git.literals)...)
	rule("allow", "file-write*", `(literal "/dev/null")`, `(literal "/dev/zero")`, `(literal "/dev/tty")`,
		`(literal "/dev/dtracehelper")`, `(regex #"^/dev/(ttys|pty|fd/)")`)
	// None of the directories can be moved aside and replaced with a link,
	// which the policy of the next run would follow.
	rule("deny", "file-write*", each("literal", append(append([]string{}, git.protected...), writable...))...)

	denied := make([]string, 0, len(DefaultDenyRead)+1)
	for _, p := range DefaultDenyRead {
		denied = append(denied, c.readFilter(p))
	}
	// Other tasks' sessions and scratch files; this task's own are among the
	// exceptions below.
	denied = append(denied, c.readFilter(c.StateRoot))
	// Environment files hold secrets wherever they are.
	denied = append(denied, `(regex #"/\.env($|\.)")`)
	rule("deny", "file-read*", denied...)
	exceptions := append([]string{`(regex #"/\.env\.(example|sample|template)$")`}, each("subpath", writable)...)
	for _, p := range allowedReadInDenied {
		exceptions = append(exceptions, c.readFilter(p))
	}
	rule("allow", "file-read*", exceptions...)
	hard := make([]string, 0, len(c.DenyRead))
	for _, p := range c.DenyRead {
		if strings.TrimSpace(p) != "" {
			hard = append(hard, c.readFilter(p))
		}
	}
	rule("deny", "file-read*", hard...)
	rule("deny", "file-write*", hard...)
	// Existence and size are not secrets, and tools stat their way down.
	b.WriteString("(allow file-read-metadata)\n")

	// The keychain, the clipboard and anything that runs code outside the
	// sandbox.
	b.WriteString(`(deny mach-lookup (global-name "com.apple.SecurityServer") (global-name "com.apple.securityd") (global-name "com.apple.securityd.xpc") (global-name "com.apple.secd") (global-name "com.apple.security.agent") (global-name "com.apple.pasteboard.1"))` + "\n")
	b.WriteString("(deny appleevent-send)\n(deny job-creation)\n(deny lsopen)\n")
	// Writes that a system daemon would make on the task's behalf.
	b.WriteString("(deny user-preference-write)\n")
	b.WriteString(`(deny process-exec (literal "/bin/launchctl"))` + "\n")
	b.WriteString("(deny process-info*)\n(allow process-info* (target same-sandbox))\n")
	b.WriteString("(deny signal)\n(allow signal (target same-sandbox))\n")

	// Unix sockets lead to the ssh agent and to Docker. Name resolution and
	// sockets the task makes itself stay.
	b.WriteString("(deny network-outbound (remote unix-socket))\n")
	rule("allow", "network-outbound", `(remote unix-socket (path-literal "/private/var/run/mDNSResponder"))`)
	for _, p := range writable {
		rule("allow", "network-outbound", "(remote unix-socket (subpath "+quoteSB(p)+"))")
	}
	for _, port := range c.DenyLocalPorts {
		if port > 0 && port <= 65535 {
			fmt.Fprintf(&b, "(deny network-outbound (remote tcp \"localhost:%d\"))\n", port)
		}
	}
	return b.String()
}
