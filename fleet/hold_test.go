package fleet

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustHold(t *testing.T, store *Store, in NewTask, hold Hold) Task {
	t.Helper()
	if in.ProjectID == "" {
		in.ProjectID = "app"
	}
	if in.Goal == "" && in.Source.Kind != SourceIssue {
		in.Goal = "do the thing"
	}
	if hold.Reason == "" {
		hold.Reason = "waiting on #309"
	}
	task, created, err := store.CreateHeldTask(ctx, in, hold)
	if err != nil || !created {
		t.Fatalf("CreateHeldTask: created %v, %v", created, err)
	}
	return task
}

func issueTask(number int) NewTask {
	return NewTask{ProjectID: "app", Goal: "first reading", Source: Source{Kind: SourceIssue, IssueNumber: number}}
}

func ids(tasks []Task) []string {
	out := []string{}
	for _, t := range tasks {
		out = append(out, t.ID)
	}
	return out
}

func eventsOf(t *testing.T, store *Store, taskID string) (types []string, events []Event) {
	t.Helper()
	events, err := store.ListEvents(ctx, taskID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		types = append(types, ev.Type)
	}
	return types, events
}

// A held task is not started, takes no slot and holds back neither the tasks
// behind it nor those of a serial project. Released, it runs as usual.
func TestHold_SchedulerLeavesHeldTasksAlone(t *testing.T) {
	e := newRunnerEnv(t)
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error { p.Serial, p.MaxConcurrent = true, 1; return nil }); err != nil {
		t.Fatal(err)
	}
	e.script(lineInit, lineResultOK)
	held := mustHold(t, e.store, NewTask{Priority: 100}, Hold{})
	other := e.task(NewTask{})
	s := e.scheduler(1)

	started, err := s.Tick(ctx)
	if err != nil || !reflect.DeepEqual(started, []string{other.ID}) {
		t.Fatalf("started %v, %v; want only the queued task", started, err)
	}
	s.Wait()
	if _, err := e.runner.Run(ctx, held.ID, RunOptions{}); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("Runner.Run on a held task: %v", err)
	}
	if err := s.Go(ctx, held.ID, RunOptions{}); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("Scheduler.Go on a held task: %v", err)
	}
	if got, _ := e.store.GetTask(ctx, held.ID); got.Status != StatusHeld || e.invocations() != 1 {
		t.Fatalf("held task is %s after %d runs", got.Status, e.invocations())
	}

	// The other task now waits on the owner and, the project being serial,
	// would hold this one back; the usual rules apply after a release.
	if got, _ := e.store.GetTask(ctx, other.ID); got.Status != StatusReviewReady {
		t.Fatalf("other task is %s", got.Status)
	}
	if _, err := e.store.ReleaseTask(ctx, held.ID, Release{}); err != nil {
		t.Fatal(err)
	}
	if started, _ := s.Tick(ctx); len(started) != 0 {
		t.Fatalf("a released task must obey Project.Serial, started %v", started)
	}
	walk(t, e.store, other.ID, StatusDone)
	e.runUntilIdle(s)
	if got, _ := e.store.GetTask(ctx, held.ID); got.Status != StatusReviewReady {
		t.Fatalf("released task is %s (%s)", got.Status, got.StatusReason)
	}
}

func TestHold_CreateUpdateAndRead(t *testing.T) {
	store := storeWithProject(t)
	clock := &settableClock{now: time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)}
	store.now = clock.Now

	task := mustHold(t, store, issueTask(312), Hold{Reason: " waiting on #309 ", Data: json.RawMessage(`{"blockers": [{"issue": 309}]}`)})
	if task.Status != StatusHeld || task.StatusReason != "waiting on #309" || task.Hold == nil ||
		task.Hold.Reason != "waiting on #309" || string(task.Hold.Data) != `{"blockers":[{"issue":309}]}` || !task.Hold.CheckedAt.Equal(clock.Now()) {
		t.Fatalf("task = %+v, hold = %+v", task, task.Hold)
	}
	if got, err := store.GetTask(ctx, task.ID); err != nil || !reflect.DeepEqual(got, task) {
		t.Fatalf("stored %+v, %v", got, err)
	}

	// The same answer again: checked, but nothing new to record.
	clock.Advance(time.Minute)
	same, err := store.UpdateHold(ctx, task.ID, Hold{Reason: "waiting on #309", Data: json.RawMessage(`{"blockers":[ {"issue":309} ]}`)})
	if err != nil || !same.Hold.CheckedAt.Equal(clock.Now()) || !same.UpdatedAt.Equal(task.UpdatedAt) {
		t.Fatalf("unchanged hold: %+v, %v", same.Hold, err)
	}
	clock.Advance(time.Minute)
	changed, err := store.UpdateHold(ctx, task.ID, Hold{Reason: "waiting on #310"})
	if err != nil || changed.StatusReason != "waiting on #310" || changed.Hold.Data != nil || !changed.UpdatedAt.Equal(clock.Now()) {
		t.Fatalf("changed hold: %+v, %v", changed, err)
	}
	types, events := eventsOf(t, store, task.ID)
	if !reflect.DeepEqual(types, []string{EventStatus, EventHold, EventHold}) {
		t.Fatalf("events = %v", types)
	}
	if got := string(events[0].Payload); got != `{"from":"","to":"held","reason":"waiting on #309"}` {
		t.Errorf("status event = %s", got)
	}
	if got := string(events[1].Payload); got != `{"reason":"waiting on #309","data":{"blockers":[{"issue":309}]}}` {
		t.Errorf("hold event = %s", got)
	}

	for name, hold := range map[string]Hold{"no reason": {}, "bad data": {Reason: "x", Data: json.RawMessage(`{`)}, "key on an issue": {Reason: "x", Key: "k"}} {
		if _, _, err := store.CreateHeldTask(ctx, issueTask(1), hold); !errors.Is(err, ErrInvalidTask) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := store.CreateHeldTask(ctx, NewTask{ProjectID: "nope", Goal: "x"}, Hold{Reason: "x"}); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("unknown project: %v", err)
	}
	queued := mustCreate(t, store, NewTask{})
	if _, err := store.UpdateHold(ctx, queued.ID, Hold{Reason: "x"}); !errors.Is(err, ErrNotHeld) || queued.Hold != nil {
		t.Errorf("a queued task has no hold: %v", err)
	}
}

func TestHold_ListFilters(t *testing.T) {
	store := storeWithProject(t)
	store.now = tickingClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	a := mustHold(t, store, NewTask{}, Hold{Reason: "deps", Data: json.RawMessage(`{"blockers":[{"issue":309,"state":"open"}]}`)})
	b := mustHold(t, store, NewTask{}, Hold{Reason: "deps", Data: json.RawMessage(`{"issue":[308,310]}`)})
	c := mustHold(t, store, NewTask{}, Hold{Reason: "a window"})
	q := mustCreate(t, store, NewTask{})

	for name, tc := range map[string]struct {
		filter TaskFilter
		want   []string
	}{
		"held":             {TaskFilter{Statuses: []Status{StatusHeld}}, []string{c.ID, b.ID, a.ID}},
		"any hold":         {TaskFilter{Hold: &HoldFilter{}}, []string{c.ID, b.ID, a.ID}},
		"runnable":         {TaskFilter{Statuses: []Status{StatusQueued}}, []string{q.ID}},
		"reason":           {TaskFilter{Hold: &HoldFilter{Reason: "deps"}}, []string{b.ID, a.ID}},
		"nested member":    {TaskFilter{Hold: &HoldFilter{Field: "issue", Value: "309"}}, []string{a.ID}},
		"list member":      {TaskFilter{Hold: &HoldFilter{Field: "issue", Value: "310"}}, []string{b.ID}},
		"other field":      {TaskFilter{Hold: &HoldFilter{Field: "state", Value: "309"}}, []string{}},
		"reason and field": {TaskFilter{Hold: &HoldFilter{Reason: "a window", Field: "issue", Value: "309"}}, []string{}},
		"project":          {TaskFilter{ProjectID: "nope", Hold: &HoldFilter{}}, []string{}},
	} {
		got, err := store.ListTasks(ctx, tc.filter)
		if err != nil || !reflect.DeepEqual(ids(got), tc.want) {
			t.Errorf("%s: %v, %v; want %v", name, ids(got), err, tc.want)
		}
		if n, err := store.CountTasks(ctx, tc.filter); err != nil || n != len(tc.want) {
			t.Errorf("%s: count %d, %v", name, n, err)
		}
	}
}

// The release changes the task and its status together, or not at all.
func TestRelease_UpdatesTheTaskInOneTransaction(t *testing.T) {
	store := storeWithProject(t)
	task := mustHold(t, store, issueTask(312), Hold{})
	goal, model, priority, budget := "second reading", "opus", 7, Limit{Tokens: 1000}
	link := issueLink{Number: 312, Title: "t", Items: []IssueItem{{ID: "item-1", Text: "x"}}}

	// The last event cannot be stored; everything before it is undone.
	_, err := store.ReleaseTask(ctx, task.ID, Release{Goal: &goal, Events: []NewEvent{{EventIssueLinked, link}, {"bad", func() {}}}})
	if err == nil {
		t.Fatal("an event that cannot be encoded must fail the release")
	}
	if got, _ := store.GetTask(ctx, task.ID); !reflect.DeepEqual(got, task) {
		t.Fatalf("a failed release left %+v", got)
	}
	if types, _ := eventsOf(t, store, task.ID); len(types) != 2 {
		t.Fatalf("a failed release left events %v", types)
	}

	got, err := store.ReleaseTask(ctx, task.ID, Release{
		Reason: "dependencies met", Goal: &goal, Model: &model, Priority: &priority, Budget: &budget,
		Events: []NewEvent{{EventIssueLinked, link}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusQueued || got.StatusReason != "dependencies met" || got.Hold != nil || got.Goal != goal ||
		got.Model != model || got.Priority != priority || got.Budget != budget || !got.CreatedAt.Equal(task.CreatedAt) {
		t.Fatalf("released task = %+v", got)
	}
	types, events := eventsOf(t, store, task.ID)
	if !reflect.DeepEqual(types, []string{EventStatus, EventHold, EventStatus, EventIssueLinked}) ||
		string(events[2].Payload) != `{"from":"held","to":"queued","reason":"dependencies met"}` {
		t.Fatalf("events = %v, release = %s", types, events[2].Payload)
	}
}

func TestRelease_KeepsWhatIsNotGivenAndValidatesTheRest(t *testing.T) {
	store := storeWithProject(t)
	in := NewTask{Goal: "as asked", Model: "sonnet", Priority: 3, Budget: Limit{CostUSD: 2}}
	task := mustHold(t, store, in, Hold{})
	empty := " "
	for name, rel := range map[string]Release{
		"empty goal":      {Goal: &empty},
		"negative budget": {Budget: &Limit{Tokens: -1}},
		"no event type":   {Events: []NewEvent{{}}},
		"status event":    {Events: []NewEvent{{Type: EventStatus}}},
	} {
		if _, err := store.ReleaseTask(ctx, task.ID, rel); !errors.Is(err, ErrInvalidTask) {
			t.Errorf("%s: %v", name, err)
		}
	}
	got, err := store.ReleaseTask(ctx, task.ID, Release{})
	if err != nil || got.StatusReason != "released" || got.Goal != in.Goal || got.Model != in.Model || got.Priority != 3 || got.Budget != in.Budget {
		t.Fatalf("released task = %+v, %v", got, err)
	}
	if _, err := store.ReleaseTask(ctx, "nope", Release{}); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("unknown task: %v", err)
	}
}

// inTwoProcesses calls fn n times at once, through two stores on one file.
func inTwoProcesses(t *testing.T, n int, fn func(i int, store *Store)) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.db")
	var stores [2]*Store
	for i := range stores {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		stores[i] = store
	}
	if _, err := stores[0].RegisterProject(ctx, Project{RepoPath: newRepo(t, "app")}); err != nil {
		t.Fatal(err)
	}
	// Made before the race, for callers that need a task to fight over.
	mustHold(t, stores[0], issueTask(1), Hold{})
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			fn(i, stores[i%2])
		}()
	}
	close(start)
	wg.Wait()
	return stores[0]
}

func TestRelease_OnlyOneCallerWins(t *testing.T) {
	const callers = 16
	errs := make([]error, callers)
	store := inTwoProcesses(t, callers, func(i int, s *Store) {
		held, err := s.ListTasks(ctx, TaskFilter{})
		if err == nil {
			_, err = s.ReleaseTask(ctx, held[0].ID, Release{})
		}
		errs[i] = err
	})
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		} else if !errors.Is(err, ErrNotHeld) {
			t.Errorf("a losing release: %v", err)
		}
	}
	tasks, _ := store.ListTasks(ctx, TaskFilter{})
	if won != 1 || len(tasks) != 1 || tasks[0].Status != StatusQueued {
		t.Fatalf("%d releases succeeded, tasks = %+v", won, tasks)
	}
	if types, _ := eventsOf(t, store, tasks[0].ID); !reflect.DeepEqual(types, []string{EventStatus, EventHold, EventStatus}) {
		t.Fatalf("events = %v", types)
	}
}

func TestHold_OneTaskPerSourceUnderConcurrency(t *testing.T) {
	const callers = 16
	got := make([]Task, callers)
	created := make([]bool, callers)
	store := inTwoProcesses(t, callers, func(i int, s *Store) {
		var err error
		if got[i], created[i], err = s.CreateHeldTask(ctx, issueTask(2), Hold{Reason: "r"}); err != nil {
			t.Errorf("CreateHeldTask: %v", err)
		}
	})
	n := 0
	for i := range got {
		if created[i] {
			n++
		}
		if got[i].ID != got[0].ID {
			t.Errorf("caller %d got task %s, want %s", i, got[i].ID, got[0].ID)
		}
	}
	if total, _ := store.CountTasks(ctx, TaskFilter{}); n != 1 || total != 2 {
		t.Fatalf("%d callers created a task, %d tasks stored", n, total)
	}
}

func TestHold_ExistingTaskOfTheSourceIsReturned(t *testing.T) {
	store := storeWithProject(t)
	again := func(in NewTask, key string) (Task, bool) {
		t.Helper()
		in.ProjectID, in.Goal = "app", "asked again"
		task, created, err := store.CreateHeldTask(ctx, in, Hold{Reason: "another reason", Key: key})
		if err != nil {
			t.Fatal(err)
		}
		return task, created
	}

	for name, tc := range map[string]struct {
		in  NewTask
		key string
	}{"issue": {issueTask(312), ""}, "key": {NewTask{}, "nightly"}} {
		first := mustHold(t, store, tc.in, Hold{Key: tc.key})
		if got, created := again(tc.in, tc.key); created || !reflect.DeepEqual(got, first) {
			t.Fatalf("%s: while held: created %v, %+v", name, created, got)
		}
		// Released, running or waiting on the owner, it is still the
		// source's task.
		if _, err := store.ReleaseTask(ctx, first.ID, Release{}); err != nil {
			t.Fatal(err)
		}
		if got, created := again(tc.in, tc.key); created || got.ID != first.ID || got.Status != StatusQueued {
			t.Fatalf("%s: once released: created %v, %+v", name, created, got)
		}
		walk(t, store, first.ID, StatusRunning, StatusFailed)
		second, created := again(tc.in, tc.key)
		if !created || second.ID == first.ID {
			t.Fatalf("%s: a source whose task has ended gets a new one", name)
		}
		// Retrying the first makes two. The second stays held until it ends.
		walk(t, store, first.ID, StatusQueued)
		if _, err := store.ReleaseTask(ctx, second.ID, Release{}); !errors.Is(err, ErrSourceBusy) {
			t.Fatalf("%s: release beside another task: %v", name, err)
		}
		walk(t, store, first.ID, StatusCancelled)
		if _, err := store.ReleaseTask(ctx, second.ID, Release{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	// An ordinary dispatch counts too, and manual tasks without a key never match.
	plain := mustCreate(t, store, issueTask(400))
	if got, created := again(issueTask(400), ""); created || got.ID != plain.ID {
		t.Fatalf("dispatched task not returned: %v, %+v", created, got)
	}
	if a, b := mustHold(t, store, NewTask{}, Hold{}), mustHold(t, store, NewTask{}, Hold{}); a.ID == b.ID {
		t.Fatal("manual tasks without a key are separate")
	}
}

func TestHold_BlocksADispatchOfTheSameIssue(t *testing.T) {
	e := newIssueEnv(t)
	held := mustHold(t, e.store, issueTask(42), Hold{})
	if _, err := e.tracker.Dispatch(ctx, "app", 42, DispatchOptions{}); !errors.Is(err, ErrIssueBusy) || !strings.Contains(err.Error(), held.ID) {
		t.Fatalf("Dispatch beside a held task: %v", err)
	}
}

// A released issue task is followed on its issue like a dispatched one.
func TestHold_ReleasedIssueTaskIsTracked(t *testing.T) {
	e := newIssueEnv(t, "true")
	e.script(lineInit, resultSaying("Done.\n\nCompleted items: item-5"))
	held := mustHold(t, e.store, issueTask(42), Hold{})
	link := issueLink{Number: 42, Items: []IssueItem{{ID: "item-5", Text: "修正上傳重試"}}}
	if _, err := e.store.ReleaseTask(ctx, held.ID, Release{Events: []NewEvent{{EventIssueLinked, link}}}); err != nil {
		t.Fatal(err)
	}
	e.runUntilIdle(e.sched)
	e.sched.Wait()
	body, comments := e.issues.snapshot()
	if !strings.Contains(body, "- [x] 修正上傳重試") || len(comments) != 2 {
		t.Fatalf("comments = %q, body:\n%s", comments, body)
	}
}

func TestHold_CancelIsFinal(t *testing.T) {
	e := newRunnerEnv(t)
	c := e.commander()
	me := Actor{ID: "ck"}
	cancelled := mustHold(t, e.store, issueTask(1), Hold{})
	discarded := mustHold(t, e.store, issueTask(2), Hold{})
	if got, err := c.Cancel(ctx, me, cancelled.ID, "not now"); err != nil || got.Status != StatusCancelled || got.StatusReason != "not now" || got.FinishedAt == nil || got.Hold != nil {
		t.Fatalf("Cancel: %+v, %v", got, err)
	}
	if got, err := c.Discard(ctx, me, discarded.ID); err != nil || got.Status != StatusCancelled {
		t.Fatalf("Discard: %+v, %v", got, err)
	}
	for _, id := range []string{cancelled.ID, discarded.ID} {
		if _, err := c.Release(ctx, me, id, Release{}); !errors.Is(err, ErrNotHeld) {
			t.Errorf("release after a cancel: %v", err)
		}
		if _, err := e.store.UpdateHold(ctx, id, Hold{Reason: "x"}); !errors.Is(err, ErrNotHeld) {
			t.Errorf("update after a cancel: %v", err)
		}
		if got, _ := e.store.GetTask(ctx, id); got.Status != StatusCancelled {
			t.Errorf("task is %s", got.Status)
		}
	}
}

func TestCommander_HoldAndRelease(t *testing.T) {
	e := newRunnerEnv(t)
	c := e.commander()
	me := Actor{ID: "ck", Via: "web"}
	req := HoldRequest{Task: issueTask(312), Hold: Hold{Reason: "deps"}}
	if _, _, err := c.Hold(ctx, Actor{}, req); !errors.Is(err, ErrNoActor) {
		t.Errorf("no actor: %v", err)
	}
	if _, _, err := c.Hold(ctx, me, req); !errors.Is(err, ErrNoVerifyCommands) {
		t.Errorf("no verify commands: %v", err)
	}
	req.AllowUnverified = true
	task, created, err := c.Hold(ctx, me, req)
	if err != nil || !created || task.Status != StatusHeld {
		t.Fatalf("Hold: %+v, %v, %v", task, created, err)
	}
	if again, created, err := c.Hold(ctx, me, req); err != nil || created || again.ID != task.ID {
		t.Fatalf("Hold again: %+v, %v, %v", again, created, err)
	}
	// None of the commands for other tasks gets around the hold.
	if _, err := c.Retry(ctx, me, task.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("Retry: %v", err)
	}
	if _, err := c.Reply(ctx, me, ReplyRequest{TaskID: task.ID, Text: "go"}); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("Reply: %v", err)
	}
	if _, err := c.Pass(ctx, me, task.ID); !errors.Is(err, ErrInvalidTransition) {
		t.Errorf("Pass: %v", err)
	}
	if got, err := c.Release(ctx, me, task.ID, Release{Reason: "deps met"}); err != nil || got.Status != StatusQueued {
		t.Fatalf("Release: %+v, %v", got, err)
	}
	if _, err := c.Release(ctx, me, task.ID, Release{}); !errors.Is(err, ErrNotHeld) {
		t.Errorf("Release twice: %v", err)
	}
	var log []string
	for _, a := range e.audit(AuditFilter{TaskID: task.ID}) {
		if a.Command == CmdHold || a.Command == CmdRelease {
			ok := "refused"
			if a.OK {
				ok = "ok"
			}
			log = append(log, a.Command+" "+ok+" "+a.Detail)
		}
	}
	want := []string{"release refused ", "release ok deps met",
		"hold ok issue #312" + unverifiedNote + " [existing task returned]", "hold ok issue #312" + unverifiedNote}
	if !reflect.DeepEqual(log, want) {
		t.Errorf("audit = %q, want %q", log, want)
	}
}

// Supervision sees a held task as neither cut off, stuck nor in need of the
// owner, and a restart leaves it exactly as it was.
func TestHold_SupervisionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fleet.db")
	e := newRunnerEnv(t)
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegisterProject(ctx, Project{RepoPath: e.repo}); err != nil {
		t.Fatal(err)
	}
	held := mustHold(t, store, issueTask(312), Hold{Data: json.RawMessage(`{"issue":309}`)})
	store.Close()

	if store, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	clock := &settableClock{now: time.Now().Add(1000 * day)}
	store.now = clock.Now
	e.store, e.runner.Store = store, store
	unchanged := func(after string) {
		t.Helper()
		if got, err := store.GetTask(ctx, held.ID); err != nil || !reflect.DeepEqual(got, held) {
			t.Fatalf("after %s: %+v, %v", after, got, err)
		}
	}
	unchanged("reopening")

	s := e.scheduler(1)
	s.StartupResumeLimit = 3
	s.OnRecovery = func(r RecoveryReport) { t.Errorf("recovery reported %+v", r) }
	stop := e.startScheduler(s)
	time.Sleep(10 * s.pollInterval())
	stop()
	unchanged("recovery and scheduling")

	if wakes := e.scan(e.watcher()); len(wakes) != 0 {
		t.Errorf("wakes = %+v", wakes)
	}
	unchanged("a watcher pass")

	rec := &Reconciler{Store: store, Issues: &fakeIssues{}, PullRequests: &fakePullRequests{}}
	if moved, err := rec.Scan(ctx); err != nil || len(moved) != 0 {
		t.Errorf("reconciled %+v, %v", moved, err)
	}

	digest, err := (&Commander{Store: store, Scheduler: s}).Digest(ctx)
	if err != nil || digest.Totals != (DigestCounts{Held: 1}) || digest.Projects[0].Counts.Held != 1 ||
		digest.Totals.WaitingOnOwner() != 0 || digest.PendingWakes != 0 {
		t.Errorf("digest = %+v, %v", digest, err)
	}

	r := &Reclaimer{Store: store, Runner: e.runner}
	for _, req := range []ReclaimRequest{{IgnoreRetention: true}, {TaskID: held.ID, IgnoreRetention: true}} {
		if report, err := r.Reclaim(ctx, req); err != nil || !report.Empty() {
			t.Errorf("a held task has no checkout to reclaim: %+v, %v", report, err)
		}
	}
	// Were there a directory where its checkout will go, it is not touched.
	dir, err := e.runner.Worktrees.Path("app", held.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	report, err := r.Reclaim(ctx, ReclaimRequest{TaskID: held.ID, IgnoreRetention: true})
	if err != nil || len(report.Items) != 1 || report.Items[0].Action != ReclaimKept || report.Items[0].Reason != "the task is held" || !onDisk(dir) {
		t.Errorf("reclaim = %+v, %v", report, err)
	}
	if recovery, err := e.runner.Recover(ctx); err != nil || !recovery.Empty() {
		t.Errorf("recovery = %+v, %v", recovery, err)
	}
	unchanged("everything")

	if got, err := store.ReleaseTask(ctx, held.ID, Release{}); err != nil || got.Status != StatusQueued {
		t.Fatalf("release after a restart: %+v, %v", got, err)
	}
	if wakes := e.scan(e.watcher()); len(wakes) != 0 {
		t.Errorf("a release raises no wake: %+v", wakes)
	}
}

// Rows an application wrote under a status of its own can be taken over.
func TestAdoptHeldTask(t *testing.T) {
	store := storeWithProject(t)
	const own Status = "waiting_dependency"
	old := mustCreate(t, store, issueTask(312))
	if _, err := store.db.Exec(`UPDATE fleet_tasks SET status = ? WHERE id = ?`, string(own), old.ID); err != nil {
		t.Fatal(err)
	}
	// Until then it still counts as its issue's task.
	if got, created, err := store.CreateHeldTask(ctx, issueTask(312), Hold{Reason: "x"}); err != nil || created || got.ID != old.ID {
		t.Fatalf("created %v beside the old row: %+v, %v", created, got, err)
	}
	hold := Hold{Reason: "waiting on #309", Data: json.RawMessage(`{"blockers":[{"issue":309}]}`)}
	if _, err := store.AdoptHeldTask(ctx, old.ID, StatusQueued, hold); !errors.Is(err, ErrInvalidTask) {
		t.Errorf("adopting a known status: %v", err)
	}
	got, err := store.AdoptHeldTask(ctx, old.ID, own, hold)
	if err != nil || got.ID != old.ID || got.Status != StatusHeld || got.Goal != old.Goal || got.Hold == nil || string(got.Hold.Data) != string(hold.Data) {
		t.Fatalf("adopted = %+v, %v", got, err)
	}
	if _, err := store.AdoptHeldTask(ctx, old.ID, own, hold); !errors.Is(err, ErrConflict) {
		t.Errorf("adopting twice: %v", err)
	}
	if got, err := store.ReleaseTask(ctx, old.ID, Release{}); err != nil || got.Status != StatusQueued {
		t.Fatalf("release: %+v, %v", got, err)
	}
}
