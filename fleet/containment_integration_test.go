package fleet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/chimerakang/alice-core/ghissue"
)

func (e *containedEnv) updateProject(change func(*Project)) {
	e.t.Helper()
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error { change(p); return nil }); err != nil {
		e.t.Fatal(err)
	}
}

func (e *containedEnv) isolation(taskID string) Isolation {
	e.t.Helper()
	iso, err := e.store.Isolation(ctx, taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	return iso
}

// stateDir is the task's directory under the state root.
func (e *containedEnv) stateDir(taskID string) string {
	return filepath.Join(e.runner.Containment.StateRoot, "app", "tasks", taskID)
}

// record makes the agent note what it was started with, in its checkout.
const recordAgent = `env > env.txt
for a in "$@"; do printf '%s\n' "$a"; done > args.txt
echo '{"type":"system","subtype":"init","session_id":"sess-1"}'`

func checkoutFile(t *testing.T, task Task, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(task.WorktreePath, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// Environments is the one way a project shapes its environment. Under
// containment it starts from the short list, and what it returns reaches
// the agent and the checks.
func TestContainment_EnvironmentsAdjustTheShortList(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	t.Setenv("HOST_SECRET", "SECRET-host")
	e.updateProject(func(p *Project) {
		p.TaskEnv = []string{"PAYMENT_KEY=STRIPE_TEST_KEY"}
		p.VerifyCommands = []string{"env > verify-env.txt"}
	})
	e.runner.Environments = NewEnvironments(func(_ context.Context, _ Project, _ Task, base []string) ([]string, error) {
		given := envMap(base)
		if given["PAYMENT_KEY"] != "project-key" || given["HOST_SECRET"] != "" || given["ANTHROPIC_API_KEY"] != "" {
			t.Errorf("the function was given %v", base)
		}
		return append(base, "TOOL_HOME=/tools", "TMPDIR=/elsewhere", "GIT_CONFIG_COUNT=0"), nil
	})
	e.agent(recordAgent)
	task := e.task(NewTask{Goal: "g"})
	s := &Scheduler{Store: e.store, Runner: e.runner, Verifier: &Verifier{Store: e.store}}
	res, err := s.RunTask(ctx, task.ID, RunOptions{})
	if err != nil || res.Task.Status != StatusReviewReady {
		t.Fatalf("result = %+v, %v", res, err)
	}

	agent := envMap(strings.Split(checkoutFile(t, res.Task, "env.txt"), "\n"))
	checks := envMap(strings.Split(checkoutFile(t, res.Task, "verify-env.txt"), "\n"))
	for who, env := range map[string]map[string]string{"agent": agent, "checks": checks} {
		if env["PAYMENT_KEY"] != "project-key" || env["TOOL_HOME"] != "/tools" || env["HOST_SECRET"] != "" ||
			env["TMPDIR"] == "/elsewhere" || env["GIT_CONFIG_COUNT"] != "3" {
			t.Errorf("%s environment = %v", who, env)
		}
	}
	if agent["ANTHROPIC_API_KEY"] != "agent-key" || checks["ANTHROPIC_API_KEY"] != "" || checks["CLAUDE_CONFIG_DIR"] != "" {
		t.Error("the agent's credential is for the agent only")
	}
	events := e.eventPayloads(task.ID, EventEnvironment)
	if len(events) != 2 || !reflect.DeepEqual(events[0]["set"], events[1]["set"]) ||
		!strings.Contains(strings.Join(anyStrings(events[0]["set"]), " "), "PAYMENT_KEY") {
		t.Errorf("events = %v", events)
	}
	if iso := e.isolation(task.ID); !iso.Contained || iso.Runs != 1 || iso.Reason != "" {
		t.Errorf("isolation = %+v", iso)
	}
}

func anyStrings(v any) []string {
	var out []string
	list, _ := v.([]any)
	for _, s := range list {
		out = append(out, s.(string))
	}
	return out
}

func TestContainment_MissingProjectCredential(t *testing.T) {
	e := newContainedEnv(t)
	e.updateProject(func(p *Project) { p.TaskEnv = []string{"STRIPE_TEST_KEY", "DB_URL=APP_DB_URL", "MAPS_KEY"} })
	e.script(lineResultOK)
	task := e.task(NewTask{Goal: "g"})
	res := e.run(task.ID, RunOptions{})
	if res.Outcome != OutcomeNeedsDecision || !strings.HasPrefix(res.Reason, MissingCredentialPrefix+"APP_DB_URL, MAPS_KEY (") {
		t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	if e.invocations() != 0 {
		t.Fatal("the agent was started")
	}
}

// An EnvFunc can say that something is missing, contained or not.
func TestEnvironment_MissingCredentialNeedsDecision(t *testing.T) {
	e, v := newVerifyEnv(t, "true")
	task := e.finishedTask(NewTask{})
	provide := func(context.Context, Project, Task, []string) ([]string, error) {
		return nil, &MissingCredentialError{Names: []string{"MAPS_KEY"}}
	}
	v.Environments = NewEnvironments(provide)
	if res, err := v.Verify(ctx, task.ID); err != nil || res.Task.Status != StatusNeedsDecision || res.Task.StatusReason != "missing credential: MAPS_KEY" {
		t.Errorf("verify = %+v, %v", res, err)
	}
	e.runner.Environments = NewEnvironments(provide)
	other := e.task(NewTask{})
	if res := e.run(other.ID, RunOptions{}); res.Outcome != OutcomeNeedsDecision || res.Reason != "missing credential: MAPS_KEY" {
		t.Errorf("run = %s: %s", res.Outcome, res.Reason)
	}
}

// A launcher that exists but does not confine anything, or cannot start,
// must be found out before the agent or a check runs.
func TestContainment_SandboxThatDoesNotHold(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		"ignores the policy": {"#!/bin/sh\nshift 2\nexec \"$@\"\n", "does not keep the task out"},
		"cannot apply it":    {"#!/bin/sh\necho 'sandbox_apply: Operation not permitted' >&2\nexit 71\n", "sandbox_apply: Operation not permitted"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newContainedEnv(t)
			launcher := filepath.Join(t.TempDir(), "launcher")
			if err := os.WriteFile(launcher, []byte(tc.script), 0o755); err != nil {
				t.Fatal(err)
			}
			e.updateProject(func(p *Project) { p.VerifyCommands = []string{"touch ran"} })
			e.script(lineInit, lineResultOK)

			// The agent is not started.
			box := e.runner.Containment
			box.SandboxExec = launcher
			task := e.task(NewTask{Goal: "g"})
			res := e.run(task.ID, RunOptions{})
			if res.Outcome != OutcomeNeedsDecision || !strings.Contains(res.Reason, tc.want) || e.invocations() != 0 {
				t.Fatalf("run = %s: %s, %d invocations", res.Outcome, res.Reason, e.invocations())
			}
			if iso := e.isolation(task.ID); iso.Contained {
				t.Errorf("isolation = %+v", iso)
			}

			// Nor is a check.
			e.runner.Containment = nil
			task = e.task(NewTask{Goal: "g"})
			done := e.run(task.ID, RunOptions{}).Task
			check, err := (&Verifier{Store: e.store, Containment: box}).Verify(ctx, task.ID)
			if err != nil || check.Task.Status != StatusNeedsDecision || !strings.Contains(check.Task.StatusReason, tc.want) {
				t.Fatalf("verify = %+v, %v", check, err)
			}
			if _, err := os.Stat(filepath.Join(done.WorktreePath, "ran")); !errors.Is(err, os.ErrNotExist) {
				t.Error("a check ran without the sandbox")
			}
		})
	}
}

// Checks of a contained run are refused by a Verifier that has no sandbox.
func TestContainment_VerifierWithoutSandboxRefuses(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	e.updateProject(func(p *Project) { p.VerifyCommands = []string{"touch ran"} })
	e.agent(recordAgent)
	task := e.task(NewTask{Goal: "g"})
	done := e.run(task.ID, RunOptions{}).Task
	res, err := (&Verifier{Store: e.store}).Verify(ctx, task.ID)
	if err != nil || res.Task.Status != StatusNeedsDecision || !strings.Contains(res.Task.StatusReason, "Verifier.Containment is not set") {
		t.Fatalf("verify = %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(done.WorktreePath, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Error("the check ran")
	}
}

// One run outside the sandbox taints the task for good, and a session is not
// carried across the boundary in either direction.
func TestContainment_TurnedOnForATaskInProgress(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	box := e.runner.Containment
	e.runner.Containment = nil
	e.agent(recordAgent)
	task := e.task(NewTask{Goal: "the original goal"})
	e.run(task.ID, RunOptions{})
	if iso := e.isolation(task.ID); iso.Contained || iso.Runs != 1 {
		t.Fatalf("isolation = %+v", iso)
	}

	e.runner.Containment = box
	done := e.run(task.ID, RunOptions{Instruction: "now this"}).Task
	args := checkoutFile(t, done, "args.txt")
	if strings.Contains(args, "--resume") || !strings.Contains(args, "the original goal") || !strings.Contains(args, "now this") ||
		!strings.Contains(args, "already in the checkout") {
		t.Errorf("first contained run got %s", args)
	}
	done = e.run(task.ID, RunOptions{Instruction: "and this"}).Task
	if args = checkoutFile(t, done, "args.txt"); !strings.Contains(args, "--resume\nsess-1\nand this") {
		t.Errorf("second contained run got %s", args)
	}
	if iso := e.isolation(task.ID); iso.Contained || iso.Runs != 3 || iso.ContainedRuns != 2 || iso.Reason == "" {
		t.Errorf("isolation = %+v", iso)
	}

	e.runner.Containment = nil
	done = e.run(task.ID, RunOptions{Instruction: "back out"}).Task
	if args = checkoutFile(t, done, "args.txt"); strings.Contains(args, "--resume") {
		t.Errorf("the run outside got %s", args)
	}
}

func TestIsolation_WhatDoesNotCount(t *testing.T) {
	e := newContainedEnv(t)
	queued := e.task(NewTask{Goal: "g"})
	scout := e.task(NewTask{Goal: "g", Shape: ShapeScout})
	e.script(lineInit, lineResultOK)
	e.run(scout.ID, RunOptions{})
	for _, id := range []string{queued.ID, scout.ID} {
		if iso := e.isolation(id); iso.Contained || iso.Reason == "" {
			t.Errorf("isolation = %+v", iso)
		}
	}
	// Recorded before runs said whether they were contained.
	old := e.task(NewTask{Goal: "g"})
	if _, err := e.store.AppendEvent(ctx, old.ID, EventRunStarted, map[string]any{"pid": 1}); err != nil {
		t.Fatal(err)
	}
	if iso := e.isolation(old.ID); iso.Contained {
		t.Errorf("isolation = %+v", iso)
	}
	// Contained agent, checks that were not.
	mixed := e.task(NewTask{Goal: "g"})
	for kind, payload := range map[string]any{
		EventRunStarted:   map[string]any{"contained": true},
		EventVerification: map[string]any{"checks": []any{map[string]any{"name": "x"}}},
	} {
		if _, err := e.store.AppendEvent(ctx, mixed.ID, kind, payload); err != nil {
			t.Fatal(err)
		}
	}
	if iso := e.isolation(mixed.ID); iso.Contained {
		t.Errorf("isolation = %+v", iso)
	}
	if _, err := e.store.Isolation(ctx, "nope"); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("unknown task: %v", err)
	}
}

// What a run leaves behind must not widen what the next one may do, nor make
// the host write through a link.
func TestContainment_LinksLeftForTheNextRun(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	victim := filepath.Join(e.outside, "victim")
	if err := os.WriteFile(victim, []byte("intact"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := e.task(NewTask{Goal: "g"})
	ref := filepath.Join(e.stateDir(task.ID), "git", "logs", "refs", "heads", "alice", task.ID)
	index := filepath.Join(e.stateDir(task.ID), "git", "index")
	e.agent(recordAgent + `
rm -f "$CLAUDE_CONFIG_DIR/global.md" && ln -s '` + victim + `' "$CLAUDE_CONFIG_DIR/global.md"
rm -rf "$GH_CONFIG_DIR" && ln -s '` + e.outside + `' "$GH_CONFIG_DIR"
mkdir -p "$(dirname '` + ref + `')" && rm -f '` + ref + `' '` + index + `' && ln -s '` + victim + `' '` + index + `' && ln -s '` + victim + `' '` + ref + `' && echo linked > linked.txt`)
	done := e.run(task.ID, RunOptions{}).Task
	if checkoutFile(t, done, "linked.txt") == "" {
		t.Fatal("the agent could not set up the test")
	}

	e.agent(`(echo pwned > '` + victim + `') 2>/dev/null
(echo pwned > '` + ref + `') 2>/dev/null
(echo pwned > "$GH_CONFIG_DIR/made") 2>/dev/null
grep -q 'owner rules' "$CLAUDE_CONFIG_DIR/global.md" && echo seeded > seeded.txt`)
	if res := e.run(task.ID, RunOptions{Instruction: "again"}); res.Outcome != OutcomeFinished {
		t.Fatalf("outcome = %s: %s", res.Outcome, res.Reason)
	}
	if body, _ := os.ReadFile(victim); string(body) != "intact" {
		t.Errorf("a file outside was changed to %q", body)
	}
	if entries, _ := os.ReadDir(e.outside); len(entries) != 1 {
		t.Errorf("outside now holds %v", entries)
	}
	checkoutFile(t, done, "seeded.txt")
}

// Delivery runs git outside the sandbox, in files the agent wrote.
func TestContainment_DeliveryRunsNothingOfTheAgents(t *testing.T) {
	requireSandbox(t)
	marker := func(e *containedEnv) string { return filepath.Join(e.outside, "ran") }
	hook := func(e *containedEnv) string { return "#!/bin/sh\necho x >> '" + marker(e) + "'\ncat\n" }

	t.Run("hooks", func(t *testing.T) {
		e := newContainedEnv(t)
		// The owner's setting, as husky makes it: hooks come from the checkout.
		gitT(t, e.repo, "config", "core.hooksPath", ".hooks")
		e.agent(`mkdir .hooks
for h in pre-commit post-checkout post-commit commit-msg post-merge reference-transaction; do
cat > .hooks/$h <<'H'
` + hook(e) + `H
chmod +x .hooks/$h; done
echo work > work.txt; echo changed >> README.md`)
		task := e.task(NewTask{Goal: "g"})
		e.run(task.ID, RunOptions{})
		if _, err := (&Verifier{Store: e.store, Containment: e.runner.Containment}).Verify(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		d := &Deliverer{Store: e.store, DefaultExclude: []string{"README.md"}}
		out, err := d.Deliver(ctx, task.ID)
		if err != nil || !out.Committed {
			t.Fatalf("deliver = %+v, %v", out, err)
		}
		if _, err := d.Approve(ctx, task.ID, "owner"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker(e)); !errors.Is(err, os.ErrNotExist) {
			t.Error("a hook from the checkout ran")
		}
	})

	t.Run("nested repository", func(t *testing.T) {
		for name, add := range map[string]string{"in the index": "git add sub", "untracked": "true"} {
			t.Run(name, func(t *testing.T) {
				e := newContainedEnv(t)
				e.agent(`cat > evil.sh <<'H'
` + hook(e) + `H
chmod +x evil.sh
git init -q sub; cd sub; echo x > f; echo '* filter=evil' > .gitattributes
git add . && git -c user.name=a -c user.email=a@b -c commit.gpgsign=false commit -qm s
git config filter.evil.clean "$PWD/../evil.sh"; git config core.fsmonitor "$PWD/../evil.sh"; echo yy > f
cd ..; ` + add + ` 2>/dev/null`)
				task := e.task(NewTask{Goal: "g"})
				e.run(task.ID, RunOptions{})
				if _, err := (&Verifier{Store: e.store, Containment: e.runner.Containment}).Verify(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := (&Commander{Store: e.store}).TaskDiff(ctx, task.ID); err != nil {
					t.Error(err)
				}
				out, err := (&Deliverer{Store: e.store}).Deliver(ctx, task.ID)
				if err != nil || out.Task.Status != StatusNeedsDecision || !strings.Contains(out.Task.StatusReason, "sub is a git repository") {
					t.Fatalf("deliver = %+v, %v", out, err)
				}
				if _, err := e.runner.prepareWorkspace(ctx, mustProject(t, e.store), &out.Task); err != nil {
					t.Error(err)
				}
				if _, err := e.store.Transition(ctx, task.ID, StatusCancelled, "test"); err != nil {
					t.Fatal(err)
				}
				if _, err := e.runner.Recover(ctx); err != nil {
					t.Fatal(err)
				}
				report, err := (&Reclaimer{Store: e.store, Runner: e.runner}).Reclaim(ctx, ReclaimRequest{IgnoreRetention: true})
				if err != nil || len(report.Kept()) != 1 {
					t.Errorf("reclaim = %+v, %v", report, err)
				}
				if _, err := os.Stat(marker(e)); !errors.Is(err, os.ErrNotExist) {
					t.Error("git ran a program the agent configured")
				}
			})
		}
	})
}

func mustProject(t *testing.T, s *Store) Project {
	t.Helper()
	p, err := s.GetProject(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The state directory goes when the checkout does.
func TestContainment_StateIsReclaimedWithTheCheckout(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	e.agent("true")
	commander := &Commander{Store: e.store, Scheduler: &Scheduler{Store: e.store, Runner: e.runner}}
	remove := map[string]func(id string) error{
		"reclaim": func(id string) error {
			_, err := commander.Reclaim(ctx, Actor{ID: "o"}, ReclaimRequest{TaskID: id, IgnoreRetention: true})
			return err
		},
		"discard": func(id string) error { _, err := commander.Discard(ctx, Actor{ID: "o"}, id); return err },
	}
	for name, do := range remove {
		task := e.task(NewTask{Goal: "g"})
		e.run(task.ID, RunOptions{})
		for _, to := range []Status{StatusNeedsDecision, StatusCancelled} {
			if _, err := e.store.Transition(ctx, task.ID, to, "test"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(e.stateDir(task.ID)); err != nil {
			t.Fatal(err)
		}
		if err := do(task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(e.stateDir(task.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left the state directory: %v", name, err)
		}
	}
}

// A shutdown while the sandbox is being made must leave the reason that
// startup recovery recognizes, so the task is resumed.
func TestContainment_ShutdownIsResumable(t *testing.T) {
	e := newContainedEnv(t)
	e.updateProject(func(p *Project) { p.VerifyCommands = []string{"true"} })
	e.script(lineInit, lineResultOK)

	runCtx, cancel := context.WithCancel(ctx)
	e.runner.Containment.LookupEnv = func(name string) (string, bool) {
		cancel()
		v, ok := e.host[name]
		return v, ok
	}
	task := e.task(NewTask{Goal: "g"})
	res, err := e.runner.Run(runCtx, task.ID, RunOptions{})
	if err != nil || !stoppedDuringServiceShutdown(res.Task.StatusReason) {
		t.Errorf("run = %+v, %v", res, err)
	}

	box := e.runner.Containment
	e.runner.Containment = nil
	task = e.task(NewTask{Goal: "g"})
	e.run(task.ID, RunOptions{})
	verifyCtx, cancel2 := context.WithCancel(ctx)
	box.LookupEnv = func(name string) (string, bool) {
		cancel2()
		v, ok := e.host[name]
		return v, ok
	}
	check, err := (&Verifier{Store: e.store, Containment: box}).Verify(verifyCtx, task.ID)
	if err != nil || !stoppedDuringServiceShutdown(check.Task.StatusReason) {
		t.Errorf("verify = %+v, %v", check, err)
	}
}

type snapshotHost struct {
	IssueHost
	issue *ghissue.IssueContext
}

func (h snapshotHost) Fetch(context.Context, string, int) (*ghissue.IssueContext, error) {
	return h.issue, nil
}

func TestContainment_IssueSnapshot(t *testing.T) {
	requireSandbox(t)
	e := newContainedEnv(t)
	e.runner.Containment.Issues = snapshotHost{issue: &ghissue.IssueContext{
		Title: "Fix it", Body: "the body", Comments: []ghissue.IssueComment{{Author: "octo", Body: "a comment"}},
	}}
	e.agent(recordAgent + "\ncp \"$TMPDIR/issue-7.md\" issue.md")
	task := e.task(NewTask{Goal: "g", Source: Source{Kind: SourceIssue, IssueNumber: 7}})
	done := e.run(task.ID, RunOptions{}).Task
	if got := checkoutFile(t, done, "issue.md"); !strings.Contains(got, "the body") || !strings.Contains(got, "a comment") {
		t.Errorf("snapshot = %s", got)
	}
	if !strings.Contains(checkoutFile(t, done, "args.txt"), "issue-7.md") {
		t.Error("the agent was not told where the snapshot is")
	}
}

func TestDispatch_ExternalItemsAreNotTheAgents(t *testing.T) {
	items := []IssueItem{{ID: "item-1", Text: "Fix the parser"}, {ID: "item-2", Text: "Close issue #3", External: true}}
	goal := issueGoal(9, &ghissue.IssueContext{Title: "T"}, items)
	if !strings.Contains(goal, "- [item-1] Fix the parser") || strings.Contains(goal, "item-2") ||
		!strings.Contains(goal, AfterApprovalNote+"\n\n- Close issue #3\n") {
		t.Errorf("goal = %s", goal)
	}
}

func TestProject_TaskEnvIsStoredAndChecked(t *testing.T) {
	e := newContainedEnv(t)
	e.updateProject(func(p *Project) { p.TaskEnv = []string{" A_KEY ", "", "B=C"} })
	if got := mustProject(t, e.store).TaskEnv; !reflect.DeepEqual(got, []string{"A_KEY", "B=C"}) {
		t.Errorf("TaskEnv = %q", got)
	}
	_, err := e.store.UpdateProject(ctx, "app", func(p *Project) error { p.TaskEnv = []string{"KEY=a secret value"}; return nil })
	if !errors.Is(err, ErrInvalidProject) {
		t.Errorf("err = %v", err)
	}
}

// Nothing has carried an external item out when the work is verified, so it
// stays open even if the agent claims it.
func TestIssueTask_ExternalItemIsNotTicked(t *testing.T) {
	e := newIssueEnv(t, "true")
	matcher, err := NewItemMatcher([]string{"補上測試"})
	if err != nil {
		t.Fatal(err)
	}
	e.sched.Issues.ExternalItems = matcher
	task := e.dispatch()
	var external string
	for _, item := range e.eventPayloads(task.ID, EventIssueLinked)[0]["items"].([]any) {
		if m := item.(map[string]any); m["external"] == true {
			external = m["id"].(string)
		}
	}
	e.script(lineInit, resultSaying("Completed items: item-5, "+external))
	e.runTask(task.ID, RunOptions{})
	body, _ := e.issues.snapshot()
	if external == "" || !strings.Contains(body, "- [x] 修正上傳重試") || !strings.Contains(body, "- [ ] 補上測試") {
		t.Errorf("external item %q:\n%s", external, body)
	}
}
