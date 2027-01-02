package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// External actions are changes outside the task's checkout that discarding
// the task could not undo. A ship agent does not make them: it declares them,
// and Fleet carries out the ones the owner selects, after approval.

// Actions Fleet can carry out. Anything else is kept as ActionManual: shown
// to the owner, never executed.
const (
	ActionIssueComment = "issue.comment"
	ActionIssueClose   = "issue.close"
	ActionIssueReopen  = "issue.reopen"
	ActionPRComment    = "pr.comment"
	ActionPRClose      = "pr.close"
	ActionManual       = "manual"
)

// ExternalAction is one declared change.
type ExternalAction struct {
	// ID is derived from the action itself, so a selection cannot silently
	// come to mean something else after the agent redeclares.
	ID     string `json:"id"`
	Action string `json:"action"`
	// Target is the issue or pull request number, e.g. "#12"; free text for
	// a manual action.
	Target string `json:"target"`
	// Body is the comment to post.
	Body string `json:"body,omitempty"`
	// CloseReason is "completed" or "not planned", for issue.close.
	CloseReason string `json:"close_reason,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Executable reports whether Fleet can carry the action out.
func (a ExternalAction) Executable() bool { return a.Action != ActionManual }

// Number is the issue or pull request the action is about.
func (a ExternalAction) Number() int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(a.Target), "#"))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// ExternalActionState is a declared action and what became of it.
type ExternalActionState struct {
	ExternalAction
	// Executed is true once an attempt was made; OK and Error describe the
	// latest one.
	Executed bool
	OK       bool
	Error    string
	Actor    string
}

// Event types for external actions.
const (
	EventExternalDeclared = "external.declared"
	EventExternalExecuted = "external.executed"
	// EventExternalInvalid: a declaration could not be read.
	EventExternalInvalid = "external.invalid"
)

// CmdExternalAction is the audit log's name for carrying one out.
const CmdExternalAction = "external_action"

var (
	// ErrUnknownAction is returned for a selection that names no declared,
	// executable action.
	ErrUnknownAction = errors.New("fleet: not an executable action of this task")
	// ErrNotApproved is returned for actions of a task whose work the owner
	// has not accepted.
	ErrNotApproved = errors.New("fleet: external actions run only for a done task")
)

// ExternalHost carries out external actions. dir identifies the repository.
type ExternalHost interface {
	Execute(ctx context.Context, dir string, action ExternalAction) error
}

// Execute implements ExternalHost with the gh CLI. No shell is involved, and
// the repository is always the project's own.
func (GitHub) Execute(ctx context.Context, dir string, a ExternalAction) error {
	args, err := externalArgs(a)
	if err != nil {
		return err
	}
	if out, err := gh(ctx, dir, args...); err != nil {
		return fmt.Errorf("gh %s: %w: %s", strings.Join(args[:2], " "), err, strings.TrimSpace(out))
	}
	return nil
}

func externalArgs(a ExternalAction) ([]string, error) {
	number := a.Number()
	if number == 0 {
		return nil, fmt.Errorf("%w: %s has no issue or pull request number", ErrUnknownAction, a.Action)
	}
	n := strconv.Itoa(number)
	switch a.Action {
	case ActionIssueComment:
		return []string{"issue", "comment", n, "--body", a.Body}, nil
	case ActionPRComment:
		return []string{"pr", "comment", n, "--body", a.Body}, nil
	case ActionIssueReopen:
		return []string{"issue", "reopen", n}, nil
	case ActionIssueClose, ActionPRClose:
		args := []string{strings.TrimSuffix(a.Action, ".close"), "close", n}
		if a.Action == ActionIssueClose && a.CloseReason != "" {
			args = append(args, "--reason", a.CloseReason)
		}
		if a.Body != "" {
			args = append(args, "--comment", a.Body)
		}
		return args, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownAction, a.Action)
}

const (
	maxExternalActions = 50
	maxExternalBody    = 16 * 1024
)

var externalBlockRe = regexp.MustCompile("(?ms)^[ \t]*```external-actions[ \t]*\n(.*?)^[ \t]*```")

// ParseExternalActions reads the declaration in an agent's final message: a
// fenced block named external-actions holding a JSON array. The last block
// wins. found is false when there is none; an empty array declares that
// nothing is pending.
func ParseExternalActions(text string) (actions []ExternalAction, found bool, err error) {
	blocks := externalBlockRe.FindAllStringSubmatch(text, -1)
	if len(blocks) == 0 {
		return nil, false, nil
	}
	var raw []struct {
		Action      string          `json:"action"`
		Target      json.RawMessage `json:"target"`
		Body        string          `json:"body"`
		CloseReason string          `json:"close_reason"`
		Reason      string          `json:"reason"`
	}
	if err := json.Unmarshal([]byte(blocks[len(blocks)-1][1]), &raw); err != nil {
		return nil, true, fmt.Errorf("external-actions block is not a JSON array: %w", err)
	}
	if len(raw) > maxExternalActions {
		return nil, true, fmt.Errorf("more than %d external actions declared", maxExternalActions)
	}
	actions = []ExternalAction{}
	seen := map[string]bool{}
	for _, r := range raw {
		var target string
		if json.Unmarshal(r.Target, &target) != nil {
			target = string(r.Target) // a bare number
		}
		a := ExternalAction{
			Action: strings.TrimSpace(r.Action), Target: strings.TrimSpace(target),
			Body: clip(r.Body, maxExternalBody), Reason: clip(strings.TrimSpace(r.Reason), 2000),
		}
		switch strings.ToLower(strings.TrimSpace(r.CloseReason)) {
		case "completed":
			a.CloseReason = "completed"
		case "not planned", "not_planned":
			a.CloseReason = "not planned"
		}
		known := false
		switch a.Action {
		case ActionIssueComment, ActionPRComment:
			known = a.Number() > 0 && strings.TrimSpace(a.Body) != ""
		case ActionIssueClose, ActionIssueReopen, ActionPRClose:
			known = a.Number() > 0
		}
		if known {
			a.Target = "#" + strconv.Itoa(a.Number())
		} else if a.Action != ActionManual {
			a.Target = strings.TrimSpace(a.Action + " " + a.Target)
			a.Action = ActionManual
		}
		sum := sha256.Sum256([]byte(strings.Join([]string{a.Action, a.Target, a.CloseReason, a.Body}, "\x00")))
		a.ID = "ext-" + hex.EncodeToString(sum[:6])
		if !seen[a.ID] {
			seen[a.ID] = true
			actions = append(actions, a)
		}
	}
	return actions, true, nil
}

// ExternalActions returns the task's latest declaration, each action with
// the outcome of its latest execution.
func (s *Store) ExternalActions(ctx context.Context, taskID string) ([]ExternalActionState, error) {
	ev, ok, err := s.lastEvent(ctx, taskID, EventExternalDeclared)
	if err != nil || !ok {
		return nil, err
	}
	var declared struct {
		Actions []ExternalAction `json:"actions"`
	}
	if err := json.Unmarshal(ev.Payload, &declared); err != nil {
		return nil, fmt.Errorf("fleet: read external actions of %s: %w", taskID, err)
	}
	out := make([]ExternalActionState, 0, len(declared.Actions))
	index := map[string]int{}
	for _, a := range declared.Actions {
		index[a.ID] = len(out)
		out = append(out, ExternalActionState{ExternalAction: a})
	}
	var after int64
	for {
		events, err := s.ListEvents(ctx, taskID, after, 500)
		if err != nil {
			return nil, err
		}
		for _, e := range events {
			after = e.ID
			if e.Type != EventExternalExecuted {
				continue
			}
			var done struct {
				ID    string `json:"id"`
				OK    bool   `json:"ok"`
				Error string `json:"error"`
				Actor string `json:"actor"`
			}
			if json.Unmarshal(e.Payload, &done) != nil {
				continue
			}
			if i, known := index[done.ID]; known {
				out[i].Executed, out[i].OK, out[i].Error, out[i].Actor = true, done.OK, done.Error, done.Actor
			}
		}
		if len(events) < 500 {
			return out, nil
		}
	}
}

// selectActions resolves ids against the task's declaration.
func selectActions(states []ExternalActionState, ids []string) ([]ExternalActionState, error) {
	byID := map[string]ExternalActionState{}
	for _, s := range states {
		byID[s.ID] = s
	}
	var out []ExternalActionState
	seen := map[string]bool{}
	for _, id := range ids {
		s, ok := byID[id]
		if !ok || !s.Executable() {
			return nil, fmt.Errorf("%w: %s", ErrUnknownAction, id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, s)
		}
	}
	return out, nil
}

// CheckExternalSelection refuses a selection that names anything the task did
// not declare. Call it before landing, so a stale selection stops the whole
// approval.
func (c *Commander) CheckExternalSelection(ctx context.Context, taskID string, ids []string) error {
	states, err := c.Store.ExternalActions(ctx, taskID)
	if err != nil {
		return err
	}
	_, err = selectActions(states, ids)
	return err
}

// externalMu keeps one action from being carried out twice by two
// approvals arriving together.
var externalMu sync.Mutex

// RunExternalActions carries out the selected actions of a done task, in the
// order given. Each attempt is recorded in the task's events and the audit
// log. One that already succeeded is not repeated. A failed action does not
// stop the rest; the returned states say how each went.
func (c *Commander) RunExternalActions(ctx context.Context, actor Actor, taskID string, ids []string) ([]ExternalActionState, error) {
	if err := c.check(actor); err != nil {
		return nil, err
	}
	externalMu.Lock()
	defer externalMu.Unlock()

	task, err := c.Store.GetTask(ctx, taskID)
	if err != nil {
		return nil, c.audit(ctx, actor, CmdExternalAction, "", taskID, strings.Join(ids, ","), err)
	}
	refuse := func(err error) ([]ExternalActionState, error) {
		return nil, c.audit(ctx, actor, CmdExternalAction, task.ProjectID, taskID, strings.Join(ids, ","), err)
	}
	if task.Status != StatusDone {
		return refuse(fmt.Errorf("%w: task %s is %s", ErrNotApproved, taskID, task.Status))
	}
	project, err := c.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return refuse(err)
	}
	states, err := c.Store.ExternalActions(ctx, taskID)
	if err != nil {
		return refuse(err)
	}
	selected, err := selectActions(states, ids)
	if err != nil {
		return refuse(err)
	}
	host := c.External
	if host == nil {
		host = GitHub{}
	}
	var failed []error
	for i, a := range selected {
		if a.OK {
			continue
		}
		runErr := host.Execute(ctx, project.RepoPath, a.ExternalAction)
		a.Executed, a.OK, a.Actor, a.Error = true, runErr == nil, actor.ID, ""
		if runErr != nil {
			a.Error = clip(runErr.Error(), 500)
			failed = append(failed, fmt.Errorf("%s %s: %w", a.Action, a.Target, runErr))
		}
		selected[i] = a
		recCtx := context.WithoutCancel(ctx)
		_, _ = c.Store.AppendEvent(recCtx, taskID, EventExternalExecuted,
			map[string]any{"id": a.ID, "action": a.Action, "target": a.Target, "ok": a.OK, "error": a.Error, "actor": actor.ID})
		_ = c.audit(recCtx, actor, CmdExternalAction, task.ProjectID, taskID, a.Action+" "+a.Target, runErr)
	}
	return selected, errors.Join(failed...)
}

// shipRules are added to every ship agent's system prompt.
const shipRules = `You are working on a Fleet ship task. Nothing you do may take effect outside this checkout before the owner has reviewed and approved your work.

1. No external writes. Do not close, reopen, comment on or edit any issue or pull request; do not push; do not create or edit releases, tags, repositories or anything else on a remote or an external service. This holds even when the task or an acceptance item asks for it.
2. Declare such actions instead. End your final message with a fenced block named external-actions holding a JSON array, restating every action still pending:

` + "```external-actions" + `
[{"action":"issue.close","target":"#12","close_reason":"not planned","body":"optional closing comment","reason":"why"},
 {"action":"issue.comment","target":"#7","body":"the comment to post","reason":"why"}]
` + "```" + `

   action is one of issue.comment, issue.close, issue.reopen, pr.comment, pr.close, or manual (anything else, described in target and reason; the owner does it). Leave the block out if you never had any; to withdraw earlier ones, end with an empty array. The owner chooses which to run after approving.
3. Use only what you were given. Do not search for, read or use API keys, tokens, passwords or credential and configuration files outside this checkout. Do not install system-wide packages or change the machine.
4. If you need a credential or external service you do not have, stop. Do not work around it. End your final message with one line in exactly this form:

Missing credential: NAME - what it is needed for`

var missingCredentialRe = regexp.MustCompile(`(?mi)^[\s*_>-]*missing credential:[\s*_` + "`" + `]*(.+?)[\s*_` + "`" + `]*$`)

// parseMissingCredential reads an agent's report that it stopped for want of
// a credential.
func parseMissingCredential(text string) (string, bool) {
	m := missingCredentialRe.FindAllStringSubmatch(text, -1)
	if len(m) == 0 {
		return "", false
	}
	what := strings.TrimSpace(m[len(m)-1][1])
	if what == "" || strings.EqualFold(what, "none") || strings.HasPrefix(what, "NAME ") {
		return "", false
	}
	return clip(what, 300), true
}

// DefaultExternalItemPatterns recognize acceptance items that ask for an
// external write. They are anchored at the start of the item, so an item
// about such actions ("the prompt forbids closing issues") is not one.
var DefaultExternalItemPatterns = []string{
	`(?i)[\[(（【]\s*(after approval|核准後執行|核准後)\s*[\])）】]`,
	`^\s*(關閉|重開|重新開啟|改寫|回覆|留言)[^。]*(issue|Issue|ISSUE|PR|pull request|#\d+)`,
	`^\s*在\s*[^。]{0,40}(#\d+|issue|PR)[^。]{0,20}(留言|回覆)`,
	`^\s*(推送|發布|發佈|建立)\s*[^。]{0,30}(release|Release|tag|遠端|remote)`,
	`(?i)^\s*(close|reopen|comment on|reply (on|to)|edit)\b[^.]*(\bissues?\b|\bPRs?\b|pull request|#\d+)`,
	`(?i)^\s*(git push|push (the |this )?(branch|tag|commits?)|publish|create)\b[^.]*\b(release|tag|remote|branch to)\b`,
}

// ItemMatcher decides which acceptance items are external actions.
type ItemMatcher []*regexp.Regexp

// NewItemMatcher compiles patterns; none means DefaultExternalItemPatterns.
func NewItemMatcher(patterns []string) (ItemMatcher, error) {
	if len(patterns) == 0 {
		patterns = DefaultExternalItemPatterns
	}
	out := make(ItemMatcher, 0, len(patterns))
	for _, p := range patterns {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("fleet: external item pattern %q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

var defaultItemMatcher, _ = NewItemMatcher(nil)

// External reports whether the item asks for an external write. A nil
// matcher uses the defaults.
func (m ItemMatcher) External(text string) bool {
	if m == nil {
		m = defaultItemMatcher
	}
	for _, re := range m {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// AfterApprovalNote tells a ship agent how to treat external items.
const AfterApprovalNote = "These acceptance items are external writes, carried out only after the owner approves. Do not perform them and do not count them as yours to complete; declare each in the external-actions block:"
