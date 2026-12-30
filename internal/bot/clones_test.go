package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/llm"
)

// srcRepo is a repository to fetch from in tests, with a base commit and a
// head commit on top of it.
type srcRepo struct {
	url        string // file:// URL
	base, head string
}

// gitIn runs git in dir for a test, with no user or system configuration.
func gitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// The caller's GIT_* settings (GIT_DIR, GIT_INDEX_FILE...) would point the
	// fixture's commands elsewhere: they're left out, as for the bot's own.
	var base []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
			base = append(base, e)
		}
	}
	cmd.Env = append(base, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newSrcRepo makes a repository whose base commit has files and whose head
// commit changes main.go; extra adds more files to the head. The head is
// committed at headDate (zero: now).
func newSrcRepo(t *testing.T, extra map[string]string, headDate time.Time) srcRepo {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("no git program")
	}
	if !gitVersionOK(git) {
		t.Skip("git is older than the bot's clones need")
	}
	dir := t.TempDir()
	gitIn(t, dir, nil, "init", "--quiet", "--initial-branch=main", ".")
	write := func(name, content string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main\n\nfunc main() {}\n")
	write("pkg/util.go", "package pkg\n\nfunc Owner(id int) int { return id }\n")
	gitIn(t, dir, nil, "add", "-A")
	gitIn(t, dir, nil, "commit", "--quiet", "-m", "base")
	base := gitIn(t, dir, nil, "rev-parse", "HEAD")
	write("main.go", "package main\n\nfunc main() { println(1) }\n")
	for name, content := range extra {
		write(name, content)
	}
	gitIn(t, dir, nil, "add", "-A")
	var env []string
	if !headDate.IsZero() {
		d := headDate.Format(time.RFC3339)
		env = []string{"GIT_AUTHOR_DATE=" + d, "GIT_COMMITTER_DATE=" + d}
	}
	gitIn(t, dir, env, "commit", "--quiet", "-m", "head")
	head := gitIn(t, dir, nil, "rev-parse", "HEAD")
	return srcRepo{url: "file://" + filepath.ToSlash(dir), base: base, head: head}
}

// testClones is a clone manager fetching from src, its clock at *now.
func testClones(t *testing.T, src srcRepo, now *time.Time) *cloneManager {
	t.Helper()
	m := newCloneManager(t.TempDir())
	if !m.on() {
		t.Skip("no git program")
	}
	m.config = [][2]string{{"protocol.file.allow", "always"}}
	m.remote = func(context.Context, *github.Client, string) (string, string, error) { return src.url, "", nil }
	if now != nil {
		m.now = func() time.Time { return *now }
	}
	return m
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestCloneReadsTheReviewsCommits(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, map[string]string{"big.txt": strings.Repeat("x", 5000)}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !lr.has(src.head) || !lr.has(src.base) || lr.has("0000000000000000000000000000000000000000") {
		t.Errorf("has: head %v, base %v", lr.has(src.head), lr.has(src.base))
	}
	files, cut, err := lr.tree(ctx, src.head)
	if err != nil || cut {
		t.Fatal(cut, err)
	}
	var names []string
	for _, f := range files {
		names = append(names, fmt.Sprintf("%s:%d", f.Path, f.Size))
	}
	if got := strings.Join(names, ","); got != "big.txt:5000,main.go:41,pkg/util.go:50" {
		t.Errorf("tree = %s", got)
	}
	if c, err := lr.read(ctx, src.head, "main.go"); err != nil || !strings.Contains(c, "println") {
		t.Errorf("head main.go = %q, %v", c, err)
	}
	if c, err := lr.read(ctx, src.base, "main.go"); err != nil || strings.Contains(c, "println") {
		t.Errorf("base main.go = %q, %v", c, err)
	}
	for _, p := range []string{"nope.go", "missing file.go", "pkg", "../main.go", "pkg/../main.go", "a\nb"} {
		if _, err := lr.read(ctx, src.head, p); !errors.Is(err, errNoFile) {
			t.Errorf("read(%q) = %v, want errNoFile", p, err)
		}
	}
	got := map[string]string{}
	err = lr.readEach(ctx, src.head, []string{"main.go", "big.txt", "nope", "pkg/util.go"}, 1000, func(i int, c string, err error) {
		got[[]string{"main.go", "big.txt", "nope", "pkg/util.go"}[i]] = fmt.Sprintf("%d %v", len(c), err)
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"main.go": "41 <nil>", "big.txt": "0 file too large", "nope": "0 no such file at this version", "pkg/util.go": "50 <nil>"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("readEach %s = %q, want %q", k, got[k], v)
		}
	}
}

// Each pull request's clone has a directory of its own, kept for its later
// reviews; once removed, the next review makes a new one.
func TestCloneDirectoriesAreUniqueAndReused(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	dirOf := func(repo string, n int) string {
		lr, release, err := m.acquire(ctx, nil, repo, n, src.head, src.base)
		if err != nil {
			t.Fatal(err)
		}
		release()
		return lr.dir
	}
	a, b, c := dirOf("acme/web", 7), dirOf("acme/web", 8), dirOf("acme/api", 7)
	if a == b || a == c || b == c {
		t.Fatalf("clones share a directory: %s %s %s", a, b, c)
	}
	for _, d := range []string{a, b, c} {
		if filepath.Dir(d) != m.root || !exists(d) {
			t.Errorf("clone %s isn't a directory of %s", d, m.root)
		}
	}
	if again := dirOf("acme/web", 7); again != a {
		t.Errorf("a later review of the same PR fetched into %s, not its clone %s", again, a)
	}
	m.drop("acme/web", 7)
	if exists(a) {
		t.Errorf("a closed PR's clone %s is still there", a)
	}
	if fresh := dirOf("acme/web", 7); fresh == a || !exists(fresh) {
		t.Errorf("after its removal, a review got %s (the old one was %s)", fresh, a)
	}
	if !exists(b) || !exists(c) {
		t.Error("dropping one PR's clone removed another's")
	}
}

// A clone in use stays until its review ends.
func TestCloneRemovalWaitsForTheReview(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	m.drop("acme/web", 7)
	if !exists(lr.dir) {
		t.Fatal("the clone was removed under a running review")
	}
	if _, err := lr.read(ctx, src.head, "main.go"); err != nil {
		t.Errorf("the review can't read its clone: %v", err)
	}
	release()
	release() // twice is harmless
	if exists(lr.dir) {
		t.Error("the dropped clone outlived its review")
	}
}

// A clone goes once its branch has had no new commit for 24 hours: a push
// starts the time again.
func TestCloneExpiresADayAfterTheLastCommit(t *testing.T) {
	ctx := context.Background()
	start := time.Now().Truncate(time.Second)
	now := start
	src := newSrcRepo(t, nil, start)
	m := testClones(t, src, &now)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	release()
	now = start.Add(23 * time.Hour)
	m.sweep()
	if !exists(lr.dir) {
		t.Fatal("the clone went before 24 hours without a commit")
	}
	m.touch("acme/web", 7) // a push at 23 hours
	now = start.Add(46 * time.Hour)
	m.sweep()
	if !exists(lr.dir) {
		t.Fatal("the clone went 23 hours after a push")
	}
	now = start.Add(47 * time.Hour)
	m.sweep()
	if exists(lr.dir) {
		t.Error("the clone is still there 24 hours after the last push")
	}
}

// A branch whose last commit is already a day old gets a clone for its
// review, gone when the review ends.
func TestCloneOfAnIdleBranchGoesAfterItsReview(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, nil, time.Now().Add(-30*time.Hour))
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	m.sweep()
	if !exists(lr.dir) {
		t.Fatal("the clone was removed under its review")
	}
	release()
	if exists(lr.dir) {
		t.Error("a clone of a branch idle for 30 hours outlived its review")
	}
}

func TestClonesLeftByAnEarlierRunAreRemoved(t *testing.T) {
	dataDir := t.TempDir()
	left := filepath.Join(dataDir, "clones", "acme_web-7-123")
	if err := os.MkdirAll(filepath.Join(left, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	newCloneManager(dataDir)
	if exists(left) {
		t.Error("a clone left by an earlier run is still there")
	}
}

func TestCloneRefusesWhatIsNotACommitID(t *testing.T) {
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	for _, bad := range []string{"main", "--upload-pack=x", src.head[:12]} {
		if _, _, err := m.acquire(context.Background(), nil, "acme/web", 7, bad, src.base); err == nil {
			t.Errorf("acquire(%q) worked", bad)
		}
	}
	if entries, _ := os.ReadDir(m.root); len(entries) != 0 {
		t.Errorf("refused acquires left %d directories", len(entries))
	}
}

// With no git remote for the host (a plain-HTTP GitHub, as in the other
// tests), clones are off and nothing is made.
func TestClonesOffWithoutAnHTTPSHost(t *testing.T) {
	m := newCloneManager(t.TempDir())
	if !m.on() {
		t.Skip("no git program")
	}
	app, err := github.NewApp(1, testKey(t), "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.Repeat("a", 40)
	if _, _, err := m.acquire(context.Background(), app.Installation(1), "acme/web", 7, head, ""); !errors.Is(err, errClonesOff) {
		t.Errorf("acquire = %v, want errClonesOff", err)
	}
	if exists(m.root) {
		t.Error("a clone directory was made")
	}
}

func TestGitEnvironmentKeepsTheTokenOffTheCommandLine(t *testing.T) {
	m := &cloneManager{git: "git"}
	env := strings.Join(m.env([][2]string{{"http.https://h/r.git.extraHeader", "Authorization: Basic c2VjcmV0"}}), "\n")
	for _, want := range []string{"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "=http.https://h/r.git.extraHeader", "=Authorization: Basic c2VjcmV0", "=protocol.allow\n", "=http.followRedirects\n"} {
		if !strings.Contains(env+"\n", want) {
			t.Errorf("environment lacks %q", want)
		}
	}
	if got := redactAuth("fatal: Authorization: Basic c2VjcmV0 refused; https://x-access-token:tok@h/r"); strings.Contains(got, "c2VjcmV0") || strings.Contains(got, "tok@") {
		t.Errorf("redactAuth kept the token: %s", got)
	}
}

// With a clone, a search covers every file of the repository and reads
// nothing through the API (the tools have no client to read it with).
func TestToolsSearchTheWholeCloneWithoutTheAPI(t *testing.T) {
	ctx := context.Background()
	extra := map[string]string{}
	for i := range 400 {
		extra[fmt.Sprintf("gen/f%03d.go", i)] = "package gen\n"
	}
	extra["zz/last.go"] = "package zz\n\nvar x = pkg.Owner(1)\n"
	src := newSrcRepo(t, extra, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
		cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}, maxFetches: 0}}
	call := func(name, args string) string {
		return rt.run(ctx, llm.ToolCall{Name: name, Arguments: args}, 20000)
	}
	out := call("search_code", `{"pattern":"Owner\\("}`)
	if !strings.Contains(out, "zz/last.go:3:") || !strings.Contains(out, "pkg/util.go:3:") || strings.Contains(out, "Searched the first") {
		t.Errorf("search over the clone:\n%s", out)
	}
	if out := call("read_file", `{"path":"zz/last.go"}`); !strings.Contains(out, "pkg.Owner(1)") {
		t.Errorf("read_file: %s", out)
	}
	if out := call("read_file", `{"path":"main.go","version":"base"}`); strings.Contains(out, "println") || !strings.Contains(out, "func main()") {
		t.Errorf("read_file at base: %s", out)
	}
	if out := call("read_file", `{"path":"nope.go"}`); !strings.Contains(out, "does not exist") {
		t.Errorf("read_file of a missing file: %s", out)
	}
	if out := call("list_files", `{"dir":"zz"}`); strings.TrimSpace(out) != "zz/last.go" {
		t.Errorf("list_files: %s", out)
	}
	if rt.cache.fetches != 0 {
		t.Errorf("%d reads went to the API", rt.cache.fetches)
	}
}

func TestGitVersionCheck(t *testing.T) {
	for out, want := range map[string]bool{
		"git version 2.56.1\n":               true,
		"git version 2.32.0":                 true,
		"git version 2.31.8":                 false,
		"git version 3.0":                    true,
		"git version 1.9.5":                  false,
		"git version 2.39.5 (Apple Git-154)": true,
		"git version 2.45.1.windows.1":       true,
		"something else":                     false,
	} {
		if got := versionAtLeast(out, minGitVersion); got != want {
			t.Errorf("versionAtLeast(%q) = %v, want %v", out, got, want)
		}
	}
}

// A search keeps at most maxSearchHits lines across all the files it reads
// from a clone, and still counts every match.
func TestLocalSearchKeepsOnlyTheHitsItShows(t *testing.T) {
	ctx := context.Background()
	extra := map[string]string{}
	for i := range 50 {
		extra[fmt.Sprintf("hits/f%02d.go", i)] = strings.Repeat("hit\n", 10)
	}
	src := newSrcRepo(t, extra, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
		cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}}}
	out := rt.search(ctx, src.head, "^hit$", "hits/**")
	if n := strings.Count(out, ": hit\n"); n != maxSearchHits {
		t.Errorf("search showed %d hits, want %d", n, maxSearchHits)
	}
	if !strings.Contains(out, "...and 420 more matches") || !strings.Contains(out, "hits/f00.go:1:") {
		t.Errorf("search output:\n%s", out)
	}
}

// A file over the read limit is refused before it's read into memory.
func TestCloneReadIsBounded(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, map[string]string{"big.txt": strings.Repeat("x", 3000)}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var got error
	if err := lr.readEach(ctx, src.head, []string{"big.txt"}, 2000, func(_ int, _ string, err error) { got = err }); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(got, errTooLarge) {
		t.Errorf("reading past the limit = %v, want errTooLarge", got)
	}
	rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
		cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}}}
	if size, ok := rt.knownSize(ctx, src.head, "big.txt"); !ok || size != 3000 {
		t.Errorf("knownSize = %d, %v", size, ok)
	}
}

// A clone whose removal failed is retried at the next sweep, and isn't
// offered to a review again.
func TestFailedRemovalIsRetried(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	release()
	// Removal fails while the folder holding the clone can't be written.
	if err := os.Chmod(m.root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(m.root, 0o700) })
	m.drop("acme/web", 7)
	if !exists(lr.dir) {
		t.Skip("the clone could be removed from a read-only folder (running as root?)")
	}
	m.mu.Lock()
	queued := m.undeleted[lr.dir]
	m.mu.Unlock()
	if !queued {
		t.Fatal("the failed removal wasn't kept for a retry")
	}
	if err := os.Chmod(m.root, 0o700); err != nil {
		t.Fatal(err)
	}
	fresh, release2, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	release2()
	if fresh.dir == lr.dir {
		t.Error("a review was given the clone waiting for removal")
	}
	m.sweep()
	if exists(lr.dir) {
		t.Error("the sweep didn't retry the removal")
	}
}

// read_file on a file too large to hold whole streams the lines asked for,
// and counts its lines as for any other file.
func TestReadFileStreamsALargeFilesLines(t *testing.T) {
	ctx := context.Background()
	var big strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&big, "line %d of the big file\r\n", i)
	}
	src := newSrcRepo(t, map[string]string{"big.txt": big.String(), "blob.bin": strings.Repeat("a\x00b\n", 1000)}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	old := maxLocalRead
	maxLocalRead = 1000
	t.Cleanup(func() { maxLocalRead = old })
	rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
		cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}}}
	out := rt.readFile(ctx, src.head, "big.txt", 250, 252, 20000)
	want := "big.txt (500 lines)\n  250 | line 250 of the big file\n  251 | line 251 of the big file\n  252 | line 252 of the big file\n"
	if out != want {
		t.Errorf("range of a large file:\n%q\nwant\n%q", out, want)
	}
	// Past what fits, it stops and says where to go on.
	out = rt.readFile(ctx, src.head, "big.txt", 1, 0, 600)
	if !strings.Contains(out, "    1 | line 1 of the big file") || !strings.Contains(out, "of 500 to fit: ask for start_line") {
		t.Errorf("a large file read from the start:\n%s", out)
	}
	if out := rt.readFile(ctx, src.head, "big.txt", 600, 0, 20000); out != "big.txt has 500 lines." {
		t.Errorf("a range past the end: %q", out)
	}
	if out := rt.readFile(ctx, src.head, "blob.bin", 1, 0, 20000); out != "blob.bin is a binary file." {
		t.Errorf("a large binary file: %q", out)
	}
}

// What an earlier run left and couldn't be removed at start, even when the
// folder couldn't be listed then, is removed by a later sweep, with clones
// off too; this run's own clones are left alone.
func TestLeftoversAreRetriedWithClonesOff(t *testing.T) {
	dataDir := t.TempDir()
	m := newCloneManager(dataDir)
	m.git = "" // clones off: the sweeps still run
	root := m.root
	// A folder that can't be listed keeps the look for leftovers pending.
	if err := os.WriteFile(root, []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.rescan = true
	m.sweep()
	if !m.rescan {
		t.Fatal("a folder that couldn't be listed was taken as looked at")
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(root, "acme_web-7-123")
	mine := filepath.Join(root, "acme_web-8-456")
	for _, d := range []string{filepath.Join(left, "objects"), mine} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m.mine[mine] = true
	m.sweep()
	if exists(left) {
		t.Error("the sweep didn't remove what the earlier run left")
	}
	if !exists(mine) {
		t.Error("the sweep removed this run's own clone")
	}
	if m.rescan || len(m.undeleted) != 0 {
		t.Errorf("after the sweep: rescan %v, queued %v", m.rescan, m.undeleted)
	}
}

// What an earlier run left counts in the room the clones take until it's gone.
func TestLeftoversTakeUpRoom(t *testing.T) {
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	left := filepath.Join(m.root, "acme_web-7-123")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "pack"), make([]byte, 100<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	old := maxClonesBytes
	maxClonesBytes = 96 << 10
	t.Cleanup(func() { maxClonesBytes = old })
	m.rescan = true
	m.findLeftovers() // as when it couldn't be removed at start
	if _, _, err := m.acquire(context.Background(), nil, "acme/web", 8, src.head, src.base); !errors.Is(err, errClonesFull) {
		t.Fatalf("a clone beside what was left: %v, want no room", err)
	}
	m.sweep()
	if _, release, err := m.acquire(context.Background(), nil, "acme/web", 8, src.head, src.base); err != nil {
		t.Errorf("once it's gone: %v", err)
	} else {
		release()
	}
}

// A clone that couldn't be removed counts from then on, not from the next sweep.
func TestFailedRemovalTakesUpRoomAtOnce(t *testing.T) {
	src := newSrcRepo(t, nil, time.Time{})
	m := testClones(t, src, nil)
	dir := filepath.Join(m.root, "acme_web-7-123")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack"), make([]byte, 100<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	old := maxClonesBytes
	maxClonesBytes = 96 << 10
	removeTree = func(string) error { return errors.New("in use") }
	t.Cleanup(func() { maxClonesBytes, removeTree = old, removeTreeNow })
	m.remove(&prClone{repo: "acme/web", number: 7}, dir, "")
	if _, _, err := m.acquire(context.Background(), nil, "acme/web", 8, src.head, src.base); !errors.Is(err, errClonesFull) {
		t.Errorf("a clone beside it: %v, want no room", err)
	}
}

// A scan for leftovers running while reviews make their clones never takes a
// new clone for one: none is queued for removal or removed under a review.
func TestLeftoverScanSparesClonesBeingMade(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, map[string]string{"a.go": "package a\n"}, time.Time{})
	m := testClones(t, src, nil)
	var removedMu sync.Mutex
	removed := map[string]bool{}
	removeTree = func(dir string) error {
		removedMu.Lock()
		removed[dir] = true
		removedMu.Unlock()
		return removeTreeNow(dir)
	}
	t.Cleanup(func() { removeTree = removeTreeNow })
	const reviews = 24
	stop := make(chan struct{})
	scans := make(chan struct{})
	go func() {
		defer close(scans)
		for {
			select {
			case <-stop:
				return
			default:
			}
			m.mu.Lock()
			m.rescan = true
			m.mu.Unlock()
			m.sweep()
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan string, reviews)
	for n := 1; n <= reviews; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			lr, release, err := m.acquire(ctx, nil, "acme/web", n, src.head, src.base)
			if err != nil {
				errs <- fmt.Sprintf("PR %d: %v", n, err)
				return
			}
			defer release()
			time.Sleep(5 * time.Millisecond) // let a few scans pass
			m.mu.Lock()
			queued := m.undeleted[lr.dir]
			m.mu.Unlock()
			removedMu.Lock()
			gone := removed[lr.dir]
			removedMu.Unlock()
			if queued || gone || !exists(lr.dir) {
				errs <- fmt.Sprintf("PR %d: its clone was taken as a leftover (queued %v, removed %v)", n, queued, gone)
			}
			if _, err := lr.read(ctx, src.head, "a.go"); err != nil {
				errs <- fmt.Sprintf("PR %d: read: %v", n, err)
			}
		}(n)
	}
	wg.Wait()
	close(stop)
	<-scans
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

// A path with a newline in it, which git allows, is read on its own rather
// than through the batch, which takes one request a line: it's neither taken
// as missing nor read as another file.
func TestCloneReadsAPathWithANewline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names can't hold a newline")
	}
	ctx := context.Background()
	odd := "odd\nname.go"
	src := newSrcRepo(t, map[string]string{odd: "package odd\n", "odd": "not this one\n"}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	got := map[int]string{}
	errs := map[int]error{}
	if err := lr.readEach(ctx, src.head, []string{"main.go", odd, "missing\nfile.go", "odd"}, maxLocalRead, func(i int, c string, err error) {
		got[i], errs[i] = c, err
	}); err != nil {
		t.Fatal(err)
	}
	if errs[1] != nil || got[1] != "package odd\n" {
		t.Errorf("the newline path: %q, %v", got[1], errs[1])
	}
	if !errors.Is(errs[2], errNoFile) {
		t.Errorf("a missing newline path: %v, want errNoFile", errs[2])
	}
	if errs[0] != nil || !strings.HasPrefix(got[0], "package main") || errs[3] != nil || got[3] != "not this one\n" {
		t.Errorf("the batch around it: %q %v, %q %v", got[0], errs[0], got[3], errs[3])
	}
	if kept, total, _, err := lr.readRange(ctx, src.head, odd, 1, 0, 1000); err != nil || total != 1 || len(kept) != 1 || kept[0] != "package odd" {
		t.Errorf("a range of the newline path: %q of %d, %v", kept, total, err)
	}
}

// A file too large to read whole shows the same lines as one read whole:
// "\r\n" ends a line, and a bare "\r" at the end stays part of the last, shown
// as an escape.
func TestLargeFileLinesMatchAWholeRead(t *testing.T) {
	ctx := context.Background()
	text := "one\r\ntwo\r\nmid\rline\nlast\r"
	src := newSrcRepo(t, map[string]string{"crlf.txt": text}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	read := func() string {
		rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
			cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}}}
		return rt.readFile(ctx, src.head, "crlf.txt", 1, 0, 20000)
	}
	whole := read()
	old := maxLocalRead
	maxLocalRead = 4
	t.Cleanup(func() { maxLocalRead = old })
	if streamed := read(); streamed != whole {
		t.Errorf("streamed:\n%q\nread whole:\n%q", streamed, whole)
	}
	if !strings.Contains(whole, "    4 | last\\r\n") {
		t.Errorf("the bare \\r at the end was lost: %q", whole)
	}
}

// A clone's listing is cut at what the tools can use, by files or by the
// length of their paths, and says so; the tools then treat it as incomplete.
func TestCloneListingIsBounded(t *testing.T) {
	ctx := context.Background()
	extra := map[string]string{}
	for i := 0; i < 30; i++ {
		extra[fmt.Sprintf("many/f%02d.go", i)] = "package many\n"
	}
	src := newSrcRepo(t, extra, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	oldFiles, oldBytes := maxLocalTreeFiles, maxLocalTreeBytes
	t.Cleanup(func() { maxLocalTreeFiles, maxLocalTreeBytes = oldFiles, oldBytes })

	maxLocalTreeFiles = 10
	files, cut, err := lr.tree(ctx, src.head)
	if err != nil || !cut || len(files) != 10 {
		t.Errorf("cut by files: %d files, cut %v, %v", len(files), cut, err)
	}
	maxLocalTreeFiles, maxLocalTreeBytes = oldFiles, 50
	files, cut, err = lr.tree(ctx, src.head)
	total := 0
	for _, f := range files {
		total += len(f.Path)
	}
	if err != nil || !cut || total > 50 || len(files) == 0 {
		t.Errorf("cut by path bytes: %d files, %d bytes, cut %v, %v", len(files), total, cut, err)
	}
	maxLocalTreeBytes = oldBytes
	if files, cut, err = lr.tree(ctx, src.head); err != nil || cut || len(files) != 32 {
		t.Errorf("whole: %d files, cut %v, %v", len(files), cut, err)
	}

	maxLocalTreeFiles = 10
	rt := &repoTools{repo: "acme/web", head: src.head, base: src.base, local: lr,
		cache: &toolCache{files: map[string]toolFile{}, trees: map[string]toolTree{}}}
	if tr := rt.tree(ctx, src.head); tr.err != nil || !tr.truncated || len(tr.paths) != 10 {
		t.Errorf("the tools' listing: %d paths, truncated %v, %v", len(tr.paths), tr.truncated, tr.err)
	}
}

// A closed PR's clone goes only once the bot has saved that it's closed: if
// saving fails, the next poll sees it closed again and the clone goes then.
func TestCloneDroppedOnlyOnceTheCloseIsSaved(t *testing.T) {
	ctx := context.Background()
	src := newSrcRepo(t, nil, time.Time{})
	dir := t.TempDir()
	path := filepath.Join(dir, "t.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b := New(st, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	b.clones = testClones(t, src, nil)
	r := store.Repo{FullName: "acme/web", InstallationID: 1}
	pull := func(state, updated string) *github.PullRequest {
		p := &github.PullRequest{Number: 7, State: state, UpdatedAt: updated}
		p.Head.SHA = src.head
		return p
	}
	if _, err := b.applyPull(settings.Defaults(), r, pull("open", "2026-12-01T00:00:00Z"), false, 0); err != nil {
		t.Fatal(err)
	}
	lr, release, err := b.clones.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	release()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER no_save BEFORE INSERT ON pulls BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.applyPull(settings.Defaults(), r, pull("closed", "2026-12-02T00:00:00Z"), false, 0); err == nil {
		t.Fatal("the save didn't fail")
	}
	time.Sleep(100 * time.Millisecond)
	if !exists(lr.dir) {
		t.Fatal("the clone went though the close wasn't saved")
	}
	if _, err := db.Exec(`DROP TRIGGER no_save`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.applyPull(settings.Defaults(), r, pull("closed", "2026-12-02T00:00:00Z"), false, 0); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); exists(lr.dir); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the clone of the closed PR wasn't removed")
		}
	}
}
