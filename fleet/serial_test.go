package fleet

import (
	"testing"
	"time"
)

// serialEnv is a local-only project "web" whose scheduler verifies and
// delivers, with two ship tasks queued: first, then second.
func serialEnv(t *testing.T, serial bool) (e *deliveryEnv, s *Scheduler, first, second Task) {
	t.Helper()
	e = newDeliveryEnv(t, TrustLocalOnly)
	if _, err := e.store.UpdateProject(ctx, "web", func(p *Project) error { p.Serial = serial; return nil }); err != nil {
		t.Fatal(err)
	}
	e.store.now = tickingClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	e.scriptFor(1, lineInit, "#touch first.txt", lineResultOK)
	e.scriptFor(2, lineInit, "#touch second.txt", lineResultOK)
	first = e.task(NewTask{ProjectID: "web", Goal: "Add the first part"})
	second = e.task(NewTask{ProjectID: "web", Goal: "Add the second part"})
	s = e.scheduler(2)
	s.Verifier, s.Deliverer = &Verifier{Store: e.store}, e.deliverer
	return e, s, first, second
}

func (e *deliveryEnv) status(id string) Status {
	e.t.Helper()
	task, err := e.store.GetTask(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task.Status
}

// In a serial project the second task starts only after the first has
// landed, and so from a base that holds the first one's commit.
func TestScheduler_SerialProjectWaitsForTheEarlierTaskToLand(t *testing.T) {
	e, s, first, second := serialEnv(t, true)
	stop := e.startScheduler(s)
	defer stop()

	e.waitUntil("the first task to reach review", func() bool { return e.status(first.ID) == StatusReviewReady })
	// Give the scheduler several rounds to start the second, wrongly.
	time.Sleep(15 * s.PollInterval)
	if got := e.status(second.ID); got != StatusQueued || e.invocations() != 1 {
		t.Fatalf("second task is %s after %d agent runs, want queued behind the first", got, e.invocations())
	}
	queued, err := e.store.GetTask(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	held, ok, err := e.store.SerialHold(ctx, queued)
	if err != nil || !ok || held.ID != first.ID {
		t.Fatalf("SerialHold = %s, %v, %v; want the first task", held.ID, ok, err)
	}

	done, err := e.deliverer.Approve(ctx, first.ID, "ck")
	if err != nil || done.Status != StatusDone {
		t.Fatalf("Approve: %s, %v", done.Status, err)
	}
	firstHead := gitT(t, e.repo, "rev-parse", "main")
	s.Kick()
	e.waitUntil("the second task to reach review", func() bool { return e.status(second.ID) == StatusReviewReady })

	ran, err := e.store.GetTask(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Fails the test if the first task's commit is not in the second's history.
	gitT(t, ran.WorktreePath, "merge-base", "--is-ancestor", firstHead, "HEAD")
	if _, ok, _ := e.store.SerialHold(ctx, ran); ok {
		t.Error("a task that has run is no longer held")
	}
}

// Without Serial nothing changes: the second task starts while the first is
// still in review.
func TestScheduler_ProjectIsNotSerialByDefault(t *testing.T) {
	e, s, first, second := serialEnv(t, false)
	stop := e.startScheduler(s)
	defer stop()

	e.waitUntil("both tasks to reach review", func() bool {
		return e.status(first.ID) == StatusReviewReady && e.status(second.ID) == StatusReviewReady
	})
	if p, err := e.store.GetProject(ctx, "web"); err != nil || p.Serial {
		t.Fatalf("a project is serial only when asked: %+v, %v", p.Serial, err)
	}
}

// What holds the lane is a ship task waiting on the owner. Giving that task
// up releases it; a scout neither holds nor is held.
func TestSerialHold(t *testing.T) {
	e := newRunnerEnv(t)
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error { p.Serial = true; return nil }); err != nil {
		t.Fatal(err)
	}
	e.store.now = tickingClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	move := func(id string, to ...Status) {
		t.Helper()
		for _, st := range to {
			if _, err := e.store.Transition(ctx, id, st, "test"); err != nil {
				t.Fatalf("%s -> %s: %v", id, st, err)
			}
		}
	}
	holder := func(task Task) string {
		t.Helper()
		task, err := e.store.GetTask(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		held, ok, err := e.store.SerialHold(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return ""
		}
		return held.ID
	}

	older := e.task(NewTask{ProjectID: "app", Goal: "older"})
	newer := e.task(NewTask{ProjectID: "app", Goal: "newer"})
	scoutDone := e.task(NewTask{ProjectID: "app", Goal: "look", Shape: ShapeScout})
	queued := e.task(NewTask{ProjectID: "app", Goal: "next"})
	scout := e.task(NewTask{ProjectID: "app", Goal: "look again", Shape: ShapeScout})

	if got := holder(queued); got != "" {
		t.Fatalf("nothing waits on the owner yet, held by %s", got)
	}
	// A running task takes the project's slot; it is not what Serial adds.
	move(older.ID, StatusRunning)
	if got := holder(queued); got != "" {
		t.Fatalf("a running task holds through the slot, not here: %s", got)
	}
	move(scoutDone.ID, StatusRunning, StatusVerifying, StatusReviewReady)
	if got := holder(queued); got != "" {
		t.Fatalf("a scout in review holds no one: %s", got)
	}
	move(newer.ID, StatusRunning, StatusNeedsDecision)
	if got := holder(queued); got != newer.ID {
		t.Fatalf("held by %q, want the task waiting for a decision", got)
	}
	move(older.ID, StatusVerifying, StatusReviewReady)
	if got := holder(queued); got != older.ID {
		t.Fatalf("held by %q, want the oldest task that waits", got)
	}
	if got := holder(scout); got != "" {
		t.Fatalf("a scout is never held: %s", got)
	}
	if got := holder(older); got != "" {
		t.Fatalf("a task in review is not itself held: %s", got)
	}
	// Giving both up frees the lane.
	move(older.ID, StatusCancelled)
	move(newer.ID, StatusCancelled)
	if got := holder(queued); got != "" {
		t.Fatalf("cancelled tasks still hold: %s", got)
	}
	// And so does turning the setting off.
	third := e.task(NewTask{ProjectID: "app", Goal: "third"})
	move(third.ID, StatusRunning, StatusNeedsDecision)
	if got := holder(queued); got != third.ID {
		t.Fatalf("held by %q, want the third task", got)
	}
	if _, err := e.store.UpdateProject(ctx, "app", func(p *Project) error { p.Serial = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := holder(queued); got != "" {
		t.Fatalf("a project that is not serial holds no one: %s", got)
	}
}
