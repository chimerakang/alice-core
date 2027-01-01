package fleet

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Hold is why a task is held: accepted and visible, but not to be scheduled
// until the embedding application releases it. The fleet stores a hold and
// never judges whether it is over.
type Hold struct {
	// Reason says it in words. Required. It is also the task's StatusReason.
	Reason string
	// Data is anything structured the application wants to keep with it, as
	// JSON: the issues it waits on, say. Nil for none.
	Data json.RawMessage
	// Key names where the request came from, so that asking twice gives one
	// task. It is for manual tasks; an issue task is identified by its issue
	// and must not have one. A manual task without a key is always new. The
	// key cannot be changed afterwards.
	Key string
	// CheckedAt is when the hold was last set by CreateHeldTask or
	// UpdateHold, whether or not it changed. Ignored on input.
	CheckedAt time.Time
}

// EventHold records what holds a task back: when the hold begins, and each
// time its reason or data changes.
const EventHold = "hold"

// HoldChange is the payload of an EventHold event.
type HoldChange struct {
	Reason string          `json:"reason"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// HoldFilter narrows a TaskFilter to held tasks. The zero value matches all
// of them.
type HoldFilter struct {
	// Reason matches the whole reason when not empty.
	Reason string
	// Field and Value, when Field is not empty, match holds whose Data has,
	// at any depth, a member named Field that is Value or a list containing
	// it. Numbers are compared as text: Field "issue", Value "309" matches
	// both {"issue": 309} and {"blockers": [{"issue": 309}]}.
	Field string
	Value string
}

func (f HoldFilter) where() (string, []any) {
	conds, args := []string{"status = ?"}, []any{string(StatusHeld)}
	if f.Reason != "" {
		conds = append(conds, "status_reason = ?")
		args = append(args, f.Reason)
	}
	if f.Field != "" {
		conds = append(conds, `EXISTS (
			SELECT 1 FROM json_tree(fleet_tasks.hold_data) AS v WHERE CAST(v.atom AS TEXT) = ? AND (v.key = ?
				OR v.parent IN (SELECT l.id FROM json_tree(fleet_tasks.hold_data) AS l WHERE l.type = 'array' AND l.key = ?)))`)
		args = append(args, f.Value, f.Field, f.Field)
	}
	return strings.Join(conds, " AND "), args
}

var (
	// ErrNotHeld is returned for a change to the hold of a task that is not
	// held: it never was, or it has been released or cancelled meanwhile.
	ErrNotHeld = errors.New("fleet: task is not held")
	// ErrSourceBusy is returned by ReleaseTask when another unfinished task
	// has the same source. The task stays held.
	ErrSourceBusy = errors.New("fleet: another unfinished task has the same source")
)

// noHoldData is how the absence of Hold.Data is stored.
const noHoldData = "null"

// normalize validates a hold and puts its data in the form it is stored in.
func (h Hold) normalize() (reason, data string, err error) {
	if reason = strings.TrimSpace(h.Reason); reason == "" {
		return "", "", fmt.Errorf("%w: a hold needs a reason", ErrInvalidTask)
	}
	if len(h.Data) == 0 {
		return reason, noHoldData, nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, h.Data); err != nil {
		return "", "", fmt.Errorf("%w: hold data is not JSON: %v", ErrInvalidTask, err)
	}
	return reason, buf.String(), nil
}

// holdEvent is the EventHold payload for a normalized hold.
func holdEvent(reason, data string) HoldChange {
	change := HoldChange{Reason: reason}
	if data != noHoldData {
		change.Data = json.RawMessage(data)
	}
	return change
}

// sourceTask returns the oldest unfinished task, other than except, with the
// given source: an issue, or for a manual task a hold key. It looks for
// anything not ended, so a status this version does not know counts too.
func sourceTask(ctx context.Context, tx querier, projectID string, source Source, key, except string) (Task, bool, error) {
	cond, arg := "issue_number = ?", any(source.IssueNumber)
	if source.Kind != SourceIssue {
		if key == "" {
			return Task{}, false, nil
		}
		cond, arg = "hold_key = ?", key
	}
	t, err := scanTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM fleet_tasks
		WHERE project_id = ? AND source_kind = ? AND `+cond+` AND id <> ? AND status NOT IN (?, ?, ?)
		ORDER BY created_at, id LIMIT 1`,
		projectID, string(source.Kind), arg, except, string(StatusDone), string(StatusFailed), string(StatusCancelled)))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, false, nil
	}
	if err != nil {
		return Task{}, false, fmt.Errorf("fleet: look for a task with the same source: %w", err)
	}
	return t, true, nil
}

// CreateHeldTask stores a task that is not to be scheduled yet. It has an ID
// and a history and appears in lists like any other, but it takes no slot,
// holds no other task back and is not started until ReleaseTask queues it.
//
// A source has one unfinished task: when the issue, or the hold's Key in
// this project, already has one in any status, that task is returned
// unchanged and created is false. Look at its Status: it need not be held.
func (s *Store) CreateHeldTask(ctx context.Context, in NewTask, hold Hold) (task Task, created bool, err error) {
	t, err := in.task()
	if err != nil {
		return Task{}, false, err
	}
	reason, data, err := hold.normalize()
	if err != nil {
		return Task{}, false, err
	}
	key := strings.TrimSpace(hold.Key)
	if key != "" && t.Source.Kind == SourceIssue {
		return Task{}, false, fmt.Errorf("%w: an issue task is identified by its issue and cannot have a hold key", ErrInvalidTask)
	}
	t.Status = StatusHeld

	// Transactions hold the write lock from the start, so nothing can be
	// created between looking for the source's task and committing this one.
	var existing, stored Task
	errExists := errors.New("source has a task")
	_, err = s.createTask(ctx, t, reason, func(tx querier, id string, now int64) error {
		other, found, err := sourceTask(ctx, tx, t.ProjectID, t.Source, key, id)
		if err != nil {
			return err
		}
		if found {
			existing = other
			return errExists
		}
		if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET
			status_reason = ?, hold_key = ?, hold_data = ?, hold_checked_at = ? WHERE id = ?`,
			reason, key, data, now, id); err != nil {
			return fmt.Errorf("fleet: store hold: %w", err)
		}
		if _, err := appendEvent(ctx, tx, id, EventHold, holdEvent(reason, data), now); err != nil {
			return err
		}
		stored, err = getTask(ctx, tx, id)
		return err
	})
	if errors.Is(err, errExists) {
		return existing, false, nil
	}
	if err != nil {
		return Task{}, false, err
	}
	return stored, true, nil
}

// heldTask loads a task that must be held.
func heldTask(ctx context.Context, tx querier, taskID string) (Task, error) {
	t, err := getTask(ctx, tx, taskID)
	if err != nil {
		return Task{}, err
	}
	if t.Status != StatusHeld {
		return Task{}, fmt.Errorf("%w: %s is %s", ErrNotHeld, taskID, t.Status)
	}
	return t, nil
}

// UpdateHold replaces the reason and data of a held task and stamps its
// CheckedAt. The task's history grows only when one of them changed, so it
// can be called after every check. hold.Key is ignored. A task that is no
// longer held is left alone and ErrNotHeld returned.
func (s *Store) UpdateHold(ctx context.Context, taskID string, hold Hold) (Task, error) {
	reason, data, err := hold.normalize()
	if err != nil {
		return Task{}, err
	}
	var out Task
	err = s.inTx(ctx, func(tx querier) error {
		t, err := heldTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		now := toMillis(s.now())
		before := noHoldData
		if t.Hold.Data != nil {
			before = string(t.Hold.Data)
		}
		if reason != t.Hold.Reason || data != before {
			if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET status_reason = ?, hold_data = ?, updated_at = ? WHERE id = ?`,
				reason, data, now, taskID); err != nil {
				return fmt.Errorf("fleet: update hold: %w", err)
			}
			if _, err := appendEvent(ctx, tx, taskID, EventHold, holdEvent(reason, data), now); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET hold_checked_at = ? WHERE id = ?`, now, taskID); err != nil {
			return fmt.Errorf("fleet: update hold: %w", err)
		}
		out, err = getTask(ctx, tx, taskID)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}

// Release says how a held task is queued. Fields left nil keep what the task
// was created with.
type Release struct {
	// Reason is recorded with the change. Defaults to "released".
	Reason string

	Goal     *string
	Model    *string
	Priority *int
	Budget   *Limit

	// Events are added to the task's history after the status change, such
	// as an EventIssueLinked for an issue read again.
	Events []NewEvent
}

// NewEvent is an event to be written. Payload is stored as JSON; nil stores
// no body.
type NewEvent struct {
	Type    string
	Payload any
}

// ReleaseTask moves a held task to the queue, where it is scheduled like any
// other, ordered by its priority and by when it was created. The changes in
// rel are made in the same transaction: either all of it happens or nothing.
//
// However many callers try, one succeeds; the others get ErrNotHeld, as does
// a release after a cancel. When another task of the same source is
// unfinished (a failed one that was retried, say) the task stays held and
// ErrSourceBusy is returned.
func (s *Store) ReleaseTask(ctx context.Context, taskID string, rel Release) (Task, error) {
	reason := firstNonEmpty(strings.TrimSpace(rel.Reason), "released")
	for _, ev := range rel.Events {
		switch strings.TrimSpace(ev.Type) {
		case "":
			return Task{}, fmt.Errorf("%w: event type is required", ErrInvalidTask)
		case EventStatus, EventHold:
			return Task{}, fmt.Errorf("%w: %q events are written by the fleet", ErrInvalidTask, ev.Type)
		}
	}
	var out Task
	err := s.inTx(ctx, func(tx querier) error {
		t, err := heldTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		other, busy, err := sourceTask(ctx, tx, t.ProjectID, t.Source, t.Hold.Key, t.ID)
		if err != nil {
			return err
		}
		if busy {
			return fmt.Errorf("%w: %s is %s", ErrSourceBusy, other.ID, other.Status)
		}
		if rel.Goal != nil {
			t.Goal = strings.TrimSpace(*rel.Goal)
		}
		if rel.Model != nil {
			t.Model = strings.TrimSpace(*rel.Model)
		}
		if rel.Priority != nil {
			t.Priority = *rel.Priority
		}
		if rel.Budget != nil {
			t.Budget = *rel.Budget
		}
		if err := t.checkContent(); err != nil {
			return err
		}
		budget, err := json.Marshal(t.Budget)
		if err != nil {
			return fmt.Errorf("fleet: encode budget: %w", err)
		}
		now := toMillis(s.now())
		res, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET status = ?, status_reason = ?, updated_at = ?,
			goal = ?, model = ?, priority = ?, budget = ? WHERE id = ? AND status = ?`,
			string(StatusQueued), reason, now, t.Goal, t.Model, t.Priority, string(budget), taskID, string(StatusHeld))
		if err != nil {
			return fmt.Errorf("fleet: release task: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("%w: %s", ErrNotHeld, taskID)
		}
		if _, err := appendEvent(ctx, tx, taskID, EventStatus,
			StatusChange{From: StatusHeld, To: StatusQueued, Reason: reason}, now); err != nil {
			return err
		}
		for _, ev := range rel.Events {
			if _, err := appendEvent(ctx, tx, taskID, strings.TrimSpace(ev.Type), ev.Payload, now); err != nil {
				return err
			}
		}
		out, err = getTask(ctx, tx, taskID)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}

// AdoptHeldTask turns a task that an application stored under a status of
// its own, one the fleet does not know, into a held one. It exists to move
// such rows over once; from must be that status. The task keeps its ID, its
// content and its history. hold.Key is stored for a manual task.
//
// The change is conditional on from: a task already adopted, or changed
// meanwhile, returns ErrConflict.
func (s *Store) AdoptHeldTask(ctx context.Context, taskID string, from Status, hold Hold) (Task, error) {
	if from == "" || from.Valid() {
		return Task{}, fmt.Errorf("%w: only a status unknown to the fleet can be adopted, not %q", ErrInvalidTask, from)
	}
	reason, data, err := hold.normalize()
	if err != nil {
		return Task{}, err
	}
	key := strings.TrimSpace(hold.Key)
	var out Task
	err = s.inTx(ctx, func(tx querier) error {
		t, err := getTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if t.Status != from {
			return fmt.Errorf("%w: %s is %s, not %s", ErrConflict, taskID, t.Status, from)
		}
		if key != "" && t.Source.Kind == SourceIssue {
			return fmt.Errorf("%w: an issue task is identified by its issue and cannot have a hold key", ErrInvalidTask)
		}
		now := toMillis(s.now())
		if _, err := tx.ExecContext(ctx, `UPDATE fleet_tasks SET status = ?, status_reason = ?, updated_at = ?,
			hold_key = ?, hold_data = ?, hold_checked_at = ? WHERE id = ?`,
			string(StatusHeld), reason, now, key, data, now, taskID); err != nil {
			return fmt.Errorf("fleet: adopt task: %w", err)
		}
		if _, err := appendEvent(ctx, tx, taskID, EventStatus,
			StatusChange{From: from, To: StatusHeld, Reason: reason}, now); err != nil {
			return err
		}
		if _, err := appendEvent(ctx, tx, taskID, EventHold, holdEvent(reason, data), now); err != nil {
			return err
		}
		out, err = getTask(ctx, tx, taskID)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return out, nil
}
