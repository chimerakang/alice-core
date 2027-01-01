package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// agentEnv is the environment the n-th fake agent was started with.
func (e *runnerEnv) agentEnv(n int) map[string]string {
	e.t.Helper()
	return readEnvFile(e.t, filepath.Join(e.dir, fmt.Sprintf("env.%d", n)))
}

func readEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m := envMap(strings.Split(strings.TrimSpace(string(b)), "\n"))
	// The shells that record the environment set these themselves.
	for _, name := range []string{"_", "PWD", "OLDPWD", "SHLVL"} {
		delete(m, name)
	}
	return m
}

func setVars(entries ...string) EnvFunc {
	return func(_ context.Context, _ Project, _ Task, base []string) ([]string, error) {
		return append(base, entries...), nil
	}
}

// useEnvironments sets one value on both sides, as an embedder does.
func useEnvironments(e *runnerEnv, v *Verifier, provide EnvFunc) {
	e.runner.Environments = NewEnvironments(provide)
	v.Environments = e.runner.Environments
}

func dumpEnv(t *testing.T) (command, path string) {
	path = filepath.Join(t.TempDir(), "verify-env")
	return "env > '" + path + "'", path
}

func TestEnvironment_AgentAndEveryCheckGetTheSame(t *testing.T) {
	first, firstPath := dumpEnv(t)
	second, secondPath := dumpEnv(t)
	e, v := newVerifyEnv(t, first, second)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("HOST_ONLY", "dropped")
	calls := 0
	useEnvironments(e, v, func(_ context.Context, p Project, task Task, base []string) ([]string, error) {
		calls++
		if p.ID != "app" || task.ID == "" {
			t.Errorf("provider got project %q, task %q", p.ID, task.ID)
		}
		var env []string
		for _, entry := range base {
			if strings.HasPrefix(entry, "CLAUDECODE=") {
				t.Error("the base must already be cleaned")
			}
			if !strings.HasPrefix(entry, "HOST_ONLY=") {
				env = append(env, entry)
			}
		}
		// A different answer each time shows whether the result is shared.
		return append(env, fmt.Sprintf("TOOL_HOME=/tools/%d", calls), "ALICE_SKIP_HOOKS=0",
			"CLAUDECODE=1", "CLAUDE_CODE_ENTRYPOINT=cli", "CLAUDE_AGENT_SDK_VERSION=1",
			"CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING=1"), nil
	})
	task := e.finishedTask(NewTask{})
	if res, err := v.Verify(ctx, task.ID); err != nil || !res.Passed {
		t.Fatalf("Verify = %+v, %v", res, err)
	}

	agent := e.agentEnv(1)
	if agent["TOOL_HOME"] != "/tools/1" || agent["ALICE_SKIP_HOOKS"] != "1" {
		t.Errorf("agent environment = %v", agent)
	}
	for _, name := range []string{"HOST_ONLY", "CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_AGENT_SDK_VERSION",
		"CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING"} {
		if _, ok := agent[name]; ok {
			t.Errorf("%s reached the agent", name)
		}
	}
	for _, path := range []string{firstPath, secondPath} {
		if got := readEnvFile(t, path); !reflect.DeepEqual(got, agent) {
			t.Errorf("check environment differs from the agent's:\n%v\n%v", got, agent)
		}
	}
	if calls != 1 {
		t.Errorf("provider was called %d times, want once per run", calls)
	}

	events := e.eventPayloads(task.ID, EventEnvironment)
	if len(events) != 2 || events[0]["for"] != "agent" || events[1]["for"] != "verify" {
		t.Fatalf("events = %v", events)
	}
	for _, ev := range events {
		if ev["applied"] != true || !reflect.DeepEqual(ev["set"], []any{"TOOL_HOME"}) ||
			!reflect.DeepEqual(ev["removed"], []any{"HOST_ONLY"}) {
			t.Errorf("event = %v", ev)
		}
	}
}

func TestEnvironment_NotProvidedChangesNothing(t *testing.T) {
	command, path := dumpEnv(t)
	e, v := newVerifyEnv(t, command)
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("HOST_ONLY", "kept")
	task := e.finishedTask(NewTask{})
	if res, err := v.Verify(ctx, task.ID); err != nil || !res.Passed {
		t.Fatalf("Verify = %+v, %v", res, err)
	}
	if env := e.agentEnv(1); env["HOST_ONLY"] != "kept" || env["CLAUDECODE"] != "" {
		t.Errorf("agent environment = %v", env)
	}
	// Checks inherit the host's environment as it is.
	if env := readEnvFile(t, path); env["HOST_ONLY"] != "kept" || env["CLAUDECODE"] != "1" {
		t.Errorf("check environment = %v", env)
	}
	if events := e.eventPayloads(task.ID, EventEnvironment); len(events) != 0 {
		t.Errorf("events = %v", events)
	}
}

func TestEnvironment_UnchangedBaseIsReportedAsNotApplied(t *testing.T) {
	e, v := newVerifyEnv(t, "true")
	useEnvironments(e, v, setVars())
	task := e.finishedTask(NewTask{})
	events := e.eventPayloads(task.ID, EventEnvironment)
	if len(events) != 1 || events[0]["applied"] != false {
		t.Errorf("events = %v", events)
	}
}

func TestEnvironment_BadResultFailsTheRun(t *testing.T) {
	cases := map[string]struct {
		provide EnvFunc
		want    string
	}{
		"error": {func(context.Context, Project, Task, []string) ([]string, error) {
			return nil, errors.New("godot is not installed")
		}, "could not prepare the project environment: godot is not installed"},
		"empty": {func(context.Context, Project, Task, []string) ([]string, error) { return nil, nil },
			"the provider returned no variables"},
		"malformed": {func(context.Context, Project, Task, []string) ([]string, error) {
			return []string{"A=1", "s3cret-value"}, nil
		}, "entry 2 is not a valid KEY=value pair"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e, v := newVerifyEnv(t, "true")
			useEnvironments(e, v, tc.provide)
			e.script(lineInit, lineResultOK)
			task := e.task(NewTask{})
			res := e.run(task.ID, RunOptions{})
			if res.Outcome != OutcomeFailed || res.Task.Status != StatusFailed || !strings.Contains(res.Task.StatusReason, tc.want) {
				t.Errorf("result = %s (%s)", res.Task.Status, res.Task.StatusReason)
			}
			if strings.Contains(res.Reason, "s3cret-value") {
				t.Error("the reason quotes the entry")
			}
			if n := e.invocations(); n != 0 {
				t.Errorf("the agent was started %d times", n)
			}
		})
	}
}

// A shutdown while the environment is being prepared is not the task's fault.
func TestEnvironment_ShutdownWhilePreparing(t *testing.T) {
	e, _ := newVerifyEnv(t)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	e.runner.Environments = NewEnvironments(func(ctx context.Context, _ Project, _ Task, _ []string) ([]string, error) {
		cancel()
		return nil, ctx.Err()
	})
	task := e.task(NewTask{})
	res, err := e.runner.Run(runCtx, task.ID, RunOptions{})
	if err != nil || res.Task.Status != StatusNeedsDecision || res.Reason != runnerStoppedPrefix+"context canceled" {
		t.Errorf("result = %+v, %v", res, err)
	}
}

// Without the agent's environment at hand the verifier asks again, and an
// error stops the task rather than running the checks in the host's.
func TestEnvironment_ErrorBeforeVerification(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	e, v := newVerifyEnv(t, "touch '"+ran+"'")
	task := e.finishedTask(NewTask{})
	v.Environments = NewEnvironments(func(context.Context, Project, Task, []string) ([]string, error) {
		return nil, errors.New("settings unreadable")
	})
	res, err := v.Verify(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Passed || res.Retry || res.Task.Status != StatusNeedsDecision ||
		res.Task.StatusReason != "verification could not run: could not prepare the project environment: settings unreadable" {
		t.Errorf("result = %+v", res)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Error("a check ran without its environment")
	}
}

func TestEnvironment_ProjectsDoNotAffectEachOther(t *testing.T) {
	dir := t.TempDir()
	command := `env > "` + dir + `/$PROJECT_NAME"`
	e, v := newVerifyEnv(t, command)
	if _, err := e.store.RegisterProject(ctx, Project{RepoPath: newRepo(t, "other"), VerifyCommands: []string{command}}); err != nil {
		t.Fatal(err)
	}
	useEnvironments(e, v, func(_ context.Context, p Project, _ Task, base []string) ([]string, error) {
		return append(base, "PROJECT_NAME="+p.ID, "ONLY_"+p.ID+"=yes"), nil
	})
	// Both agents finish before either is verified.
	app := e.finishedTask(NewTask{ProjectID: "app"})
	other := e.finishedTask(NewTask{ProjectID: "other"})
	for _, task := range []Task{app, other} {
		if res, err := v.Verify(ctx, task.ID); err != nil || !res.Passed {
			t.Fatalf("Verify = %+v, %v", res, err)
		}
	}
	for i, id := range []string{"app", "other"} {
		foreign := "ONLY_" + []string{"other", "app"}[i]
		for who, env := range map[string]map[string]string{"agent": e.agentEnv(i + 1), "check": readEnvFile(t, filepath.Join(dir, id))} {
			if env["PROJECT_NAME"] != id || env["ONLY_"+id] != "yes" || env[foreign] != "" {
				t.Errorf("%s of %s: PROJECT_NAME=%q, %s=%q", who, id, env["PROJECT_NAME"], foreign, env[foreign])
			}
		}
	}
}

func TestEnvironment_ValuesAreNotRecorded(t *testing.T) {
	const secret = "s3cret-value-123"
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	e, v := newVerifyEnv(t, `test -n "$API_TOKEN"`)
	useEnvironments(e, v, setVars("API_TOKEN="+secret))
	task := e.finishedTask(NewTask{})
	if res, err := v.Verify(ctx, task.ID); err != nil || !res.Passed {
		t.Fatalf("Verify = %+v, %v", res, err)
	}
	events, err := e.store.ListEvents(ctx, task.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	recorded, _ := json.Marshal(events)
	payloads := ""
	for _, ev := range events {
		payloads += string(ev.Payload)
	}
	if !strings.Contains(payloads, "API_TOKEN") {
		t.Error("the variable's name is not recorded")
	}
	if strings.Contains(payloads+string(recorded), secret) {
		t.Error("an event holds the value")
	}
	if logged.Len() == 0 || strings.Contains(logged.String(), secret) {
		t.Errorf("log = %s", logged.String())
	}
}

func TestEnvironment_CodexScout(t *testing.T) {
	e, v := newVerifyEnv(t)
	e.runner.CodexScoutBinary = e.runner.Binary
	useEnvironments(e, v, setVars("TOOL_HOME=/tools", "CLAUDECODE=1"))
	e.script(`{"type":"thread.started","thread_id":"x"}`,
		`{"type":"item.completed","item":{"type":"agent_message","text":"Findings"}}`,
		`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`)
	task := e.task(NewTask{Shape: ShapeScout})
	if res := e.run(task.ID, RunOptions{}); res.Outcome != OutcomeFinished {
		t.Fatalf("result = %+v", res)
	}
	if env := e.agentEnv(1); env["TOOL_HOME"] != "/tools" || env["CLAUDECODE"] != "" {
		t.Errorf("Codex environment = %v", env)
	}
	if res, err := v.Verify(ctx, task.ID); err != nil || !res.Passed {
		t.Errorf("Verify = %+v, %v", res, err)
	}
	if n := len(e.runner.Environments.runs); n != 0 {
		t.Errorf("%d environments kept after verification", n)
	}
}

// The scheduler's verifier uses the runner's environments whether it was
// built by default or set without any, and a retry prepares a fresh one.
func TestEnvironment_SchedulerSharesItAcrossRetries(t *testing.T) {
	for name, verifier := range map[string]*Verifier{"default": nil, "without environments": {}} {
		t.Run(name, func(t *testing.T) {
			e, _ := newVerifyEnv(t, `test "$ROUND" = 2`)
			round := 0
			e.runner.Environments = NewEnvironments(func(_ context.Context, _ Project, _ Task, base []string) ([]string, error) {
				round++
				return append(base, fmt.Sprintf("ROUND=%d", round)), nil
			})
			if verifier != nil {
				verifier.Store = e.store
			}
			s := &Scheduler{Store: e.store, Runner: e.runner, Verifier: verifier}
			e.script(lineInit, lineResultOK)
			task := e.task(NewTask{})
			res, err := s.RunTask(ctx, task.ID, RunOptions{})
			if err != nil || res.Task.Status != StatusReviewReady {
				t.Fatalf("result = %+v, %v", res, err)
			}
			if round != 2 || e.agentEnv(2)["ROUND"] != "2" {
				t.Errorf("prepared %d times, second agent had ROUND=%q", round, e.agentEnv(2)["ROUND"])
			}
		})
	}
}
