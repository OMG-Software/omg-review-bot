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
      - files: "docs/a.md, docs/b.md"
        applyTo: "web/**, api/**"
      - "docs/*.{md,mdx}, docs/x.md"
      - files: ["docs/c.md, docs/d.md", docs/e.md]
      - "!docs/excluded.md"
      - 7
      - files: ""
`
	got, err := configGuidelines(config)
	if err != nil {
		t.Fatal(err)
	}
	want := []guidelineRule{
		{files: []string{"AGENTS.md"}},
		{files: []string{"docs/security-coding-rules.md"}, applyTo: []string{"**"}},
		{files: []string{"docs/web-rules.md", "docs/web-testing.md"}, applyTo: []string{"web/**"}},
		// CodeRabbit takes comma-separated globs; a comma in braces is the pattern's own.
		{files: []string{"docs/a.md", "docs/b.md"}, applyTo: []string{"web/**", "api/**"}},
		{files: []string{"docs/*.{md,mdx}", "docs/x.md"}},
		{files: []string{"docs/c.md", "docs/d.md", "docs/e.md"}},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rules = %v, want %v", got, want)
	}

	for name, config := range map[string]string{
		"switched off":   "knowledge_base:\n  code_guidelines:\n    enabled: false\n    filePatterns: [AGENTS.md]\n",
		"no such key":    "reviews:\n  profile: chill\n",
		"nothing at all": "",
	} {
		if got, err := configGuidelines(config); len(got) != 0 || err != nil {
			t.Errorf("%s: rules = %v, error %v; want none", name, got, err)
		}
	}
	// A config that can't be read says so, so it can be logged.
	for name, config := range map[string]string{
		"not YAML":   "knowledge_base: [unclosed",
		"wrong type": "knowledge_base:\n  code_guidelines:\n    filePatterns: AGENTS.md\n",
	} {
		if got, err := configGuidelines(config); len(got) != 0 || err == nil {
			t.Errorf("%s: rules = %v, error %v; want no rules and an error", name, got, err)
		}
	}

	var many strings.Builder
	many.WriteString("knowledge_base:\n  code_guidelines:\n    filePatterns:\n")
	for i := 0; i < maxConfigRules+20; i++ {
		fmt.Fprintf(&many, "      - docs/rule-%d.md\n", i)
	}
	if got, _ := configGuidelines(many.String()); len(got) != maxConfigRules {
		t.Errorf("%d rules read, want at most %d", len(got), maxConfigRules)
	}
}

func TestSelectDocsHonoursApplyTo(t *testing.T) {
	docs := []projectDoc{
		{Path: "docs/everywhere.md", Content: "everywhere"},
		{Path: "docs/web.md", Content: "web only", scopes: []*docScope{{compileGlobs([]string{"web/**"})}}},
		{Path: "docs/api.md", Content: "api only", scopes: []*docScope{{compileGlobs([]string{"api/**"})}, {compileGlobs([]string{"web/**"})}}},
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

// Braces are alternatives in a glob, in every list of patterns, as CodeRabbit's
// config writes them. Braces that don't make a choice are just characters.
func TestBraceGlobs(t *testing.T) {
	for _, c := range []struct {
		pat, path string
		want      bool
	}{
		{"docs/*.{md,mdx}", "docs/rules.md", true},
		{"docs/*.{md,mdx}", "docs/rules.mdx", true},
		{"docs/*.{md,mdx}", "docs/rules.txt", false},
		{"docs/*.{md,mdx}", "docs/a/rules.md", false},
		{"*.{lock,sum}", "go.sum", true},
		{"*.{lock,sum}", "a/b/yarn.lock", true},
		{"*.{lock,sum}", "main.go", false},
		{"{src,lib}/**/*.go", "src/a/b.go", true},
		{"{src,lib}/**/*.go", "lib/x.go", true},
		{"{src,lib}/**/*.go", "pkg/x.go", false},
		{"{a,{b,c}}/x.go", "a/x.go", true},
		{"{a,{b,c}}/x.go", "c/x.go", true},
		{"{a,{b,c}}/x.go", "d/x.go", false},
		{"{x}.md", "{x}.md", true}, // no comma: no choice to make
		{"{x}.md", "x.md", false},
		{"{a,b.md", "{a,b.md", true}, // never closed
		{"{a,b.md", "a", false},
	} {
		if got := matchAny(compileGlobs([]string{c.pat}), c.path); got != c.want {
			t.Errorf("%q matches %q = %v, want %v", c.pat, c.path, got, c.want)
		}
	}
}

// A brace pattern in a config reaches the files it names, each alternative.
func TestBraceGlobInAConfigSelectsEveryAlternative(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": "knowledge_base:\n  code_guidelines:\n    filePatterns:\n      - \"docs/rules.{md,mdx}\"\n",
		"docs/rules.md":    "Plain rules.",
		"docs/rules.mdx":   "Rich rules.",
		"docs/rules.txt":   "Text rules.",
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	sys := e.lm.systems["code_review"][0]
	for _, want := range []string{"## File: docs/rules.md", "Plain rules.", "## File: docs/rules.mdx", "Rich rules."} {
		if !strings.Contains(sys, want) {
			t.Errorf("review system prompt lacks %q", want)
		}
	}
	if strings.Contains(sys, "Text rules.") {
		t.Errorf("a file the brace pattern doesn't name was sent")
	}
}

// Documents a config scopes to files a PR doesn't change are neither read nor
// counted against the cap on how many files are: with more of them than the
// cap, one that does apply must still get through.
func TestScopedGuidelinesDontCrowdOutOnesThatApply(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	var config strings.Builder
	config.WriteString("knowledge_base:\n  code_guidelines:\n    filePatterns:\n")
	e.gh.extraDocs = map[string]string{"docs/CONTRIBUTING.md": "Contribute like this."}
	// They sort before docs/CONTRIBUTING.md, so they are the first files the cap keeps.
	for i := 0; i < maxDocFiles+5; i++ {
		name := fmt.Sprintf("docs/B%02d.md", i)
		e.gh.extraDocs[name] = "Rule for the web app: " + name
		fmt.Fprintf(&config, "      - files: %s\n        applyTo: \"web/**\"\n", name)
	}
	e.gh.extraDocs[".coderabbit.yaml"] = config.String()
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	sys := e.lm.systems["code_review"][0]
	for _, want := range []string{"## File: docs/CONTRIBUTING.md", "Contribute like this.", "## File: CLAUDE.md"} {
		if !strings.Contains(sys, want) {
			t.Errorf("review system prompt lacks %q", want)
		}
	}
	if strings.Contains(sys, "Rule for the web app") {
		t.Errorf("a doc scoped to web/** reached a review of main.go")
	}
	// The config, CLAUDE.md, CONTRIBUTING.md and docs/CONTRIBUTING.md: nothing else was fetched.
	if n := len(e.gh.docRefs); n != 4 {
		t.Errorf("%d files read, want 4: unrelated scoped docs should not be fetched", n)
	}
}

// What is known of a repository's guideline files is shared by every PR
// against a base; which of them apply is decided for each.
func TestGuidelineDocsAreChosenPerChange(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": "knowledge_base:\n  code_guidelines:\n    filePatterns:\n" +
			"      - {files: docs/web.md, applyTo: \"web/**\"}\n      - {files: docs/api.md, applyTo: \"api/**\"}\n",
		"docs/web.md": "web rules",
		"docs/api.md": "api rules",
	}
	app, err := e.b.getApp(e.ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	cl := app.Installation(10)
	names := func(changed ...string) string {
		var out []string
		for _, d := range e.b.projectDocs(e.ctx, e.cfg, cl, "acme/web", 7, "bbb222", changed) {
			out = append(out, d.Path)
		}
		return strings.Join(out, ",")
	}
	if got := names("web/page.ts"); got != "CLAUDE.md,CONTRIBUTING.md,docs/web.md" {
		t.Errorf("a web change got %s", got)
	}
	if got := names("api/main.go"); got != "CLAUDE.md,CONTRIBUTING.md,docs/api.md" {
		t.Errorf("an api change got %s", got)
	}
	if got := names("web/page.ts", "api/main.go", "pkg/x.go"); got != "CLAUDE.md,CONTRIBUTING.md,docs/api.md,docs/web.md,pkg/CLAUDE.md" {
		t.Errorf("a change to all of them got %s", got)
	}
	// One listing of the repository, and each file read once, however many PRs asked.
	if e.gh.treeCalls != 1 {
		t.Errorf("repository listed %d times, want once", e.gh.treeCalls)
	}
	if n := len(e.gh.docRefs); n != 6 { // the config and five docs
		t.Errorf("%d files read, want each of 6 once", n)
	}
}

// A config past the size read is read up to its last whole line: its rules
// at the top still count, rather than the whole config being thrown out.
func TestLongCodeRabbitConfigIsReadToItsLastLine(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	head := "knowledge_base:\n  code_guidelines:\n    filePatterns:\n      - docs/rules.md\n"
	line := func(i int) string { return fmt.Sprintf("x%05d: \"padding padding padding padding\"\n", i) }
	// The cut must fall inside a quoted string, which no YAML parser accepts:
	// between 15 and 30 bytes into a line, whether one byte more is read or not.
	cut := func() int { return (maxConfigBytes - len(head)) % len(line(0)) }
	for cut() < 15 || cut() > 30 {
		head += "\n"
	}
	var config strings.Builder
	config.WriteString(head)
	for i := 0; config.Len() < 2*maxConfigBytes; i++ { // distinct keys: a repeated one is an error of its own
		config.WriteString(line(i))
	}
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": config.String(),
		"docs/rules.md":    "A rule from a long config.",
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if sys := e.lm.systems["code_review"][0]; !strings.Contains(sys, "A rule from a long config.") {
		t.Errorf("the rules at the top of a long config were not read")
	}
}

// Clearing the guideline list is how an operator turns guidelines off, and
// that includes the ones a config names.
func TestClearedGuidelineListTurnsOffTheConfigsGuidelinesToo(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), func(cfg *settings.Settings) { noApproval(cfg); cfg.Review.GuidelineFiles = []string{} })
	e.gh.extraDocs = map[string]string{
		".coderabbit.yaml": "knowledge_base:\n  code_guidelines:\n    filePatterns: [{files: docs/rules.md}]\n",
		"docs/rules.md":    "Never sent.",
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if sys := e.lm.systems["code_review"][0]; strings.Contains(sys, "# Project guidelines") || strings.Contains(sys, "Never sent.") {
		t.Errorf("guidelines reached the model with the list cleared:\n%s", sys)
	}
	if len(e.gh.docRefs) != 0 {
		t.Errorf("guideline files read with the list cleared: %v", e.gh.docRefs)
	}
}

// The map of what each part changed has the room a part's diff has in the
// request, and no more: on a small context it must not outgrow it.
func TestIntegrationMapIsBoundedByItsRoom(t *testing.T) {
	bt := batch{spans: map[string][]span{}}
	for i := 0; i < 400; i++ {
		name := fmt.Sprintf("pkg/file%03d.go", i)
		bt.paths = append(bt.paths, name)
		bt.spans[name] = []span{{1, 50}}
	}
	p := plan{batches: []batch{bt, bt}}
	roomy := integrationPrompt("PR\n", p, nil, nil, nil, 1000, 100_000)
	tight := integrationPrompt("PR\n", p, nil, nil, nil, 1000, 600)
	if n := strings.Count(roomy, "pkg/file"); n != 800 {
		t.Errorf("a roomy map names %d files, want all 800", n)
	}
	if n := strings.Count(tight, "pkg/file"); n == 0 || n > 40 {
		t.Errorf("a map with room for 600 characters names %d files", n)
	}
	if !strings.Contains(tight, "Respond with the JSON object only") {
		t.Errorf("the instructions after a cut map are gone")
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
	left := batch{text: big.text, paths: []string{"a.go"}}
	for _, c := range []struct {
		name  string
		bt    batch
		scope *reviewScope
		want  int
	}{
		{"a small part", small, nil, 1},
		{"a large part", big, nil, 2},
		{"a large part of a re-review", big, rescope, 1},
		{"a large part a partial review did not reach", left, &reviewScope{missed: map[string]bool{"a.go": true}}, 2},
		{"a small part a partial review did not reach", batch{text: "x", paths: left.paths}, &reviewScope{missed: map[string]bool{"a.go": true}}, 1},
	} {
		if got := minPasses(c.bt, c.scope); got != c.want {
			t.Errorf("%s: %d passes, want %d", c.name, got, c.want)
		}
	}
}

// linesFor is how many lines of addedPatch make a diff of about chars.
func linesFor(chars int) int { return chars*1000/len(addedPatch(1000)) + 1 }

// A part of several hundred lines that comes back clean is looked at again,
// and told that nothing found is the doubtful answer. A smaller one isn't.
func TestCleanLargePartGetsASecondLook(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), noApproval)
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if n := len(e.lm.prompts["code_review"]); n != 1 {
		t.Fatalf("a small clean diff took %d requests, want 1", n)
	}

	e = newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("big.go", linesFor(secondLookChars+5_000))}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 3 {
		t.Fatalf("a large clean diff took %d requests, want 3 (two looks, then the code relying on it)", len(prompts))
	}
	if !strings.Contains(prompts[2], blastMarker) {
		t.Errorf("the last request isn't the pass over the code relying on the change:\n%.600s", prompts[2])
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

// An ordinary pull request, bigger than a few lines but short of the deep
// look, is reviewed once when the model finds nothing, and when it does find
// something the next pass is the plain "look again", not the long checklist
// that sends the model through every changed function with its tools: each
// pass of that costs minutes on a model that reasons.
func TestOrdinaryPullRequestIsNotReviewedDeeply(t *testing.T) {
	// Twice what used to be enough for a second look (12,000 characters).
	mid := linesFor(24_000)

	e := newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("mid.go", mid)}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	if n := len(e.lm.prompts["code_review"]); n != 1 {
		t.Fatalf("a clean diff of %d lines took %d requests, want 1", mid, n)
	}

	e = newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("mid.go", mid)}
	e.lm.reviews = []string{reviewOf(divFinding), reviewOf()}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 2 {
		t.Fatalf("a diff of %d lines with one finding took %d requests, want 2", mid, len(prompts))
	}
	if !strings.Contains(prompts[1], "This is pass 2") || !strings.Contains(prompts[1], "error handling, edge cases") {
		t.Errorf("the repeat pass is not the plain look again:\n%s", prompts[1])
	}
	for _, deep := range []string{"If a later step fails after an earlier one succeeded", "Go through the changed functions one by one"} {
		if strings.Contains(prompts[1], deep) {
			t.Errorf("an ordinary diff's repeat pass carries the deep checklist (%q)", deep)
		}
	}

	// A large one's repeat pass does carry it, after a first pass that found something.
	e = newReviewEnv(t, reviewOf(), noApproval)
	e.gh.extraFiles = []any{addedFile("big.go", linesFor(secondLookChars+5_000))}
	e.lm.reviews = []string{reviewOf(divFinding), reviewOf(), reviewOf()}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)
	prompts = e.lm.prompts["code_review"]
	if len(prompts) < 2 || !strings.Contains(prompts[1], "If a later step fails after an earlier one succeeded") {
		t.Errorf("a large diff's repeat pass lacks the deep checklist (%d requests)", len(prompts))
	}
}

// A repeat pass can begin with nothing to list for its part: what the pass
// before found was in another part's file, or was held from an earlier review.
// The prompt must not say issues are listed below then, in either mode.
func TestRepeatPassWithNothingListedSaysSo(t *testing.T) {
	ordinary := batch{text: strings.Repeat("x", secondLookChars-1)}
	large := batch{text: strings.Repeat("x", secondLookChars)}
	listed := []string{"main.go:11 [P2] Division by zero panics"}
	const promise = "found the issues listed below"
	for _, c := range []struct {
		name  string
		bt    batch
		found []string
		want  string
		not   string
	}{
		{"an ordinary part with findings listed", ordinary, listed, promise, "found nothing"},
		{"an ordinary part with none listed", ordinary, nil, "found nothing in this part's files", promise},
		{"a large part with findings listed", large, listed, promise, "found nothing"},
		{"a large part with none listed", large, nil, "found nothing", promise},
	} {
		got := batchPrompt("PR\n", 0, 2, c.bt, nil, c.found, 2, 1000, nil)
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: the prompt lacks %q", c.name, c.want)
		}
		if strings.Contains(got, c.not) {
			t.Errorf("%s: the prompt says %q", c.name, c.not)
		}
	}
}

// The empty list above is not only reachable by calling the prompt: a model
// reviewing one part can report a defect in another part's file, which counts
// as new and sends the part through another pass with nothing of its own to
// list. Here a small part is followed by a file too big to share it.
func TestRepeatPassAfterAFindingInAnotherPart(t *testing.T) {
	e := newReviewEnv(t, reviewOf(), bigContext)
	e.gh.extraFiles = []any{addedFile("small.go", 100), addedFile("big.go", 1100)}
	elsewhere := `{"path":"big.go","line":5,"severity":"P2","title":"Replay accepts what small.go refuses","body":"x"}`
	e.lm.reviews = []string{reviewOf(elsewhere), reviewOf(), reviewOf(), reviewOf(), reviewOf()}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	prompts := e.lm.prompts["code_review"]
	if len(prompts) < 2 || !strings.Contains(prompts[0], "This is part 1 of 2") {
		t.Fatalf("want a first request for part 1 of 2, got %d requests", len(prompts))
	}
	second := prompts[1]
	if !strings.Contains(second, "This is part 1 of 2") || !strings.Contains(second, "This is pass 2") {
		t.Fatalf("the second request is not part 1's second pass:\n%.600s", second)
	}
	if !strings.Contains(second, "found nothing in this part's files") || strings.Contains(second, "found the issues listed below") {
		t.Errorf("part 1's second pass was told what it found, with nothing of its own to list:\n%.1200s", second)
	}
	// The finding is not lost: it is posted, and part 2's reviewer is told of it.
	if len(e.gh.reviews) != 1 || len(e.gh.reviews[0].Comments) != 1 || e.gh.reviews[0].Comments[0].Path != "big.go" {
		t.Errorf("reviews posted = %+v, want one comment on big.go", e.gh.reviews)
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
		reviewOf(), reviewOf(), // part 1, part 2
		reviewOf(), reviewOf(), // their second looks
		reviewOf(crossPart), // across the parts
		reviewOf(),          // the code relying on the change
	}
	e.b.pollOnce(e.ctx)
	drain(e.ctx, e.b)

	prompts := e.lm.prompts["code_review"]
	if len(prompts) != 6 {
		t.Fatalf("model asked %d times, want 6 (two parts twice, across them, then the code relying on them)", len(prompts))
	}
	if !strings.Contains(prompts[5], blastMarker) {
		t.Errorf("the last request isn't the pass over the code relying on the change:\n%.600s", prompts[5])
	}
	for i, want := range []string{"This is part 1 of 2", "This is part 2 of 2", "This is pass 2", "This is pass 2"} {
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
		if strings.Contains(p, blastMarker) {
			t.Errorf("a review without tools ran the pass over the code relying on the change")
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
	if e.lm.toolOffers != 6 {
		t.Fatalf("model asked %d times, want 6 (the fifth, across the parts, failing, then the code relying on them)", e.lm.toolOffers)
	}
	if len(e.gh.reviews) != 1 || !slices.ContainsFunc(e.gh.reviews[0].Comments, func(c github.DraftComment) bool { return c.Path == "big2.go" && c.Line == 9 }) {
		t.Errorf("the finding from a part is missing from the review after the cross-part pass failed: %+v", e.gh.reviews)
	}
}
