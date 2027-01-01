package fleet

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// PullRequestState is where a pull request stands on the code host.
type PullRequestState string

const (
	PullRequestOpen   PullRequestState = "open"
	PullRequestMerged PullRequestState = "merged"
	// PullRequestClosed is a pull request closed without being merged.
	PullRequestClosed PullRequestState = "closed"
)

// PullRequestReader reports the state of a pull request. dir is a checkout
// of the repository, used to identify it.
type PullRequestReader interface {
	PullRequestState(ctx context.Context, dir string, number int) (PullRequestState, error)
}

// PullRequestState implements PullRequestReader with `gh pr view`.
func (GitHub) PullRequestState(ctx context.Context, dir string, number int) (PullRequestState, error) {
	out, err := gh(ctx, dir, "pr", "view", strconv.Itoa(number), "--json", "state", "--jq", ".state")
	if err != nil {
		return "", fmt.Errorf("gh pr view %d: %w: %s", number, err, strings.TrimSpace(out))
	}
	switch state := strings.ToUpper(strings.TrimSpace(out)); state {
	case "OPEN":
		return PullRequestOpen, nil
	case "MERGED":
		return PullRequestMerged, nil
	case "CLOSED":
		return PullRequestClosed, nil
	default:
		return "", fmt.Errorf("gh pr view %d: unknown state %q", number, state)
	}
}

// EventReconciled records a task moved on because of something that happened
// on the code host rather than in the fleet.
const EventReconciled = "reconcile.applied"

// DefaultReconcileInterval is the time between Reconciler passes.
const DefaultReconcileInterval = 10 * time.Minute

// Reconciliation is one task the Reconciler moved on.
type Reconciliation struct {
	TaskID    string
	ProjectID string
	From      Status
	To        Status
	Reason    string
}

// Reconciler keeps tasks that are waiting on the owner in step with the code
// host. Work often goes on outside the fleet: a pull request is merged by
// hand, an issue is finished in another branch and closed. Without this the
// task stays in the owner's inbox, asking for a decision that has already
// been made. Nothing here calls a model.
//
// Only tasks that are review_ready or needs_decision are looked at. A task
// that is held, queued, running or verifying is left alone.
//
//   - Its pull request was merged: the task becomes done.
//   - Its pull request was closed without merging: a review_ready task
//     becomes needs_decision, since there is nothing left to approve. If
//     the issue it was dispatched from is closed too, the task becomes
//     cancelled instead: there is nothing left to decide either.
//   - It has no open pull request and the issue it was dispatched from is
//     closed: the task becomes cancelled.
//
// The checkout and the branch are never touched, so uncommitted work stays
// where it is until the owner discards the task. A host that cannot be
// reached changes nothing; the task is looked at again on the next pass.
type Reconciler struct {
	// Store holds the tasks. Required.
	Store *Store
	// Issues reads issue state. Defaults to GitHub via gh.
	Issues IssueHost
	// PullRequests reads pull request state. Defaults to GitHub via gh.
	PullRequests PullRequestReader
	// Interval is the time between passes. Zero means
	// DefaultReconcileInterval.
	Interval time.Duration
}

// Run reconciles until ctx is cancelled, one pass at a time.
func (r *Reconciler) Run(ctx context.Context) error {
	if r.Store == nil {
		return errors.New("fleet: Reconciler.Store is required")
	}
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultReconcileInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		// A failed pass is simply retried on the next tick.
		_, _ = r.Scan(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Scan makes one pass and returns the tasks it moved on.
func (r *Reconciler) Scan(ctx context.Context) ([]Reconciliation, error) {
	if r.Store == nil {
		return nil, errors.New("fleet: Reconciler.Store is required")
	}
	waiting, err := r.Store.ListTasks(ctx, TaskFilter{Statuses: []Status{StatusReviewReady, StatusNeedsDecision}})
	if err != nil {
		return nil, err
	}
	var done []Reconciliation
	projects := map[string]Project{}
	for _, task := range waiting {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		project, ok := projects[task.ProjectID]
		if !ok {
			if project, err = r.Store.GetProject(ctx, task.ProjectID); err != nil {
				continue
			}
			projects[task.ProjectID] = project
		}
		to, reason, found := r.verdict(ctx, project, task)
		if !found {
			continue
		}
		updated, err := r.apply(ctx, task, to, reason)
		if err != nil {
			// The owner acted on the task while it was being looked at, or
			// the write failed. Either way the next pass sees it afresh.
			continue
		}
		done = append(done, Reconciliation{
			TaskID: task.ID, ProjectID: task.ProjectID, From: task.Status, To: updated.Status, Reason: reason,
		})
	}
	return done, nil
}

// verdict decides what the code host's state means for a waiting task.
func (r *Reconciler) verdict(ctx context.Context, project Project, task Task) (Status, string, bool) {
	if task.PRNumber > 0 {
		state, err := r.pullRequests().PullRequestState(ctx, project.RepoPath, task.PRNumber)
		if err != nil {
			// Unknown is not closed: leave the task alone, issue included.
			return "", "", false
		}
		switch state {
		case PullRequestMerged:
			return StatusDone, fmt.Sprintf("pull request #%d was merged outside the fleet", task.PRNumber), true
		case PullRequestClosed:
			// With the issue closed as well there is nothing left to
			// decide: no change to approve and no work to ask for again.
			if r.issueClosed(ctx, project, task) {
				return StatusCancelled, fmt.Sprintf("pull request #%d was closed without merging and issue #%d was closed outside the fleet", task.PRNumber, task.Source.IssueNumber), true
			}
			if task.Status == StatusReviewReady {
				return StatusNeedsDecision, fmt.Sprintf("pull request #%d was closed without merging", task.PRNumber), true
			}
			return "", "", false
		default:
			// An open pull request is still the owner's to judge, whatever
			// has happened to the issue.
			return "", "", false
		}
	}
	if r.issueClosed(ctx, project, task) {
		return StatusCancelled, fmt.Sprintf("issue #%d was closed outside the fleet", task.Source.IssueNumber), true
	}
	return "", "", false
}

// issueClosed reports whether the task came from an issue that is now
// closed. An issue that cannot be read counts as not closed.
func (r *Reconciler) issueClosed(ctx context.Context, project Project, task Task) bool {
	if task.Source.Kind != SourceIssue || task.Source.IssueNumber <= 0 {
		return false
	}
	issue, err := r.issues().Fetch(ctx, project.RepoPath, task.Source.IssueNumber)
	return err == nil && issue != nil && strings.EqualFold(strings.TrimSpace(issue.State), "closed")
}

// apply moves the task and records why. A needs_decision task cannot become
// done directly, so it passes through review_ready on the way.
func (r *Reconciler) apply(ctx context.Context, task Task, to Status, reason string) (Task, error) {
	if task.Status == StatusNeedsDecision && to == StatusDone {
		if _, err := r.Store.Transition(ctx, task.ID, StatusReviewReady, reason); err != nil {
			return Task{}, err
		}
	}
	updated, err := r.Store.Transition(ctx, task.ID, to, reason)
	if err != nil {
		return Task{}, err
	}
	_, _ = r.Store.AppendEvent(context.WithoutCancel(ctx), task.ID, EventReconciled, map[string]any{
		"from": task.Status, "to": to, "reason": reason,
		"pull_request": task.PRNumber, "issue": task.Source.IssueNumber,
	})
	return updated, nil
}

func (r *Reconciler) issues() IssueHost {
	if r.Issues != nil {
		return r.Issues
	}
	return GitHubIssues{}
}

func (r *Reconciler) pullRequests() PullRequestReader {
	if r.PullRequests != nil {
		return r.PullRequests
	}
	return GitHub{}
}
