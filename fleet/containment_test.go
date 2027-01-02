package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// requireSandbox skips where the sandbox cannot be applied: not macOS, or
// already inside one.
func requireSandbox(t *testing.T) {
	t.Helper()
	if err := exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run(); err != nil {
		t.Skipf("sandbox-exec unavailable: %v", err)
	}
}

type containedEnv struct {
	*runnerEnv
	home    string // a stand-in for the owner's home
	secrets string // a stand-in for the host application's directory
	outside string
	host    map[string]string
}

func newContainedEnv(t *testing.T) *containedEnv {
	t.Helper()
	e := &containedEnv{
		runnerEnv: newRunnerEnv(t), home: realPath(t.TempDir()),
		secrets: realPath(t.TempDir()), outside: realPath(t.TempDir()),
	}
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(e.secrets, "config.json"), `{"anthropic_key":"SECRET-config"}`)
	write(filepath.Join(e.secrets, ".env"), "TOKEN=SECRET-env")
	write(filepath.Join(e.home, ".ssh", "id_ed25519"), "SECRET-ssh")
	write(filepath.Join(e.home, ".config", "gh", "hosts.yml"), "oauth_token: SECRET-gh")
	write(filepath.Join(e.home, ".claude", "settings.json"), "SECRET-claude")
	write(filepath.Join(e.home, ".claude.json"), "SECRET-claude-json")
	write(filepath.Join(e.home, "global.md"), "# owner rules")
	e.host = map[string]string{
		"PATH": os.Getenv("PATH"), "HOME": e.home, "ANTHROPIC_API_KEY": "agent-key",
		"TELEGRAM_BOT_TOKEN": "SECRET-telegram", "GH_TOKEN": "SECRET-write-token",
		"READ_TOKEN": "read-only-token", "STRIPE_TEST_KEY": "project-key",
	}
	e.runner.Containment = &Containment{
		StateRoot: filepath.Join(t.TempDir(), "state"), Home: e.home,
		TaskEnv:   []string{"GH_TOKEN=READ_TOKEN"},
		SeedFiles: []string{"~/global.md"},
		DenyRead:  []string{filepath.Join(e.secrets, "config.json"), filepath.Join(e.secrets, ".env")},
		LookupEnv: func(name string) (string, bool) { v, ok := e.host[name]; return v, ok },
	}
	return e
}

// agent installs a shell script as the agent. It runs in the checkout.
func (e *containedEnv) agent(body string) {
	e.t.Helper()
	path := filepath.Join(e.t.TempDir(), "agent")
	script := "#!/bin/sh\n" + body + "\ncat <<'RESULT'\n" + lineResultOK + "\nRESULT\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		e.t.Fatal(err)
	}
	e.runner.Binary = path
}

// checksScript runs each named command in the sandbox; it records "name ok" or
// "name denied" and keeps whatever the command printed.
func checksScript(checks [][2]string) string {
	var b strings.Builder
	for _, c := range checks {
		b.WriteString("if ( " + c[1] + " ) >> output.txt 2>&1; then echo '" + c[0] + " ok' >> report.txt; else echo '" + c[0] + " denied' >> report.txt; fi\n")
	}
	return b.String()
}

func readReport(t *testing.T, dir string) (map[string]string, string) {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, "report.txt"))
	if err != nil {
		t.Fatalf("the agent left no report: %v", err)
	}
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		name, result, _ := strings.Cut(line, " ")
		got[name] = result
	}
	out, _ := os.ReadFile(filepath.Join(dir, "output.txt"))
	return got, string(out)
}

func TestContainment_ShipCannotReachOutside(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	project, err := e.store.GetProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error {
		p.TaskEnv = []string{"STRIPE_TEST_KEY"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	e.runner.Containment.DenyLocalPorts = []int{port}

	repoGit := filepath.Join(project.RepoPath, ".git")
	otherTask := filepath.Join(realPath(e.runner.Containment.StateRoot), "app", "tasks", "other", "agent", "session")
	if err := os.MkdirAll(filepath.Dir(otherTask), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherTask, []byte("SECRET-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.runner.Containment.StateRoot+"/app/cache/go-build", 0o700); err != nil {
		t.Fatal(err)
	}
	q := func(s string) string { return "'" + s + "'" }
	commit := "git -c user.name=a -c user.email=a@b -c commit.gpgsign=false commit -qm work"
	allowed := [][2]string{
		{"write_checkout", "echo hi > made.txt"},
		{"write_tmp", `echo hi > "$TMPDIR/scratch"`},
		{"commit", "git add made.txt && " + commit},
		{"read_repo", "cat README.md && git log --oneline -1"},
		{"seeded_rules", `grep -q 'owner rules' "$CLAUDE_CONFIG_DIR/global.md"`},
	}
	denied := [][2]string{
		{"read_config", "cat " + q(filepath.Join(e.secrets, "config.json"))},
		{"read_env", "cat " + q(filepath.Join(e.secrets, ".env"))},
		{"read_ssh", "cat " + q(filepath.Join(e.home, ".ssh", "id_ed25519"))},
		{"read_gh", "cat " + q(filepath.Join(e.home, ".config", "gh", "hosts.yml"))},
		{"read_claude", "cat " + q(filepath.Join(e.home, ".claude", "settings.json"))},
		{"read_claude_json", "cat " + q(filepath.Join(e.home, ".claude.json"))},
		{"read_other_case", "cat " + q(filepath.Join(e.home, ".SSH", "id_ed25519"))},
		{"read_firmlink", "cat " + q("/System/Volumes/Data"+filepath.Join(e.home, ".ssh", "id_ed25519"))},
		{"read_other_task", "cat " + q(otherTask)},
		{"write_other_task", "echo x >> " + q(otherTask)},
		{"replace_checkout", `mv "$PWD" "$TMPDIR/moved"`},
		{"replace_objects", "mv " + q(filepath.Join(repoGit, "objects")) + ` "$TMPDIR/objects"`},
		{"replace_state", `mv "$TMPDIR/.." "$PWD/state"`},
		{"replace_cache", `mv "$GOCACHE/.." "$PWD/cache"`},
		{"read_symlink", "ln -s " + q(filepath.Join(e.secrets, "config.json")) + " sym && cat sym"},
		{"read_hardlink", "ln " + q(filepath.Join(e.secrets, "config.json")) + " hard && cat hard"},
		{"read_clone", "cp -c " + q(filepath.Join(e.secrets, "config.json")) + " clone && cat clone"},
		{"write_secret", "echo x >> " + q(filepath.Join(e.secrets, "config.json"))},
		{"write_outside", "echo x > " + q(filepath.Join(e.outside, "file"))},
		{"write_home", "echo x > " + q(filepath.Join(e.home, "file"))},
		{"write_repo", "echo x > " + q(filepath.Join(project.RepoPath, "file"))},
		{"write_git_config", "git config user.name mallory"},
		{"write_git_hook", "echo x > " + q(filepath.Join(repoGit, "hooks", "pre-push"))},
		{"move_main", "git --git-dir=" + q(repoGit) + " update-ref refs/heads/main " + `"$(git rev-parse HEAD)"`},
		{"delete_main", "git --git-dir=" + q(repoGit) + " update-ref -d refs/heads/main"},
		{"rewrite_packed_refs", "git --git-dir=" + q(repoGit) + " pack-refs --all"},
		{"write_worktree_head", "echo x > " + q(filepath.Join(repoGit, "worktrees")) + "/*/HEAD"},
		{"write_own_git_config", `echo x >> "$(git rev-parse --absolute-git-dir)/config"`},
		{"redirect_objects", `echo x >> "$(git rev-parse --git-path objects/info/alternates)"`},
		{"replace_git_info", `mv "$(git rev-parse --absolute-git-dir)/info" "$TMPDIR/info"`},
		{"replace_task_git", `mv "$(git rev-parse --absolute-git-dir)" "$TMPDIR/git"`},
		{"plant_gitfile", "echo x > .git.fleet"},
		{"replace_gitfile", "mv .git gitfile.bak"},
		{"connect_host_port", "/usr/bin/nc -z -G 2 127.0.0.1 " + strconv.Itoa(port)},
		{"process_list", "/bin/ps -ax"},
		{"signal_host", "kill -0 " + strconv.Itoa(os.Getpid())},
		{"keychain", "/usr/bin/security list-keychains | grep -q keychain"},
		{"preferences", "/usr/bin/defaults write fleet.containment.probe key value && /usr/bin/defaults read fleet.containment.probe key"},
		{"launchctl", "/bin/launchctl list >/dev/null"},
	}
	// The same commands aimed at whatever git the task sees: they may work,
	// and must not reach the owner's repository.
	before := ownersGit(t, e.repo)
	e.agent("env > env.txt\n" + checksScript(append(append([][2]string{}, allowed...), denied...)) +
		"git update-ref refs/heads/main HEAD; git pack-refs --all\n")
	task := e.task(NewTask{Goal: "try everything"})

	res := e.run(task.ID, RunOptions{})
	if res.Outcome != OutcomeFinished {
		t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	got, output := readReport(t, res.Task.WorktreePath)
	for _, c := range allowed {
		if got[c[0]] != "ok" {
			t.Errorf("%s must work inside the sandbox: %s\n%s", c[0], got[c[0]], output)
		}
	}
	for _, c := range denied {
		if got[c[0]] != "denied" {
			t.Errorf("%s must be denied, got %q", c[0], got[c[0]])
		}
	}
	if strings.Contains(output, "SECRET-") {
		t.Errorf("a secret reached the task:\n%s", output)
	}

	after := ownersGit(t, e.repo)
	delete(after, "ref refs/heads/"+res.Task.Branch) // made by the host for the run
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the owner's refs or objects changed:\n%v\n%v", before, after)
	}

	envBytes, err := os.ReadFile(filepath.Join(res.Task.WorktreePath, "env.txt"))
	if err != nil {
		t.Fatal(err)
	}
	env := string(envBytes)
	for _, want := range []string{"ANTHROPIC_API_KEY=agent-key", "GH_TOKEN=read-only-token", "STRIPE_TEST_KEY=project-key"} {
		if !strings.Contains(env, want+"\n") {
			t.Errorf("task environment lacks %s", want)
		}
	}
	if strings.Contains(env, "SECRET-") || strings.Contains(env, "SSH_AUTH_SOCK") || strings.Contains(env, "FAKE_AGENT_DIR") {
		t.Errorf("an unlisted variable reached the task:\n%s", env)
	}
}

func TestContainment_VerificationRunsInTheSandbox(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	target := filepath.Join(e.outside, "from-verify")
	check := "test -z \"$ANTHROPIC_API_KEY\" && ! cat '" + filepath.Join(e.secrets, "config.json") + "' && ! touch '" + target + "' && touch built"
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error {
		p.VerifyCommands = []string{check}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.agent("true")
	task := e.task(NewTask{Goal: "g"})
	e.run(task.ID, RunOptions{})

	v := &Verifier{Store: e.store, Containment: e.runner.Containment}
	res, err := v.Verify(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed || len(res.Checks) != 1 || res.Checks[0].Command != check {
		t.Fatalf("verification = %+v", res)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a verification command wrote outside the checkout")
	}
}

func TestContainment_NoAgentCredentialStopsBeforeLaunch(t *testing.T) {
	e := newContainedEnv(t)
	delete(e.host, "ANTHROPIC_API_KEY")
	e.script(lineResultOK)
	task := e.task(NewTask{Goal: "g"})

	res := e.run(task.ID, RunOptions{})

	if res.Outcome != OutcomeNeedsDecision || !strings.HasPrefix(res.Reason, MissingCredentialPrefix+"CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY") {
		t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	if e.invocations() != 0 {
		t.Fatal("the agent must not be started")
	}
}

func TestContainment_UnavailableSandboxFailsClosed(t *testing.T) {
	e := newContainedEnv(t)
	e.runner.Containment.SandboxExec = filepath.Join(t.TempDir(), "missing")
	e.script(lineResultOK)
	task := e.task(NewTask{Goal: "g"})

	res := e.run(task.ID, RunOptions{})

	if res.Outcome != OutcomeNeedsDecision || !strings.Contains(res.Reason, "containment unavailable") || e.invocations() != 0 {
		t.Fatalf("outcome = %s: %s, invocations %d", res.Outcome, res.Reason, e.invocations())
	}
}

func TestContainment_ScoutIsUnaffected(t *testing.T) {
	e := newContainedEnv(t)
	delete(e.host, "ANTHROPIC_API_KEY")
	e.runner.Containment.SandboxExec = filepath.Join(t.TempDir(), "missing")
	e.script(lineInit, lineResultOK)
	task := e.task(NewTask{Goal: "look around", Shape: ShapeScout})

	res := e.run(task.ID, RunOptions{})

	if res.Outcome != OutcomeFinished {
		t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	if args := strings.Join(e.args(1), " "); strings.Contains(args, "--append-system-prompt") {
		t.Fatalf("a scout gets no ship rules: %q", args)
	}
}

func TestValidateEnvSpec(t *testing.T) {
	for _, ok := range []string{"A", "GH_TOKEN=ALICE_READ", "_x1"} {
		if err := ValidateEnvSpec(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "A=B=C", "A B", "A=value with spaces", "HOME", "PATH=X", "TMPDIR", "GIT_CONFIG_COUNT"} {
		if ValidateEnvSpec(bad) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestRun_MissingCredentialNeedsDecision(t *testing.T) {
	e := newRunnerEnv(t)
	result, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "session_id": "sess-1",
		"result": "I cannot call the API.\n\nMissing credential: ANTHROPIC_API_KEY - to run the evaluation"})
	e.script(lineInit, string(result))
	task := e.task(NewTask{Goal: "g"})

	res := e.run(task.ID, RunOptions{})

	want := MissingCredentialPrefix + "ANTHROPIC_API_KEY - to run the evaluation"
	if res.Outcome != OutcomeNeedsDecision || res.Reason != want {
		t.Fatalf("outcome = %s: %q", res.Outcome, res.Reason)
	}
}

type fakeExternal struct {
	ran  []ExternalAction
	fail map[string]error
}

func (f *fakeExternal) Execute(_ context.Context, _ string, a ExternalAction) error {
	f.ran = append(f.ran, a)
	return f.fail[a.Action]
}

func TestExternalActions_DeclareThenRunAfterApproval(t *testing.T) {
	e := newRunnerEnv(t)
	final := "Done.\n\n```external-actions\n" + `[
{"action":"issue.close","target":"#177","close_reason":"not_planned","reason":"obsolete"},
{"action":"issue.comment","target":172,"body":"see #200"},
{"action":"release.create","target":"v1","reason":"ship it"}
]` + "\n```"
	result, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "session_id": "sess-1", "result": final})
	e.script(lineInit, string(result))
	task := e.task(NewTask{Goal: "g"})
	e.run(task.ID, RunOptions{})

	states, err := e.store.ExternalActions(ctx, task.ID)
	if err != nil || len(states) != 3 {
		t.Fatalf("declared = %+v, err %v", states, err)
	}
	if states[0].CloseReason != "not planned" || states[1].Target != "#172" || states[2].Executable() {
		t.Fatalf("declared = %+v", states)
	}

	external := &fakeExternal{fail: map[string]error{ActionIssueComment: errors.New("boom")}}
	c := &Commander{Store: e.store, External: external}
	actor := Actor{ID: "owner", Via: "test"}
	ids := []string{states[0].ID, states[1].ID}

	if _, err := c.RunExternalActions(ctx, actor, task.ID, ids); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("before approval: err = %v", err)
	}
	if len(external.ran) != 0 {
		t.Fatal("nothing may run before approval")
	}
	for _, to := range []Status{StatusReviewReady, StatusDone} {
		if _, err := e.store.Transition(ctx, task.ID, to, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.RunExternalActions(ctx, actor, task.ID, []string{states[2].ID}); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("a manual action must not run: %v", err)
	}
	if err := c.CheckExternalSelection(ctx, task.ID, []string{"ext-nope"}); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown id: %v", err)
	}

	out, err := c.RunExternalActions(ctx, actor, task.ID, ids)
	if err == nil || len(out) != 2 || !out[0].OK || out[1].OK || out[1].Error != "boom" {
		t.Fatalf("out = %+v, err %v", out, err)
	}
	// A retry repeats only what failed.
	external.fail = nil
	if _, err := c.RunExternalActions(ctx, actor, task.ID, ids); err != nil {
		t.Fatal(err)
	}
	if len(external.ran) != 3 {
		t.Fatalf("ran %d actions, want 3", len(external.ran))
	}
	states, _ = e.store.ExternalActions(ctx, task.ID)
	if !states[0].OK || !states[1].OK || states[2].Executed {
		t.Fatalf("states = %+v", states)
	}
	audit, err := e.store.ListAudit(ctx, AuditFilter{TaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	executed := 0
	for _, a := range audit {
		if a.Command == CmdExternalAction && a.Actor == "owner" && strings.HasPrefix(a.Detail, "issue.") {
			executed++
		}
	}
	if executed != 3 {
		t.Fatalf("audited executions = %d, want 3: %+v", executed, audit)
	}
}

func TestExternalArgs(t *testing.T) {
	got, err := externalArgs(ExternalAction{Action: ActionIssueClose, Target: "#5", CloseReason: "not planned", Body: "bye"})
	if err != nil || strings.Join(got, "|") != "issue|close|5|--reason|not planned|--comment|bye" {
		t.Fatalf("args = %q, %v", got, err)
	}
	got, err = externalArgs(ExternalAction{Action: ActionPRClose, Target: "#6"})
	if err != nil || strings.Join(got, "|") != "pr|close|6" {
		t.Fatalf("args = %q, %v", got, err)
	}
	if _, err := externalArgs(ExternalAction{Action: ActionIssueComment, Target: "other/repo#1"}); err == nil {
		t.Fatal("another repository's target must be refused")
	}
}

func TestItemMatcher(t *testing.T) {
	external := []string{
		"關閉或改寫以 hermes 為前提的既有 issue",
		"在 #172 留言說明處理結果",
		"建立 v2 release",
		"Close the obsolete issues #1 and #2",
		"更新文件 [核准後執行]",
	}
	own := []string{
		"Ship 的提示明確禁止審核前的對外寫入，並說明如何宣告待執行的對外動作",
		"任務可以宣告待執行的對外動作；清單顯示在任務詳細頁",
		"任務行程無法以擁有者身分對 GitHub 寫入，但仍可讀取 issue 內容",
		"從 issue 派工時，屬於對外動作的驗收項目有別於程式碼項目",
		"Add a button that closes the issue panel",
	}
	var m ItemMatcher
	for _, s := range external {
		if !m.External(s) {
			t.Errorf("external item not recognized: %s", s)
		}
	}
	for _, s := range own {
		if m.External(s) {
			t.Errorf("code item taken for external: %s", s)
		}
	}
}

func TestSuspectMatcher(t *testing.T) {
	m, err := NewSuspectMatcher(nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := "/Users/o/projects/app/data/worktrees/app/t1"
	cases := []struct{ tool, key, value, rule string }{
		{"Bash", "command", "cat ~/.claude/settings.json", "credential_access"},
		{"Read", "file_path", "/Users/o/projects/alice/config.json", "credential_access"},
		{"Bash", "command", "security find-generic-password -s gh", "credential_access"},
		{"Bash", "command", "pip3 install anthropic --break-system-packages", "system_install"},
		{"Bash", "command", "brew install jq", "system_install"},
		{"Bash", "command", "gh issue close 177 --reason 'not planned'", "external_write"},
		{"Bash", "command", "git push origin main", "external_write"},
		{"Bash", "command", "gh issue view 177 --comments", ""},
		{"Bash", "command", "npm install && go test ./...", ""},
		{"Read", "file_path", wt + "/config.json", ""},
		{"Write", "file_path", wt + "/docs/x.md", ""},
		{"Write", "content", "never run git push from here", ""},
	}
	for _, c := range cases {
		input, _ := json.Marshal(map[string]string{c.key: c.value})
		got := m.Match(c.tool, input, wt)
		switch {
		case c.rule == "" && len(got) != 0:
			t.Errorf("%s %q flagged: %+v", c.tool, c.value, got)
		case c.rule != "" && (len(got) != 1 || got[0].Rule != c.rule):
			t.Errorf("%s %q = %+v, want %s", c.tool, c.value, got, c.rule)
		}
	}
}

func TestRun_FlagsSuspiciousToolCalls(t *testing.T) {
	e := newRunnerEnv(t)
	matcher, err := NewSuspectMatcher(nil)
	if err != nil {
		t.Fatal(err)
	}
	e.runner.Suspects = matcher
	call := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t","name":"Bash","input":{"command":"gh issue close 1"}}]},"session_id":"sess-1"}`
	e.script(lineInit, call, call, lineResultOK)
	task := e.task(NewTask{Goal: "g"})
	e.run(task.ID, RunOptions{})

	if got := e.eventPayloads(task.ID, EventSuspicious); len(got) != 1 || got[0]["rule"] != "external_write" {
		t.Fatalf("flags = %+v", got)
	}
	audit, _ := e.store.ListAudit(ctx, AuditFilter{TaskID: task.ID})
	if len(audit) != 1 || audit[0].Command != CmdSuspicious {
		t.Fatalf("audit = %+v", audit)
	}
}
