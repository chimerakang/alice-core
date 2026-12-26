package fleet

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakePullRequests answers PullRequestState from a table.
type fakePullRequests struct {
	states map[int]PullRequestState
	err    error
	calls  int
}

func (f *fakePullRequests) PullRequestState(_ context.Context, _ string, number int) (PullRequestState, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	if state, ok := f.states[number]; ok {
		return state, nil
	}
	return PullRequestOpen, nil
}

type reconcileEnv struct {
	t      *testing.T
	store  *Store
	issues *fakeIssues
	prs    *fakePullRequests
	rec    *Reconciler
}

func newReconcileEnv(t *testing.T) *reconcileEnv {
	t.Helper()
	store := storeWithProject(t)
	issues := &fakeIssues{title: "an issue"}
	prs := &fakePullRequests{states: map[int]PullRequestState{}}
	return &reconcileEnv{
		t: t, store: store, issues: issues, prs: prs,
		rec: &Reconciler{Store: store, Issues: issues, PullRequests: prs},
	}
}

// waiting creates a task in the given status. issue and pr are attached when
// positive.
func (e *reconcileEnv) waiting(status Status, issue, pr int) Task {
	e.t.Helper()
	in := NewTask{Goal: "do the thing"}
	if issue > 0 {
		in.Source = Source{Kind: SourceIssue, IssueNumber: issue}
	}
	task := mustCreate(e.t, e.store, in)
	walk(e.t, e.store, task.ID, pathTo[status]...)
	if pr > 0 {
		if err := e.store.SetPullRequest(ctx, task.ID, "https://example.test/acme/app/pull/7", pr); err != nil {
			e.t.Fatal(err)
		}
	}
	return e.get(task.ID)
}

func (e *reconcileEnv) get(id string) Task {
	e.t.Helper()
	task, err := e.store.GetTask(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return task
}

func (e *reconcileEnv) scan() []Reconciliation {
	e.t.Helper()
	got, err := e.rec.Scan(ctx)
	if err != nil {
		e.t.Fatalf("Scan: %v", err)
	}
	return got
}

func (e *reconcileEnv) reconciledEvents(id string) int {
	e.t.Helper()
	events, err := e.store.ListEvents(ctx, id, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range events {
		if ev.Type == EventReconciled {
			n++
		}
	}
	return n
}

func TestReconciler_MergedPullRequestFinishesTheTask(t *testing.T) {
	for _, from := range []Status{StatusReviewReady, StatusNeedsDecision} {
		t.Run(string(from), func(t *testing.T) {
			e := newReconcileEnv(t)
			e.prs.states[7] = PullRequestMerged
			task := e.waiting(from, 42, 7)

			got := e.scan()
			if len(got) != 1 || got[0].TaskID != task.ID || got[0].From != from || got[0].To != StatusDone {
				t.Fatalf("reconciliations = %+v", got)
			}
			after := e.get(task.ID)
			if after.Status != StatusDone || after.StatusReason != "pull request #7 was merged outside the fleet" {
				t.Fatalf("task = %s (%s)", after.Status, after.StatusReason)
			}
			if n := e.reconciledEvents(task.ID); n != 1 {
				t.Errorf("reconcile events = %d, want 1", n)
			}
			if again := e.scan(); len(again) != 0 {
				t.Errorf("a finished task must not be reconciled again: %+v", again)
			}
		})
	}
}

func TestReconciler_ClosedPullRequestAsksTheOwner(t *testing.T) {
	e := newReconcileEnv(t)
	e.prs.states[7] = PullRequestClosed
	ready := e.waiting(StatusReviewReady, 42, 7)
	blocked := e.waiting(StatusNeedsDecision, 43, 7)

	got := e.scan()
	if len(got) != 1 || got[0].TaskID != ready.ID || got[0].To != StatusNeedsDecision {
		t.Fatalf("reconciliations = %+v", got)
	}
	if after := e.get(ready.ID); after.Status != StatusNeedsDecision || after.StatusReason != "pull request #7 was closed without merging" {
		t.Fatalf("task = %s (%s)", after.Status, after.StatusReason)
	}
	if after := e.get(blocked.ID); after.Status != StatusNeedsDecision || after.StatusReason != blocked.StatusReason {
		t.Errorf("a task already waiting for a decision must be left as it is: %s (%s)", after.Status, after.StatusReason)
	}
	// The same state seen again changes nothing.
	if again := e.scan(); len(again) != 0 {
		t.Errorf("second pass = %+v", again)
	}
	if n := e.reconciledEvents(ready.ID); n != 1 {
		t.Errorf("reconcile events = %d, want 1", n)
	}
}

func TestReconciler_ClosedPullRequestAndClosedIssueCancelTheTask(t *testing.T) {
	for _, from := range []Status{StatusReviewReady, StatusNeedsDecision} {
		t.Run(string(from), func(t *testing.T) {
			e := newReconcileEnv(t)
			e.prs.states[7] = PullRequestClosed
			e.issues.state = "CLOSED"
			task := e.waiting(from, 42, 7)
			// No issue behind it: a closed pull request alone is not enough.
			manual := e.waiting(StatusNeedsDecision, 0, 7)

			got := e.scan()
			if len(got) != 1 || got[0].TaskID != task.ID || got[0].From != from || got[0].To != StatusCancelled {
				t.Fatalf("reconciliations = %+v", got)
			}
			want := "pull request #7 was closed without merging and issue #42 was closed outside the fleet"
			if after := e.get(task.ID); after.Status != StatusCancelled || after.StatusReason != want {
				t.Fatalf("task = %s (%s)", after.Status, after.StatusReason)
			}
			if after := e.get(manual.ID); after.Status != StatusNeedsDecision {
				t.Errorf("a task with no issue must be left to the owner: %s", after.Status)
			}
			if again := e.scan(); len(again) != 0 {
				t.Errorf("second pass = %+v", again)
			}
			if n := e.reconciledEvents(task.ID); n != 1 {
				t.Errorf("reconcile events = %d, want 1", n)
			}
		})
	}
}

func TestReconciler_ClosedPullRequestWithUnreadableIssueIsNotCancelled(t *testing.T) {
	e := newReconcileEnv(t)
	e.prs.states[7] = PullRequestClosed
	e.issues.fetchErr = errors.New("gh: timeout")
	ready := e.waiting(StatusReviewReady, 42, 7)
	blocked := e.waiting(StatusNeedsDecision, 43, 7)

	got := e.scan()
	if len(got) != 1 || got[0].TaskID != ready.ID || got[0].To != StatusNeedsDecision {
		t.Fatalf("reconciliations = %+v", got)
	}
	if after := e.get(blocked.ID); after.Status != StatusNeedsDecision {
		t.Errorf("task = %s", after.Status)
	}
}

func TestReconciler_ClosedIssueCancelsATaskWithNoPullRequest(t *testing.T) {
	for _, from := range []Status{StatusReviewReady, StatusNeedsDecision} {
		t.Run(string(from), func(t *testing.T) {
			e := newReconcileEnv(t)
			task := e.waiting(from, 42, 0)

			if got := e.scan(); len(got) != 0 {
				t.Fatalf("an open issue must change nothing: %+v", got)
			}
			e.issues.state = "CLOSED"
			got := e.scan()
			if len(got) != 1 || got[0].To != StatusCancelled {
				t.Fatalf("reconciliations = %+v", got)
			}
			if after := e.get(task.ID); after.Status != StatusCancelled || after.StatusReason != "issue #42 was closed outside the fleet" {
				t.Fatalf("task = %s (%s)", after.Status, after.StatusReason)
			}
			if e.prs.calls != 0 {
				t.Errorf("a task with no pull request must not ask for one: %d calls", e.prs.calls)
			}
		})
	}
}

func TestReconciler_OpenPullRequestIsLeftToTheOwner(t *testing.T) {
	e := newReconcileEnv(t)
	e.issues.state = "CLOSED"
	task := e.waiting(StatusReviewReady, 42, 7) // pull request 7 is open

	if got := e.scan(); len(got) != 0 {
		t.Fatalf("reconciliations = %+v", got)
	}
	if after := e.get(task.ID); after.Status != StatusReviewReady {
		t.Fatalf("task = %s", after.Status)
	}
}

func TestReconciler_UnreachableHostChangesNothing(t *testing.T) {
	e := newReconcileEnv(t)
	e.issues.state = "CLOSED"
	withPR := e.waiting(StatusReviewReady, 42, 7)
	e.prs.err = errors.New("HTTP 502")
	if got := e.scan(); len(got) != 0 {
		t.Fatalf("an unknown pull request state must not fall back to the issue: %+v", got)
	}
	if after := e.get(withPR.ID); after.Status != StatusReviewReady {
		t.Fatalf("task = %s", after.Status)
	}

	noPR := e.waiting(StatusNeedsDecision, 43, 0)
	e.issues.fetchErr = errors.New("HTTP 502")
	if got := e.scan(); len(got) != 0 {
		t.Fatalf("an unreachable issue tracker must change nothing: %+v", got)
	}
	if after := e.get(noPR.ID); after.Status != StatusNeedsDecision {
		t.Fatalf("task = %s", after.Status)
	}
	if n := e.reconciledEvents(withPR.ID) + e.reconciledEvents(noPR.ID); n != 0 {
		t.Errorf("reconcile events = %d, want 0", n)
	}
}

func TestReconciler_OnlyLooksAtTasksWaitingOnTheOwner(t *testing.T) {
	e := newReconcileEnv(t)
	e.issues.state = "CLOSED"
	e.prs.states[7] = PullRequestMerged
	var ids []string
	for _, status := range []Status{StatusQueued, StatusRunning, StatusVerifying, StatusDone, StatusFailed, StatusCancelled} {
		ids = append(ids, e.waiting(status, 42, 7).ID)
	}
	// A task dispatched by hand, with nothing on the code host to compare.
	manual := e.waiting(StatusReviewReady, 0, 0)
	before := map[string]Status{}
	for _, id := range append(ids, manual.ID) {
		before[id] = e.get(id).Status
	}

	if got := e.scan(); len(got) != 0 {
		t.Fatalf("reconciliations = %+v", got)
	}
	for id, status := range before {
		if after := e.get(id); after.Status != status {
			t.Errorf("task %s went from %s to %s", id, status, after.Status)
		}
	}
	if e.prs.calls != 0 {
		t.Errorf("the code host was asked %d times about tasks nobody is waiting on", e.prs.calls)
	}
}

func TestReconciler_RunStopsWithItsContext(t *testing.T) {
	if _, err := (&Reconciler{}).Scan(ctx); err == nil {
		t.Error("Scan without a Store must fail")
	}
	if err := (&Reconciler{}).Run(ctx); err == nil {
		t.Error("Run without a Store must fail")
	}

	e := newReconcileEnv(t)
	e.prs.states[7] = PullRequestMerged
	task := e.waiting(StatusReviewReady, 0, 7)
	e.rec.Interval = time.Hour // only the first pass runs

	runCtx, cancel := context.WithCancel(ctx)
	finished := make(chan error, 1)
	go func() { finished <- e.rec.Run(runCtx) }()

	deadline := time.Now().Add(10 * time.Second)
	for e.get(task.ID).Status != StatusDone {
		if time.Now().After(deadline) {
			t.Fatal("Run never reconciled the task")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop when its context was cancelled")
	}
}
