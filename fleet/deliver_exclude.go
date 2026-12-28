package fleet

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// EventDeliveryExcluded records the files a delivery left out of its commit
// because they matched the delivery exclusions. Its data holds "files" (the
// paths, at most maxExcludedListed of them) and "count" (how many there were).
const EventDeliveryExcluded = "delivery.excluded"

// maxExcludedListed caps the paths named in one EventDeliveryExcluded.
const maxExcludedListed = 200

// ExcludeMatcher decides which changed files a delivery leaves out.
//
// Patterns use "/" and are relative to the repository root:
//
//   - "*" matches within one path segment, "?" one character of a segment,
//     and "**" any number of segments;
//   - a pattern with no "/" matches a file of that name in any directory
//     ("CLAUDE.md", "*.log");
//   - a pattern with a "/" is matched from the repository root
//     ("gen/go/**/*.pb.go"), as is one that starts with "/" ("/CLAUDE.md");
//   - a pattern ending in "/" matches everything under that directory
//     ("node_modules/", "gen/go/").
//
// Every other character stands for itself.
type ExcludeMatcher struct {
	patterns []string
	exprs    []*regexp.Regexp
}

// NewExcludeMatcher builds a matcher from patterns. Blank patterns and
// repeats are dropped.
func NewExcludeMatcher(patterns ...string) *ExcludeMatcher {
	m := &ExcludeMatcher{patterns: cleanPatterns(patterns)}
	for _, p := range m.patterns {
		m.exprs = append(m.exprs, excludeExpr(p))
	}
	return m
}

// Patterns returns the patterns the matcher uses.
func (m *ExcludeMatcher) Patterns() []string {
	if m == nil {
		return nil
	}
	return append([]string(nil), m.patterns...)
}

// Match reports whether file, a path relative to the repository root, is
// excluded, and by which pattern.
func (m *ExcludeMatcher) Match(file string) (pattern string, ok bool) {
	if m == nil {
		return "", false
	}
	file = strings.TrimPrefix(path.Clean(filepath.ToSlash(file)), "./")
	for i, expr := range m.exprs {
		if expr.MatchString(file) {
			return m.patterns[i], true
		}
	}
	return "", false
}

// cleanPatterns trims patterns and drops blank and repeated ones, keeping
// the order they were given in. It never returns nil.
func cleanPatterns(patterns []string) []string {
	out := make([]string, 0, len(patterns))
	seen := make(map[string]bool, len(patterns))
	for _, p := range patterns {
		p = strings.TrimSpace(filepath.ToSlash(p))
		if p == "" || p == "/" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func excludeExpr(pattern string) *regexp.Regexp {
	anchored := strings.HasPrefix(pattern, "/")
	pattern = strings.TrimPrefix(pattern, "/")
	dir := strings.HasSuffix(pattern, "/")
	pattern = strings.TrimSuffix(pattern, "/")
	if strings.Contains(pattern, "/") {
		anchored = true
	}

	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '*' && strings.HasPrefix(pattern[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case c == '*' && strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if dir {
		b.WriteString("/.*")
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

// statusPaths returns every path `git status` reports as changed in dir,
// staged, unstaged or untracked. A rename gives both of its names.
func statusPaths(ctx context.Context, dir string) ([]string, error) {
	out, err := runGitRaw(ctx, dir, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return nil, fmt.Errorf("git status: %s", orUnknown(strings.TrimSpace(out)))
	}
	var paths []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		entry := fields[i]
		if len(entry) < 4 {
			continue
		}
		paths = append(paths, entry[3:])
		// A rename or copy is followed by the name it came from.
		if (entry[0] == 'R' || entry[0] == 'C') && i+1 < len(fields) {
			i++
			if fields[i] != "" {
				paths = append(paths, fields[i])
			}
		}
	}
	return paths, nil
}

// excludeChanges puts back every uncommitted change in dir that matches m:
// a file the branch has is restored to its committed content, and a file it
// does not have is removed. It returns the paths it put back, sorted.
//
// Only what the agent left uncommitted is touched. Commits the agent made
// itself are its own decision and are delivered as they are.
func excludeChanges(ctx context.Context, dir string, m *ExcludeMatcher) ([]string, error) {
	if len(m.Patterns()) == 0 {
		return nil, nil
	}
	paths, err := statusPaths(ctx, dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var excluded []string
	for _, file := range paths {
		if _, ok := m.Match(file); !ok || seen[file] {
			continue
		}
		seen[file] = true
		if _, err := runGit(ctx, dir, "cat-file", "-e", "HEAD:"+file); err == nil {
			if msg, err := runGit(ctx, dir, "checkout", "-q", "HEAD", "--", file); err != nil {
				return excluded, fmt.Errorf("restore %s: %s", file, orUnknown(msg))
			}
		} else {
			if msg, err := runGit(ctx, dir, "rm", "-q", "-f", "--cached", "--ignore-unmatch", "--", file); err != nil {
				return excluded, fmt.Errorf("unstage %s: %s", file, orUnknown(msg))
			}
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(file))); err != nil && !os.IsNotExist(err) {
				return excluded, fmt.Errorf("remove %s: %v", file, err)
			}
		}
		excluded = append(excluded, file)
	}
	sort.Strings(excluded)
	return excluded, nil
}

func excludedEventData(files []string) map[string]any {
	listed := files
	if len(listed) > maxExcludedListed {
		listed = listed[:maxExcludedListed]
	}
	return map[string]any{"files": listed, "count": len(files)}
}
