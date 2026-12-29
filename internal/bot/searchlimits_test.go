package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

// A search's pattern and glob are limited in size, compiled size included,
// while the patterns a review needs still work.
func TestSearchPatternLimits(t *testing.T) {
	rt := cachedTools(map[string]string{"pkg/util.go": "func Owner(id int) int { return id }\n"}, nil, false)
	ctx := context.Background()
	for name, c := range map[string]struct{ pattern, glob, want string }{
		"long":         {strings.Repeat("a", maxPatternLen+1), "", "too long"},
		"large repeat": {"x{1000}y{1000}z{100}", "", "too complex"},
		"nested":       {"((a{100}){10}){10}", "", "Error"},
		"long glob":    {"a", strings.Repeat("a", maxPathGlobLen+1), "path_glob is too long"},
		"not a regexp": {"Owner(", "", "not a valid RE2"},
		"empty":        {"", "", "give a pattern"},
	} {
		if out := rt.search(ctx, "h", c.pattern, c.glob); !strings.HasPrefix(out, "Error: ") && c.want != "Error" || !strings.Contains(out, c.want) {
			t.Errorf("%s: %q", name, textutil.Truncate(out, 200))
		}
	}
	for _, pattern := range []string{`Owner\(`, `func\s+\w+\(`, `(?i)owner|repo|user`, `\w{1,40}\(id`} {
		if out := rt.search(ctx, "h", pattern, "pkg/**"); !strings.Contains(out, "func Owner(id int)") {
			t.Errorf("%s found %q", pattern, out)
		}
	}
}

// Only the start of a very long line is searched, and the answer says so.
func TestSearchLongLines(t *testing.T) {
	rt := cachedTools(map[string]string{"min.js": "early " + strings.Repeat("x", maxSearchedLine) + " late\nnext late\n"}, nil, false)
	ctx := context.Background()
	if out := rt.search(ctx, "h", "early", ""); !strings.Contains(out, "early") || !strings.Contains(out, "1 lines are longer") {
		t.Errorf("start of the line: %q", textutil.Truncate(out, 300))
	}
	out := rt.search(ctx, "h", " late", "")
	if !strings.Contains(out, "next late") || strings.Contains(out, "xxx") || !strings.Contains(out, "isn't shown") {
		t.Errorf("past what's searched: %q", textutil.Truncate(out, 300))
	}
	if out := rt.search(ctx, "h", "x late", ""); strings.HasPrefix(out, "No matches") && !strings.Contains(out, "searched") {
		t.Errorf("nothing found reads as if all of it was searched: %q", out)
	}
}

// A search ends soon after its time is up, or its review is stopped, however
// many lines are left.
func TestSearchKeepsToItsTime(t *testing.T) {
	line := strings.Repeat("ab", maxSearchedLine/4) + "\n"
	files := map[string]string{}
	for i := range 8 {
		files[fmt.Sprintf("f%d.txt", i)] = strings.Repeat(line, 450)
	}
	rt := cachedTools(files, nil, false)
	const slow = `(a|b|ab)*(a|b|ba)*(a|b){1,40}c`
	old := maxSearchTime
	maxSearchTime = 50 * time.Millisecond
	t.Cleanup(func() { maxSearchTime = old })
	start := time.Now()
	out := rt.search(context.Background(), "h", slow, "")
	if took := time.Since(start); !strings.Contains(out, "stopped after") || took > 5*time.Second {
		t.Errorf("after %s: %q", took, textutil.Truncate(out, 200))
	}
	maxSearchTime = old
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	out = rt.search(ctx, "h", slow, "")
	if took := time.Since(start); !strings.Contains(out, "review was stopped") || took > 5*time.Second {
		t.Errorf("a stopped review, after %s: %q", took, textutil.Truncate(out, 200))
	}
}
