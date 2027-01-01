package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/chimerakang/alice-core/process"
)

// PullRequest describes a pull request to open.
type PullRequest struct {
	// Branch is the head branch, already pushed.
	Branch string
	// Base is the branch to merge into.
	Base  string
	Title string
	Body  string
}

// Forge is the code host: where pull requests are opened and merged.
type Forge interface {
	// OpenPullRequest opens a pull request for a pushed branch. dir is a
	// checkout of the repository, used to identify it.
	OpenPullRequest(ctx context.Context, dir string, pr PullRequest) (url string, number int, err error)
	// MergePullRequest merges a pull request with a merge commit, leaving
	// the branch's history as it is. Merging one that is already merged
	// must succeed.
	MergePullRequest(ctx context.Context, dir string, number int) error
	// PullRequestChecks reports the checks (CI runs, status contexts) on a
	// pull request's head commit. A pull request with no checks has an
	// empty list and no error.
	PullRequestChecks(ctx context.Context, dir string, number int) ([]Check, error)
}

// CheckState is where a pull request check stands.
type CheckState string

// Check states. Skipped checks count as passed; cancelled ones as failed.
const (
	CheckPassed  CheckState = "passed"
	CheckSkipped CheckState = "skipped"
	CheckPending CheckState = "pending"
	CheckFailed  CheckState = "failed"
)

// Check is one check on a pull request.
type Check struct {
	// Name identifies the check, e.g. "tests" or "Ruff / ruff".
	Name  string
	State CheckState
}

var (
	// ErrChecksPending is matched by a *PullRequestChecksError while some
	// of the pull request's checks have not finished.
	ErrChecksPending = errors.New("fleet: pull request checks are still running")
	// ErrChecksFailed is matched by a *PullRequestChecksError when some of
	// the pull request's checks failed.
	ErrChecksFailed = errors.New("fleet: pull request checks failed")
)

// PullRequestChecksError is returned by Deliverer.Approve and Merge when the
// pull request was not merged because its checks have not all passed. The
// task is left as it was. Pending and Failed name the checks that stand in
// the way, for the caller to show in its own words.
type PullRequestChecksError struct {
	Number  int
	URL     string
	Pending []string
	Failed  []string
}

func (e *PullRequestChecksError) Error() string {
	var parts []string
	if len(e.Failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(e.Failed, ", "))
	}
	if len(e.Pending) > 0 {
		parts = append(parts, "still running: "+strings.Join(e.Pending, ", "))
	}
	return fmt.Sprintf("fleet: pull request #%d not merged, its checks have not all passed (%s)", e.Number, strings.Join(parts, "; "))
}

// Is matches ErrChecksFailed when a check failed, and ErrChecksPending when
// a check is still running.
func (e *PullRequestChecksError) Is(target error) bool {
	switch target {
	case ErrChecksFailed:
		return len(e.Failed) > 0
	case ErrChecksPending:
		return len(e.Pending) > 0
	}
	return false
}

// checksBlocking returns the error that keeps a pull request with these
// checks from being merged, or nil when every check passed or was skipped.
// Each name is listed once, even when a check ran more than once.
func checksBlocking(number int, url string, checks []Check) error {
	var pending, failed []string
	seen := map[string]bool{}
	add := func(list *[]string, key, name string) {
		if !seen[key] {
			seen[key] = true
			*list = append(*list, name)
		}
	}
	for _, c := range checks {
		name := firstNonEmpty(strings.TrimSpace(c.Name), "(unnamed)")
		switch c.State {
		case CheckPassed, CheckSkipped:
		case CheckPending:
			add(&pending, "pending\x00"+name, name)
		default: // failed, and anything not known to be fine
			add(&failed, "failed\x00"+name, name)
		}
	}
	if len(pending) == 0 && len(failed) == 0 {
		return nil
	}
	return &PullRequestChecksError{Number: number, URL: url, Pending: pending, Failed: failed}
}

// GitHub is a Forge backed by the gh CLI.
type GitHub struct{}

const forgeTimeout = 90 * time.Second

var prNumberRe = regexp.MustCompile(`/pull/(\d+)`)

// OpenPullRequest implements Forge with `gh pr create`.
func (GitHub) OpenPullRequest(ctx context.Context, dir string, pr PullRequest) (string, int, error) {
	out, err := gh(ctx, dir, "pr", "create", "--head", pr.Branch, "--base", pr.Base, "--title", pr.Title, "--body", pr.Body)
	if err != nil {
		return "", 0, fmt.Errorf("gh pr create: %w: %s", err, strings.TrimSpace(out))
	}
	// gh prints the pull request's URL on its last line.
	lines := strings.Fields(out)
	for i := len(lines) - 1; i >= 0; i-- {
		if m := prNumberRe.FindStringSubmatch(lines[i]); m != nil {
			number, _ := strconv.Atoi(m[1])
			return lines[i], number, nil
		}
	}
	return "", 0, fmt.Errorf("gh pr create: no pull request URL in output: %s", strings.TrimSpace(out))
}

// MergePullRequest implements Forge with `gh pr merge --merge`.
func (GitHub) MergePullRequest(ctx context.Context, dir string, number int) error {
	out, err := gh(ctx, dir, "pr", "merge", strconv.Itoa(number), "--merge")
	if err != nil {
		if strings.Contains(strings.ToLower(out), "already merged") {
			return nil
		}
		return fmt.Errorf("gh pr merge %d: %w: %s", number, err, strings.TrimSpace(out))
	}
	return nil
}

// PullRequestChecks implements Forge with `gh pr checks --json`.
func (GitHub) PullRequestChecks(ctx context.Context, dir string, number int) ([]Check, error) {
	out, err := gh(ctx, dir, "pr", "checks", strconv.Itoa(number), "--json", "name,workflow,bucket")
	// gh exits non-zero while checks are pending or have failed, and still
	// prints them; the JSON is what counts.
	var rows []struct {
		Name     string `json:"name"`
		Workflow string `json:"workflow"`
		Bucket   string `json:"bucket"`
	}
	if jsonErr := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); jsonErr != nil {
		if err != nil && strings.Contains(strings.ToLower(out), "no checks reported") {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("gh pr checks %d: %w: %s", number, err, strings.TrimSpace(out))
		}
		return nil, fmt.Errorf("gh pr checks %d: unexpected output: %s", number, strings.TrimSpace(out))
	}
	checks := make([]Check, 0, len(rows))
	for _, r := range rows {
		name := r.Name
		if r.Workflow != "" && r.Workflow != r.Name {
			name = r.Workflow + " / " + r.Name
		}
		var state CheckState
		switch r.Bucket {
		case "pass":
			state = CheckPassed
		case "skipping":
			state = CheckSkipped
		case "pending":
			state = CheckPending
		default: // "fail", "cancel"
			state = CheckFailed
		}
		checks = append(checks, Check{Name: name, State: state})
	}
	return checks, nil
}

func gh(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := process.RunCombinedOutput(ctx, process.Options{
		Dir: dir, Timeout: forgeTimeout, OutputLimit: 64 * 1024, LogPrefix: "fleet.forge",
		// A pull request body can be long; keep it out of the process log.
		LogLabel: "gh " + strings.Join(args[:min(len(args), 3)], " "),
	}, "gh", args...)
	return string(out), err
}
