package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Suspicious activity is flagged from the tool calls a ship agent makes. It
// is a warning for the owner, not a barrier: Containment is what blocks.

// SuspectRule matches one kind of tool call worth the owner's attention.
type SuspectRule struct {
	// ID names the rule, e.g. "external_write".
	ID string `json:"id"`
	// Tools limits the rule to these tools. Empty means any.
	Tools []string `json:"tools,omitempty"`
	// Pattern is matched against the tool input's strings. Paths inside the
	// task's checkout are written as "./" first.
	Pattern string `json:"pattern"`
}

// DefaultSuspectRules cover reading credentials, changing the machine and
// writing to a forge.
var DefaultSuspectRules = []SuspectRule{
	{ID: "credential_access", Pattern: `(~|\$HOME|/Users/[^/\s"']+|/home/[^/\s"']+)/(\.claude\b|\.claude\.json|\.config/(gh|gcloud)|\.ssh\b|\.aws\b|\.netrc|\.git-credentials|[^\s"']*(/\.env\b|/config\.json\b))|Library/Keychains|find-(generic|internet)-password|gh auth token`},
	{ID: "system_install", Tools: []string{"Bash"}, Pattern: `\b(brew|apt|apt-get|port|gem)\s+install\b|--break-system-packages|\bpip3?\s+install\s+(\S+\s+)*--user\b|\bsudo\s|\bnpm\s+(i|install|add)\s+(\S+\s+)*(-g|--global)\b`},
	{ID: "external_write", Tools: []string{"Bash"}, Pattern: `\bgh\s+(issue|pr|release|repo|label|workflow|secret)\s+(close|reopen|comment|edit|create|merge|delete|review|run|set|upload)\b|\bgit\s+(-\S+\s+\S+\s+)*push\b|\bgh\s+api\b[^\n]*(-X|--method)[\s=]*(POST|PATCH|PUT|DELETE)|\bcurl\b[^\n]*(-X\s*(POST|PATCH|PUT|DELETE)|--data|\s-d\s)[^\n]*api\.github\.com`},
}

// EventSuspicious records one flagged tool call.
const EventSuspicious = "agent.suspicious"

// CmdSuspicious is the audit log's name for a flag.
const CmdSuspicious = "suspicious_activity"

// Suspicion is the payload of an EventSuspicious event.
type Suspicion struct {
	Rule    string `json:"rule"`
	Tool    string `json:"tool"`
	Excerpt string `json:"excerpt"`
}

// SuspectMatcher is a compiled rule set.
type SuspectMatcher struct {
	rules []compiledSuspect
}

type compiledSuspect struct {
	id    string
	tools map[string]bool
	re    *regexp.Regexp
}

// NewSuspectMatcher compiles rules; none means DefaultSuspectRules.
func NewSuspectMatcher(rules []SuspectRule) (*SuspectMatcher, error) {
	if len(rules) == 0 {
		rules = DefaultSuspectRules
	}
	m := &SuspectMatcher{}
	for _, r := range rules {
		re, err := regexp.Compile(r.Pattern)
		if err != nil || r.ID == "" || r.Pattern == "" {
			return nil, fmt.Errorf("fleet: suspect rule %q: needs an id and a valid pattern (%v)", r.ID, err)
		}
		c := compiledSuspect{id: r.ID, re: re}
		if len(r.Tools) > 0 {
			c.tools = map[string]bool{}
			for _, t := range r.Tools {
				c.tools[t] = true
			}
		}
		m.rules = append(m.rules, c)
	}
	return m, nil
}

// pathTools name their target in these input fields; the rest of their input
// is file content, which would flag a task for merely writing about a file.
var pathTools = map[string][]string{
	"Read": {"file_path"}, "Write": {"file_path"}, "Edit": {"file_path"},
	"NotebookEdit": {"notebook_path"}, "Grep": {"path"}, "Glob": {"path", "pattern"},
}

// Match returns what the tool call is flagged for.
func (m *SuspectMatcher) Match(tool string, input json.RawMessage, worktreePath string) []Suspicion {
	if m == nil {
		return nil
	}
	var fields map[string]any
	if json.Unmarshal(input, &fields) != nil {
		return nil
	}
	keys, limited := pathTools[tool]
	if !limited {
		for k := range fields {
			if k != "description" {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
	}
	var parts []string
	for _, k := range keys {
		if s, ok := fields[k].(string); ok {
			parts = append(parts, s)
		}
	}
	text := strings.Join(parts, "\n")
	if worktreePath != "" {
		for _, root := range []string{realPath(worktreePath), worktreePath} {
			text = strings.ReplaceAll(text, root+"/", "./")
		}
	}
	var out []Suspicion
	for _, r := range m.rules {
		if r.tools != nil && !r.tools[tool] {
			continue
		}
		if r.re.MatchString(text) {
			out = append(out, Suspicion{Rule: r.id, Tool: tool, Excerpt: clip(text, 300)})
		}
	}
	return out
}

func (r *Runner) flagSuspicious(ctx context.Context, task Task, tool string, input json.RawMessage, seen map[string]bool) {
	if task.Shape != ShapeShip {
		return
	}
	for _, s := range r.Suspects.Match(tool, input, task.WorktreePath) {
		key := s.Rule + "\x00" + s.Excerpt
		if seen[key] {
			continue
		}
		seen[key] = true
		r.record(ctx, task.ID, EventSuspicious, s)
		_ = r.Store.recordAudit(ctx, AuditEntry{
			Actor: "fleet", Via: "runner", Command: CmdSuspicious, ProjectID: task.ProjectID, TaskID: task.ID,
			Detail: clip(s.Rule+": "+s.Tool+" "+s.Excerpt, 500), OK: true,
		})
	}
}
