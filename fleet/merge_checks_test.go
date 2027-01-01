package fleet

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// mergePaths are the ways an owner lands a delivered pull request: the
// dashboard and Telegram both reach one of them through the Commander.
var mergePaths = []struct {
	name  string
	setup func(e *deliveryEnv)
	land  func(e *deliveryEnv, id string) (Task, error)
}{
	{"direct-pr approve", func(e *deliveryEnv) { e.deliverer.DirectPRDoneOnMerge = true },
		func(e *deliveryEnv, id string) (Task, error) { return e.deliverer.Approve(ctx, id, "ck") }},
	{"direct-pr merge", func(e *deliveryEnv) { e.deliverer.DirectPRDoneOnMerge = true },
		func(e *deliveryEnv, id string) (Task, error) { return e.deliverer.Merge(ctx, id, "ck") }},
	{"direct-pr merge after done", nil,
		func(e *deliveryEnv, id string) (Task, error) { return e.deliverer.Merge(ctx, id, "ck") }},
	{"commander merge", func(e *deliveryEnv) { e.deliverer.DirectPRDoneOnMerge = true },
		func(e *deliveryEnv, id string) (Task, error) {
			return (&Commander{Store: e.store, Deliverer: e.deliverer}).Merge(ctx, Actor{ID: "ck", Via: "telegram"}, id)
		}},
}

func deliveredForMerge(t *testing.T, setup func(*deliveryEnv)) (*deliveryEnv, Task) {
	t.Helper()
	e := newDeliveryEnv(t, TrustDirectPR)
	if setup != nil {
		setup(e)
	}
	task := e.reviewReady("Add the feature")
	d := e.deliver(task.ID)
	if d.Task.PRNumber != 7 {
		t.Fatalf("delivery = %+v", d.Task)
	}
	return e, d.Task
}

func TestMerge_WaitsForPendingChecks(t *testing.T) {
	for _, path := range mergePaths {
		t.Run(path.name, func(t *testing.T) {
			e, task := deliveredForMerge(t, path.setup)
			e.forge.checks = []Check{{"Ruff / ruff", CheckPassed}, {"LINE bot tests / tests", CheckPending}}
			_, err := path.land(e, task.ID)
			var checksErr *PullRequestChecksError
			if !errors.As(err, &checksErr) || !errors.Is(err, ErrChecksPending) || errors.Is(err, ErrChecksFailed) {
				t.Fatalf("err = %v, want pending checks", err)
			}
			if !reflect.DeepEqual(checksErr.Pending, []string{"LINE bot tests / tests"}) || len(checksErr.Failed) != 0 || checksErr.Number != 7 {
				t.Fatalf("checks error = %+v", checksErr)
			}
			if len(e.forge.merged) != 0 {
				t.Fatal("a pull request with running checks must not be merged")
			}
			if after, _ := e.store.GetTask(ctx, task.ID); after.Status != task.Status {
				t.Fatalf("status = %s, want it left at %s", after.Status, task.Status)
			}
		})
	}
}

func TestMerge_RefusesFailedChecks(t *testing.T) {
	for _, path := range mergePaths {
		t.Run(path.name, func(t *testing.T) {
			e, task := deliveredForMerge(t, path.setup)
			e.forge.checks = []Check{{"tests", CheckFailed}, {"tests", CheckFailed}, {"lint", CheckPending}, {"docs", CheckSkipped}}
			_, err := path.land(e, task.ID)
			var checksErr *PullRequestChecksError
			if !errors.As(err, &checksErr) || !errors.Is(err, ErrChecksFailed) {
				t.Fatalf("err = %v, want failed checks", err)
			}
			if !reflect.DeepEqual(checksErr.Failed, []string{"tests"}) || !reflect.DeepEqual(checksErr.Pending, []string{"lint"}) {
				t.Fatalf("checks error = %+v", checksErr)
			}
			if msg := err.Error(); !strings.Contains(msg, "failed: tests") || !strings.Contains(msg, "still running: lint") {
				t.Errorf("message = %q", msg)
			}
			if len(e.forge.merged) != 0 {
				t.Fatal("a pull request with failed checks must not be merged")
			}
			if after, _ := e.store.GetTask(ctx, task.ID); after.Status != task.Status {
				t.Fatalf("status = %s, want it left at %s", after.Status, task.Status)
			}
		})
	}
}

func TestMerge_PassingOrNoChecksMergeAsBefore(t *testing.T) {
	for label, checks := range map[string][]Check{"no checks": nil, "all passed": {{"tests", CheckPassed}, {"docs", CheckSkipped}}} {
		for _, path := range mergePaths {
			t.Run(label+" "+path.name, func(t *testing.T) {
				e, task := deliveredForMerge(t, path.setup)
				e.forge.checks = checks
				final, err := path.land(e, task.ID)
				if err != nil || final.Status != StatusDone || !reflect.DeepEqual(e.forge.merged, []int{7}) {
					t.Fatalf("land = %s, %v, merged %v", final.Status, err, e.forge.merged)
				}
				if !reflect.DeepEqual(e.forge.checksAsks, []int{7}) {
					t.Errorf("checks asked for %v, want pull request 7 once", e.forge.checksAsks)
				}
			})
		}
	}
}

func TestMerge_ChecksThatCannotBeReadBlock(t *testing.T) {
	e, task := deliveredForMerge(t, func(e *deliveryEnv) { e.deliverer.DirectPRDoneOnMerge = true })
	e.forge.checksErr = errors.New("gh: network down")
	if _, err := e.deliverer.Merge(ctx, task.ID, "ck"); err == nil || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("err = %v", err)
	}
	if len(e.forge.merged) != 0 {
		t.Fatal("nothing may be merged when the checks are unknown")
	}
}

func TestMerge_NoMistakesWaitsForChecks(t *testing.T) {
	e := newDeliveryEnv(t, TrustNoMistakes, "test -f feature.txt")
	task := e.reviewReady("Rework billing")
	e.deliver(task.ID)
	e.forge.checks = []Check{{"ci", CheckPending}}
	if _, err := e.deliverer.Approve(ctx, task.ID, "ck"); !errors.Is(err, ErrChecksPending) {
		t.Fatalf("err = %v", err)
	}
	e.forge.checks = []Check{{"ci", CheckPassed}}
	if done, err := e.deliverer.Approve(ctx, task.ID, "ck"); err != nil || done.Status != StatusDone {
		t.Fatalf("approve = %s, %v", done.Status, err)
	}
}

func TestMerge_ProjectCanSkipChecks(t *testing.T) {
	e, task := deliveredForMerge(t, func(e *deliveryEnv) { e.deliverer.DirectPRDoneOnMerge = true })
	if _, err := e.store.UpdateProject(ctx, "web", func(p *Project) error {
		p.SkipMergeChecks = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if p, err := e.store.GetProject(ctx, "web"); err != nil || !p.SkipMergeChecks {
		t.Fatalf("project = %+v, %v: SkipMergeChecks must be stored", p, err)
	}
	e.forge.checks = []Check{{"tests", CheckFailed}}
	if final, err := e.deliverer.Merge(ctx, task.ID, "ck"); err != nil || final.Status != StatusDone {
		t.Fatalf("merge = %s, %v", final.Status, err)
	}
	if len(e.forge.checksAsks) != 0 {
		t.Error("a project that skips merge checks must not ask for them")
	}
}

func TestGitHubForge_PullRequestChecks(t *testing.T) {
	bin, dir := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
: > "$FAKE_GH_DIR/args"
for a in "$@"; do printf '%s\n' "$a" >> "$FAKE_GH_DIR/args"; done
cat "$FAKE_GH_DIR/stdout"
exit "${FAKE_GH_EXIT:-0}"
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_GH_DIR", dir)
	reply := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	forge := GitHub{}

	reply(`[{"bucket":"pass","name":"ruff","workflow":"Ruff"},{"bucket":"pending","name":"tests","workflow":"LINE bot tests"},` +
		`{"bucket":"fail","name":"build","workflow":""},{"bucket":"cancel","name":"e2e","workflow":"e2e"},{"bucket":"skipping","name":"docs"}]`)
	t.Setenv("FAKE_GH_EXIT", "8") // gh's exit status while checks are pending
	checks, err := forge.PullRequestChecks(ctx, t.TempDir(), 144)
	if err != nil {
		t.Fatalf("PullRequestChecks: %v", err)
	}
	want := []Check{{"Ruff / ruff", CheckPassed}, {"LINE bot tests / tests", CheckPending}, {"build", CheckFailed}, {"e2e", CheckFailed}, {"docs", CheckSkipped}}
	if !reflect.DeepEqual(checks, want) {
		t.Errorf("checks = %+v, want %+v", checks, want)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "args"))
	if got, want := string(b), "pr\nchecks\n144\n--json\nname,workflow,bucket\n"; got != want {
		t.Errorf("gh args = %q, want %q", got, want)
	}

	t.Setenv("FAKE_GH_EXIT", "0")
	reply("[]")
	if checks, err := forge.PullRequestChecks(ctx, t.TempDir(), 1); err != nil || len(checks) != 0 {
		t.Errorf("no checks = %+v, %v", checks, err)
	}

	t.Setenv("FAKE_GH_EXIT", "1")
	reply("no checks reported on the 'alice/abc' branch\n")
	if checks, err := forge.PullRequestChecks(ctx, t.TempDir(), 1); err != nil || len(checks) != 0 {
		t.Errorf("no checks reported = %+v, %v", checks, err)
	}
	reply("HTTP 401: Bad credentials\n")
	if _, err := forge.PullRequestChecks(ctx, t.TempDir(), 1); err == nil || !strings.Contains(err.Error(), "Bad credentials") {
		t.Errorf("a failing gh must be an error: %v", err)
	}
}

var _ Forge = GitHub{}
var _ Forge = (*fakeForge)(nil)
