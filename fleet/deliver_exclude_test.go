package fleet

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestExcludeMatcher(t *testing.T) {
	m := NewExcludeMatcher(" CLAUDE.md ", "*.log", "gen/go/**/*.pb.go", "/top.txt", "node_modules/", "docs/drafts/", "", "CLAUDE.md")
	if got := m.Patterns(); len(got) != 6 {
		t.Fatalf("patterns = %q, want blanks and repeats dropped", got)
	}
	for file, want := range map[string]string{
		"CLAUDE.md":                   "CLAUDE.md",
		"internal/app/CLAUDE.md":      "CLAUDE.md",
		"internal/app/NOTCLAUDE.md":   "",
		"CLAUDE.md.bak":               "",
		"debug.log":                   "*.log",
		"a/b/debug.log":               "*.log",
		"a/b/debug.log.txt":           "",
		"gen/go/alice/v1/fleet.pb.go": "gen/go/**/*.pb.go",
		"gen/go/fleet.pb.go":          "gen/go/**/*.pb.go",
		"other/gen/go/v1/fleet.pb.go": "",
		"gen/go/alice/v1/fleet.go":    "",
		"top.txt":                     "/top.txt",
		"sub/top.txt":                 "",
		"node_modules/x/index.js":     "node_modules/",
		"web/node_modules/x/index.js": "node_modules/",
		"node_modules":                "",
		"docs/drafts/plan.md":         "docs/drafts/",
		"other/docs/drafts/plan.md":   "",
		"./internal/app/CLAUDE.md":    "CLAUDE.md",
		"src/a+b(1).go":               "",
	} {
		got, ok := m.Match(file)
		if got != want || ok != (want != "") {
			t.Errorf("Match(%q) = %q, %v; want %q", file, got, ok, want)
		}
	}
	// A pattern's punctuation stands for itself.
	if _, ok := NewExcludeMatcher("a+b(1).go").Match("src/a+b(1).go"); !ok {
		t.Error("a literal pattern must match its own name")
	}
	if _, ok := NewExcludeMatcher("a.go").Match("axgo"); ok {
		t.Error("a dot must not match any character")
	}
	var none *ExcludeMatcher
	if _, ok := none.Match("x"); ok || none.Patterns() != nil {
		t.Error("a nil matcher excludes nothing")
	}
}

func writeFileT(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestExcludeChanges(t *testing.T) {
	repo := newRepo(t, "web")
	writeFileT(t, filepath.Join(repo, "docs", "CLAUDE.md"), "kept notes\n")
	writeFileT(t, filepath.Join(repo, "gone", "CLAUDE.md"), "to be deleted\n")
	writeFileT(t, filepath.Join(repo, "old name.log"), "tracked log\n")
	gitT(t, repo, "add", "-A")
	gitT(t, repo, "commit", "-q", "-m", "fixtures")

	writeFileT(t, filepath.Join(repo, "docs", "CLAUDE.md"), "")                 // modified
	if err := os.Remove(filepath.Join(repo, "gone", "CLAUDE.md")); err != nil { // deleted
		t.Fatal(err)
	}
	writeFileT(t, filepath.Join(repo, "new", "CLAUDE.md"), "untracked\n") // untracked
	writeFileT(t, filepath.Join(repo, "staged.log"), "staged\n")          // added to the index
	gitT(t, repo, "add", "staged.log")
	gitT(t, repo, "mv", "old name.log", "renamed.txt")                // renamed out of the pattern
	writeFileT(t, filepath.Join(repo, "feature.go"), "package x\n")   // the task's real work
	writeFileT(t, filepath.Join(repo, "README.md"), "hello, world\n") // and a tracked edit

	excluded, err := excludeChanges(ctx, repo, NewExcludeMatcher("CLAUDE.md", "*.log"))
	if err != nil {
		t.Fatalf("excludeChanges: %v", err)
	}
	want := []string{"docs/CLAUDE.md", "gone/CLAUDE.md", "new/CLAUDE.md", "old name.log", "staged.log"}
	if !reflect.DeepEqual(excluded, want) {
		t.Fatalf("excluded = %q, want %q", excluded, want)
	}
	for file, content := range map[string]string{
		"docs/CLAUDE.md": "kept notes\n",
		"gone/CLAUDE.md": "to be deleted\n",
		"old name.log":   "tracked log\n",
		"feature.go":     "package x\n",
		"README.md":      "hello, world\n",
		"renamed.txt":    "tracked log\n",
	} {
		got, err := os.ReadFile(filepath.Join(repo, file))
		if err != nil || string(got) != content {
			t.Errorf("%s = %q (%v), want %q", file, got, err, content)
		}
	}
	for _, file := range []string{"new/CLAUDE.md", "staged.log"} {
		if _, err := os.Stat(filepath.Join(repo, file)); !os.IsNotExist(err) {
			t.Errorf("%s must be removed, stat err = %v", file, err)
		}
	}
	left, err := statusPaths(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range left {
		if _, ok := NewExcludeMatcher("CLAUDE.md", "*.log").Match(file); ok {
			t.Errorf("%s still shows as changed", file)
		}
	}

	// With no patterns nothing is touched.
	writeFileT(t, filepath.Join(repo, "docs", "CLAUDE.md"), "")
	if excluded, err := excludeChanges(ctx, repo, NewExcludeMatcher()); err != nil || excluded != nil {
		t.Fatalf("no patterns: excluded = %q, err = %v", excluded, err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "docs", "CLAUDE.md")); string(got) != "" {
		t.Error("a file must stay as the agent left it when nothing is excluded")
	}
}

func TestExcludedEventDataIsCapped(t *testing.T) {
	files := make([]string, maxExcludedListed+5)
	for i := range files {
		files[i] = "f"
	}
	data := excludedEventData(files)
	if len(data["files"].([]string)) != maxExcludedListed || data["count"] != maxExcludedListed+5 {
		t.Fatalf("data = %d files, count %v", len(data["files"].([]string)), data["count"])
	}
}

func excludedEvent(t *testing.T, store *Store, taskID string) (files []string, found bool) {
	t.Helper()
	events, err := store.ListEvents(ctx, taskID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type != EventDeliveryExcluded {
			continue
		}
		var payload struct {
			Files []string `json:"files"`
			Count int      `json:"count"`
		}
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Count != len(payload.Files) {
			t.Errorf("count = %d for %d files", payload.Count, len(payload.Files))
		}
		return payload.Files, true
	}
	return nil, false
}

func TestDeliver_LeavesOutExcludedChanges(t *testing.T) {
	e := newDeliveryEnv(t, TrustLocalOnly)
	if _, err := e.store.UpdateProject(ctx, "web", func(p *Project) error {
		p.DeliverExclude = []string{"README.md"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.deliverer.DefaultExclude = []string{"*.log"}
	task := e.reviewReady("Add the feature", lineInit, "#touch feature.txt", "#touch README.md", "#touch debug.log", lineResultOK)

	d := e.deliver(task.ID)
	if !d.Committed || d.Task.Status != StatusReviewReady {
		t.Fatalf("delivery = %+v (%s: %s)", d, d.Task.Status, d.Task.StatusReason)
	}
	if got := gitT(t, task.WorktreePath, "show", "--name-only", "--format=", "HEAD"); got != "feature.txt" {
		t.Errorf("the commit holds %q, want only feature.txt", got)
	}
	if changes, _ := gitOut(task.WorktreePath, "status", "--porcelain"); changes != "" {
		t.Errorf("the worktree must be clean after delivery, got %q", changes)
	}
	files, found := excludedEvent(t, e.store, task.ID)
	if !found || !reflect.DeepEqual(files, []string{"README.md", "debug.log"}) {
		t.Errorf("excluded event files = %q (found %v)", files, found)
	}
}

// Changes that are all excluded are no result at all: the task is handled as
// one whose agent changed nothing, and no empty commit is made.
func TestDeliver_OnlyExcludedChanges(t *testing.T) {
	e := newDeliveryEnv(t, TrustDirectPR)
	if _, err := e.store.UpdateProject(ctx, "web", func(p *Project) error {
		p.DeliverExclude = []string{"README.md"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task := e.reviewReady("Add the feature", lineInit, "#touch README.md", lineResultOK)
	head := gitT(t, task.WorktreePath, "rev-parse", "HEAD")

	d := e.deliver(task.ID)
	if d.Task.Status != StatusNeedsDecision || d.Task.StatusReason != "nothing to deliver: the task changed nothing" {
		t.Fatalf("task = %s (%q)", d.Task.Status, d.Task.StatusReason)
	}
	if d.Committed || gitT(t, task.WorktreePath, "rev-parse", "HEAD") != head {
		t.Error("no commit may be made when every change is excluded")
	}
	if e.remoteHas(task.Branch) || len(e.forge.opened) != 0 {
		t.Error("an empty branch must not be pushed or get a pull request")
	}
	if files, found := excludedEvent(t, e.store, task.ID); !found || !reflect.DeepEqual(files, []string{"README.md"}) {
		t.Errorf("excluded event files = %q (found %v)", files, found)
	}
}

func TestDeliver_WithoutExclusionsCommitsEverything(t *testing.T) {
	e := newDeliveryEnv(t, TrustLocalOnly)
	task := e.reviewReady("Add the feature", lineInit, "#touch feature.txt", "#touch README.md", lineResultOK)

	d := e.deliver(task.ID)
	if !d.Committed {
		t.Fatalf("delivery = %+v", d)
	}
	got := strings.Fields(gitT(t, task.WorktreePath, "show", "--name-only", "--format=", "HEAD"))
	if !reflect.DeepEqual(got, []string{"README.md", "feature.txt"}) {
		t.Errorf("the commit holds %q, want both files", got)
	}
	if _, found := excludedEvent(t, e.store, task.ID); found {
		t.Error("no exclusion event without exclusions")
	}
}

func TestProject_DeliverExcludeIsStored(t *testing.T) {
	store := newStore(t)
	repo := newRepo(t, "web")
	p, err := store.RegisterProject(ctx, Project{ID: "web", RepoPath: repo, DeliverExclude: []string{" CLAUDE.md ", "", "gen/", "CLAUDE.md"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"CLAUDE.md", "gen/"}
	if !reflect.DeepEqual(p.DeliverExclude, want) {
		t.Fatalf("registered = %q, want %q", p.DeliverExclude, want)
	}
	if got, err := store.GetProject(ctx, "web"); err != nil || !reflect.DeepEqual(got.DeliverExclude, want) {
		t.Fatalf("stored = %q (%v), want %q", got.DeliverExclude, err, want)
	}
	updated, err := store.UpdateProject(ctx, "web", func(p *Project) error {
		p.DeliverExclude = nil
		return nil
	})
	if err != nil || updated.DeliverExclude == nil || len(updated.DeliverExclude) != 0 {
		t.Fatalf("cleared = %#v (%v), want an empty list", updated.DeliverExclude, err)
	}
	other, err := store.RegisterProject(ctx, Project{ID: "api", RepoPath: newRepo(t, "api")})
	if err != nil || other.DeliverExclude == nil || len(other.DeliverExclude) != 0 {
		t.Fatalf("default = %#v (%v), want an empty list", other.DeliverExclude, err)
	}
}

func TestRun_ShipPromptExplainsDelivery(t *testing.T) {
	r := &Runner{}
	ship := r.prompt(Task{Shape: ShapeShip, Goal: "Add the feature"}, "", RunOptions{})
	if !strings.HasPrefix(ship, "Add the feature") || !strings.Contains(ship, "committed for you") || !strings.Contains(ship, "git status") {
		t.Errorf("ship prompt = %q", ship)
	}
	if scout := r.prompt(Task{Shape: ShapeScout, Goal: "Why is CI red?"}, "", RunOptions{}); strings.Contains(scout, "committed for you") {
		t.Error("a scout changes nothing and needs no delivery note")
	}
	if resumed := r.prompt(Task{Shape: ShapeShip, Goal: "Add the feature"}, "session-1", RunOptions{}); strings.Contains(resumed, "committed for you") {
		t.Error("a resumed session already has the note")
	}
}
