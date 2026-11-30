package bot

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
)

// These tests cover what a review of a large pull request does to look
// closely: it reads the repository's rule books, splits the diff into parts a
// model can read closely, looks twice at a part that came back clean, and
// looks at how the parts fit together.

// addedPatch is the diff of a new file of n lines, each about 100 bytes.
func addedPatch(n int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "@@ -0,0 +1,%d @@", n)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&sb, "\n+line %d %s", i, strings.Repeat("x", 90))
	}
	return sb.String()
}

func addedFile(name string, lines int) map[string]any {
	return map[string]any{"filename": name, "status": "added", "additions": lines, "patch": addedPatch(lines)}
}

// bigContext leaves room for parts of the capped size, whatever the
// skill and the tools take.
func bigContext(cfg *settings.Settings) {
	noApproval(cfg)
	cfg.LLM.ContextTokens, cfg.LLM.MaxOutputTokens = 400_000, 4096
}

func TestConfigGuidelines(t *testing.T) {
	const config = `
language: en-GB
knowledge_base:
  code_guidelines:
    enabled: true
    filePatterns:
      - AGENTS.md
      - files: docs/security-coding-rules.md
        applyTo: "**"
      - files:
          - docs/web-rules.md
          - docs/web-testing.md
        applyTo:
          - "web/**"
      - "!docs/excluded.md"
      - 7
      - files: ""
`
	got := configGuidelines(config)
	want := []guidelineRule{
		{files: []string{"AGENTS.md"}},
		{files: []string{"docs/security-coding-rules.md"}, applyTo: []string{"**"}},
		{files: []string{"docs/web-rules.md", "docs/web-testing.md"}, applyTo: []string{"web/**"}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rules = %v, want %v", got, want)
	}

	for name, config := range map[string]string{
		"switched off":   "knowledge_base:\n  code_guidelines:\n    enabled: false\n    filePatterns: [AGENTS.md]\n",
		"no such key":    "reviews:\n  profile: chill\n",
		"not yaml":       "knowledge_base: [unclosed",
		"wrong type":     "knowledge_base:\n  code_guidelines:\n    filePatterns: AGENTS.md\n",
		"nothing at all": "",
	} {
		if got := configGuidelines(config); len(got) != 0 {
			t.Errorf("%s: rules = %v, want none", name, got)
		}
	}

	var many strings.Builder
	many.WriteString("knowledge_base:\n  code_guidelines:\n    filePatterns:\n")
	for i := 0; i < maxConfigRules+20; i++ {
		fmt.Fprintf(&many, "      - docs/rule-%d.md\n", i)
	}
	if got := configGuidelines(many.String()); len(got) != maxConfigRules {
		t.Errorf("%d rules read, want at most %d", len(got), maxConfigRules)
	}
}

func TestSelectDocsHonoursApplyTo(t *testing.T) {
	docs := []projectDoc{
		{Path: "docs/everywhere.md", Content: "everywhere"},
		{Path: "docs/web.md", Content: "web only", ApplyTo: []string{"web/**"}},
		{Path: "docs/api.md", Content: "api only", ApplyTo: []string{"api/**", "web/**"}},
	}
	_, used, _ := selectDocs(docs, []string{"main.go"}, 10_000)
	if got := strings.Join(used, ","); got != "docs/everywhere.md" {
		t.Errorf("a change outside both scopes used %s", got)
	}
	_, used, _ = selectDocs(docs, []string{"main.go", "web/page.ts"}, 10_000)
	if got := strings.Join(used, ","); got != "docs/everywhere.md,docs/web.md,docs/api.md" {
		t.Errorf("a change under web/ used %s", got)
	}
}

// The files a repository's CodeRabbit config names are its rule books: they
// reach the model whole, unless the config scopes them to files the PR
// doesn't change.
func TestReviewReadsTheGuidelinesCodeRabbitNames(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	long := strings.Repeat("A rule that is stated at length. ", 900) + "THE LAST RULE IN THE FILE" // about 30,000 characters
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": `
knowledge_base:
  code_guidelines:
    filePatterns:
      - files: docs/security-coding-rules.md
        applyTo: "**"
      - files: docs/web-rules.md
        applyTo: "web/**"
`,
		"docs/security-coding-rules.md": "Validate current access before using cached data.\n" + long,
		"docs/web-rules.md":             "Rules for the web app only.",
		"docs/unlisted.md":              "Not named by anything.",
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	sys := e.lm.systems["code_review"][0]
	for _, want := range []string{"## File: docs/security-coding-rules.md", "Validate current access before using cached data.", "THE LAST RULE IN THE FILE", "## File: CLAUDE.md"} {
		if !strings.Contains(sys, want) {
			t.Errorf("review system prompt lacks %q", want)
		}
	}
	for _, unwanted := range []string{"docs/web-rules.md", "Rules for the web app only", "Not named by anything"} {
		if strings.Contains(sys, unwanted) {
			t.Errorf("review system prompt has %q", unwanted)
		}
	}
	for _, ref := range e.gh.docRefs {
		if ref != "bbb222" {
			t.Errorf("a guideline file or the config was read at %q, want the base commit bbb222", ref)
		}
	}
}

// A repository with no config, or one that turns its guidelines off, costs
// nothing and changes nothing.
func TestReviewWithoutACodeRabbitConfig(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": "knowledge_base:\n  code_guidelines:\n    enabled: false\n    filePatterns: [docs/rules.md]\n",
		"docs/rules.md":    "Never sent.",
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if sys := e.lm.systems["code_review"][0]; strings.Contains(sys, "Never sent.") || !strings.Contains(sys, "## File: CLAUDE.md") {
		t.Errorf("review system prompt wrong with guidelines switched off in the config:\n%s", sys)
	}
}

func TestBuildPlanCapsAPart(t *testing.T) {
	var files []github.PRFile
	for i := 0; i < 6; i++ {
		files = append(files, github.PRFile{Filename: fmt.Sprintf("f%d.go", i), Status: "added", Patch: addedPatch(300)})
	}
	// Room for all of it in one part, as a model with a large context has.
	p := buildPlan(settings.Defaults(), files, 5_000_000)
	if len(p.batches) < 2 {
		t.Fatalf("parts = %d for %d characters of diff, want it split", len(p.batches), len(files)*len(files[0].Patch))
	}
	for i, bt := range p.batches {
		if len(bt.text) > maxPartChars {
			t.Errorf("part %d holds %d characters, over the %d cap", i+1, len(bt.text), maxPartChars)
		}
	}
	var seen []string
	for _, bt := range p.batches {
		seen = append(seen, bt.paths...)
	}
	if len(seen) != len(files) {
		t.Errorf("parts hold %v, want each of the %d files once", seen, len(files))
	}

	// One hunk that is bigger than the cap is not cut to it: it's all the
	// code there is to review of that file.
	one := github.PRFile{Filename: "huge.go", Status: "added", Patch: addedPatch(1500)} // about 165,000 characters
	p = buildPlan(settings.Defaults(), []github.PRFile{one}, 5_000_000)
	if len(p.batches) != 1 || strings.Contains(p.batches[0].text, "(hunk truncated)") || !strings.Contains(p.batches[0].text, "line 1500 ") {
		t.Errorf("a single large hunk was cut: %d parts", len(p.batches))
	}
}

func TestMinPasses(t *testing.T) {
	small, big := batch{text: strings.Repeat("x", secondLookChars-1)}, batch{text: strings.Repeat("x", secondLookChars)}
	rescope := &reviewScope{since: "aaa111"}
	for _, c := range []struct {
		name  string
		bt    batch
		scope *reviewScope
		want  int
	}{
		{"a small part", small, nil, 1},
		{"a large part", big, nil, 2},
		{"a large part of a re-review", big, rescope, 1},
	} {
		if got := minPasses(c.bt, c.scope); got != c.want {
			t.Errorf("%s: %d passes, want %d", c.name, got, c.want)
		}
	}
}

// A part of a few hundred lines that comes back clean is looked at again,
// and told that nothing found is the doubtful answer. A small one isn't.
func TestCleanLargePartGetsASecondLook(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if n := len(e.lm.prompts["code_review"]); n != 1 {
		t.Fatalf("a small clean diff took %d requests, want 1", n)
	}

	e = newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("big.go", 200)} // about 22,000 characters
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 2 {
		t.Fatalf("a large clean diff took %d requests, want 2", len(prompts))
	}
	for _, want := range []string{"This is pass 2", "Earlier passes found nothing", "If a later step fails after an earlier one succeeded", "tied to the item's identity"} {
		if !strings.Contains(prompts[1], want) {
			t.Errorf("second look lacks %q:\n%s", want, prompts[1])
		}
	}
	if strings.Contains(prompts[0], "This is pass") {
		t.Errorf("the first look was presented as a repeat")
	}
	if strings.Contains(prompts[1], "how the parts fit together") || strings.Contains(prompts[1], "split into") {
		t.Errorf("a single part got the cross-part prompt")
	}
}

// A pull request too big for one part is split by size, each part gets its
// second look, and one more pass follows the changes across the parts,
// with a map of what each changed and no diff.
func TestIntegrationPassAcrossParts(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), bigContext)
	e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
	crossPart := `{"path":"big1.go","line":5,"severity":"P2","title":"Replay accepts what big3.go refuses","body":"x"}`
	e.lm.reviews = []string{
		reviewOf(), reviewOf(), // part 1, and its second look
		reviewOf(), reviewOf(), // part 2, and its second look
		reviewOf(crossPart), // across the parts
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 5 {
		t.Fatalf("model asked %d times, want 5 (two parts twice, then across them)", len(prompts))
	}
	for i, want := range []string{"This is part 1 of 2", "This is pass 2", "This is part 2 of 2", "This is pass 2"} {
		if !strings.Contains(prompts[i], want) {
			t.Errorf("request %d lacks %q", i+1, want)
		}
	}
	across := prompts[4]
	for _, want := range []string{
		"split into 2 parts", "Part 1:", "- main.go:", "- big1.go: 1-400", "Part 2:", "- big3.go: 1-400",
		"What the parts' reviewers said about their parts:", "- Adds a division.", "read_file",
	} {
		if !strings.Contains(across, want) {
			t.Errorf("cross-part request lacks %q:\n%s", want, across)
		}
	}
	if strings.Contains(across, "### File:") || strings.Contains(across, "line 7 xxxxxxxx") {
		t.Errorf("the cross-part request carries diff:\n%.2000s", across)
	}
	if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 1 {
		t.Fatalf("want one review with the cross-part finding, got %+v", e.gh.reviews)
	}
	if c := e.gh.reviews[0].Comments[0]; c.Path != "big1.go" || c.Line != 5 || !strings.Contains(c.Body, "Replay accepts what big3.go refuses") {
		t.Errorf("review comment = %+v", c)
	}

	// A re-review of a change in one part looks at that part once: no second
	// look at what it didn't change, and no cross-part pass.
	before := len(prompts)
	const changed = "@@ -2,1 +2,2 @@\n line 2\n+changed"
	e.push("ccc333", e.gh.patch, e.gh.content, reviewOf(), "2026-01-01T00:10:00Z")
	e.gh.mu.Lock()
	e.gh.compareFiles = []any{map[string]any{"filename": "big1.go", "status": "modified", "patch": changed}}
	e.gh.mu.Unlock()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	after := e.lm.prompts["code_review"][before:]
	if len(after) != 1 || !strings.Contains(after[0], "This is a re-review after new commits") || strings.Contains(after[0], "split into 2 parts. A separate") {
		t.Errorf("re-review made %d requests, want the one part with the change:\n%v", len(after), after)
	}
}

// Without the tools there is nothing to follow the parts with, and a
// failed cross-part pass costs the review nothing it already has.
func TestIntegrationPassNeedsToolsAndKeepsWhatPartsFound(t *testing.T) {
	setup := func(tune func(*settings.Settings)) *reviewEnv {
		e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { bigContext(cfg); tune(cfg) })
		e.gh.extraFiles = []any{addedFile("big1.go", 400), addedFile("big2.go", 400), addedFile("big3.go", 400)}
		return e
	}

	e := setup(func(cfg *settings.Settings) { cfg.LLM.NoTools = true })
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	for _, p := range e.lm.prompts["code_review"] {
		if strings.Contains(p, "You are the last reviewer") {
			t.Errorf("a review without tools ran the cross-part pass")
		}
	}

	e = setup(func(*settings.Settings) {})
	found := `{"path":"big2.go","line":9,"severity":"P2","title":"Division by zero panics","body":"Always."}`
	// Part 1 (a finding, so it is asked again), part 2 twice; the fifth
	// request, across the parts, fails.
	e.lm.reviews = []string{reviewOf(found), reviewOf(), reviewOf(), reviewOf()}
	e.lm.failOffer = 5
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if e.lm.toolOffers != 5 {
		t.Fatalf("model asked %d times, want 5 (the last, across the parts, failing)", e.lm.toolOffers)
	}
	if len(e.gh.reviews) != 1 || !slices.ContainsFunc(e.gh.reviews[0].Comments, func(c github.DraftComment) bool { return c.Path == "big2.go" && c.Line == 9 }) {
		t.Errorf("the finding from a part is missing from the review after the cross-part pass failed: %+v", e.gh.reviews)
	}
}
