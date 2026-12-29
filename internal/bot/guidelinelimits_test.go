package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A config's patterns are limited in all, those of applyTo and those an alias
// repeats included. The entries before the limit are used, whole ones only.
func TestConfigPatternsAreLimited(t *testing.T) {
	config := func(entries, applyTo int) string {
		var sb strings.Builder
		sb.WriteString("knowledge_base:\n  code_guidelines:\n    filePatterns:\n")
		for i := range entries {
			fmt.Fprintf(&sb, "      - files: docs/%d.md\n        applyTo:\n", i)
			for j := range applyTo {
				fmt.Fprintf(&sb, "          - src/%d/%d/**\n", i, j)
			}
		}
		return sb.String()
	}
	rules, err := configGuidelines(config(10, 9)) // 100
	if err != nil || len(rules) != 10 {
		t.Errorf("%d rules of 100 patterns, %v; want all 10", len(rules), err)
	}
	rules, err = configGuidelines(config(20, 9))
	if !errors.Is(err, errConfigPatterns) || len(rules) != 10 || len(rules[9].applyTo) != 9 {
		t.Errorf("%d rules of 200 patterns, %v; want the first 10", len(rules), err)
	}
	if rules, err = configGuidelines(config(1, 5000)); !errors.Is(err, errConfigPatterns) || len(rules) != 0 {
		t.Errorf("%d rules of one entry too large, %v; want none", len(rules), err)
	}

	aliased := "x: &many [" + strings.TrimSuffix(strings.Repeat("a/**, ", 40), ", ") + "]\n" +
		"knowledge_base:\n  code_guidelines:\n    filePatterns:\n" + strings.Repeat("      - {files: a.md, applyTo: *many}\n", 30)
	if rules, err = configGuidelines(aliased); !errors.Is(err, errConfigPatterns) || len(rules) != 2 {
		t.Errorf("%d rules through an alias, %v; want 2", len(rules), err)
	}
}

// A scoped document applies to the changes its patterns match, and working
// that out is quick for many documents and files, and stops with the review.
func TestScopeMatcher(t *testing.T) {
	scope := func(ps ...string) *docScope { return &docScope{compileGlobs(ps)} }
	web, api := scope("web/**"), scope("api/**", "*.proto")
	applies := scopeMatcher(context.Background(), []string{"api/x.go", "README.md"})
	for _, c := range []struct {
		scopes []*docScope
		want   bool
	}{{nil, true}, {[]*docScope{web}, false}, {[]*docScope{api}, true}, {[]*docScope{web, api}, true}} {
		if got := applies(c.scopes); got != c.want {
			t.Errorf("%d scopes: %v, want %v", len(c.scopes), got, c.want)
		}
	}

	var paths []string
	for i := range 3000 {
		paths = append(paths, fmt.Sprintf("some/long/directory/name/file%d.go", i))
	}
	start := time.Now()
	applies = scopeMatcher(context.Background(), paths)
	for range maxDocCandidates {
		if applies([]*docScope{web, api}) {
			t.Fatal("matched")
		}
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("%d documents took %s", maxDocCandidates, took)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if scopeMatcher(ctx, []string{"web/a"})([]*docScope{web}) {
		t.Error("still matching for a review that was stopped")
	}
}
