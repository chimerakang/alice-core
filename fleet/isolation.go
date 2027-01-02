package fleet

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Isolation says whether a task really ran inside the sandbox, from what was
// recorded as it ran and not from how the host is configured now.
type Isolation struct {
	// Contained is true when every agent run of the task was in the sandbox,
	// there was at least one, and every check of it that ran a command was
	// in the sandbox too. Each run is recorded as contained only after the
	// sandbox was seen to hold.
	Contained bool
	// Reason says why Contained is false. It is empty when it is true.
	Reason string
	// Runs counts the task's agent runs, ContainedRuns those in the sandbox.
	Runs          int
	ContainedRuns int

	lastRunContained bool
}

// Isolation reports whether the task ran contained. Use it before acting on
// a task without the owner, such as delivering it automatically: one run
// outside the sandbox, at any time in the task's life, makes it false. So
// does anything recorded before containment existed, and a scout, which is
// never contained.
func (s *Store) Isolation(ctx context.Context, taskID string) (Isolation, error) {
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return Isolation{}, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT type, payload FROM fleet_task_events
		WHERE task_id = ? AND type IN (?, ?) ORDER BY id`, taskID, EventRunStarted, EventVerification)
	if err != nil {
		return Isolation{}, fmt.Errorf("fleet: read isolation of %s: %w", taskID, err)
	}
	defer rows.Close()
	var iso Isolation
	openChecks := false
	for rows.Next() {
		var kind string
		var body sql.NullString
		if err := rows.Scan(&kind, &body); err != nil {
			return Isolation{}, fmt.Errorf("fleet: read isolation of %s: %w", taskID, err)
		}
		var ev struct {
			Contained bool              `json:"contained"`
			Checks    []json.RawMessage `json:"checks"`
		}
		// What cannot be read does not count as contained.
		if json.Unmarshal([]byte(body.String), &ev) != nil {
			ev.Contained, ev.Checks = false, []json.RawMessage{nil}
		}
		if kind == EventVerification {
			openChecks = openChecks || (!ev.Contained && len(ev.Checks) > 0)
			continue
		}
		iso.Runs++
		iso.lastRunContained = ev.Contained
		if ev.Contained {
			iso.ContainedRuns++
		}
	}
	if err := rows.Err(); err != nil {
		return Isolation{}, fmt.Errorf("fleet: read isolation of %s: %w", taskID, err)
	}
	switch {
	case task.Shape != ShapeShip:
		iso.Reason = "only ship tasks are contained"
	case iso.Runs == 0:
		iso.Reason = "the task has not run"
	case iso.ContainedRuns < iso.Runs:
		iso.Reason = fmt.Sprintf("%d of %d agent runs were outside the sandbox", iso.Runs-iso.ContainedRuns, iso.Runs)
	case openChecks:
		iso.Reason = "verification commands ran outside the sandbox"
	default:
		iso.Contained = true
	}
	return iso, nil
}

// sessionContained reports whether the agent session was last used by a
// contained run.
func (s *Store) sessionContained(ctx context.Context, taskID, sessionID string) (bool, error) {
	// The run that reported the session, or the latest when none did.
	var body sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT payload FROM fleet_task_events
		WHERE task_id = ? AND type = ? AND id < COALESCE((SELECT MAX(id) FROM fleet_task_events
			WHERE task_id = ? AND type = ? AND json_extract(payload, '$.session_id') = ?), 9223372036854775807)
		ORDER BY id DESC LIMIT 1`, taskID, EventRunStarted, taskID, EventAgentInit, sessionID).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("fleet: read the session of %s: %w", taskID, err)
	}
	var run struct {
		Contained bool `json:"contained"`
	}
	_ = json.Unmarshal([]byte(body.String), &run)
	return run.Contained, nil
}

// nestedRepository returns a git repository inside the checkout of a task
// that has run contained, or "" when there is none or it never did.
//
// Git looks into a repository it finds as a submodule and runs the programs
// that one's own configuration names. The agent can write that configuration,
// so Fleet, whose git is outside the sandbox, must not go in. Listing the
// index and looking for .git entries runs nothing.
func (s *Store) nestedRepository(ctx context.Context, task Task) (string, error) {
	iso, err := s.Isolation(ctx, task.ID)
	if err != nil {
		return "", err
	}
	if iso.ContainedRuns == 0 {
		return "", nil
	}
	index, err := runGitRaw(ctx, task.WorktreePath, "-c", "core.fsmonitor=false", "ls-files", "-s", "-z")
	if err != nil {
		return "", fmt.Errorf("git ls-files: %s", orUnknown(index))
	}
	for _, entry := range strings.Split(index, "\x00") {
		info, name, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(info, "160000 ") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(task.WorktreePath, filepath.FromSlash(name), ".git")); !errors.Is(err, os.ErrNotExist) {
			return name, nil
		}
	}
	// One that is not in the index yet is listed as a directory; git add
	// would make it a submodule.
	others, err := runGitRaw(ctx, task.WorktreePath, "-c", "core.fsmonitor=false", "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("git ls-files: %s", orUnknown(others))
	}
	for _, name := range strings.Split(others, "\x00") {
		if strings.HasSuffix(name, "/") {
			return strings.TrimSuffix(name, "/"), nil
		}
	}
	return "", nil
}
