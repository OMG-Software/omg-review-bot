package bot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/omg-review-bot/internal/github"
)

// Local clones give the review tools the whole repository to read and search,
// rather than what the API's per-review read budget allows (maxReviewFetches,
// maxSearchFiles). Each pull request gets its own clone, in a directory of its
// own under the data directory's clones folder, made unique when it's created.
// A clone holds only the commits reviews asked for (a shallow fetch of each
// head and its base), with no working tree.
//
// A clone is removed when its pull request is closed (merged or not), or once
// no new commit has come to its branch for cloneIdle, whichever is first; one
// a review is using goes once that review ends. Clones left by an earlier run
// are removed at start. Without a git program, or when a fetch fails, the
// tools read through the API as before.
const (
	cloneIdle       = 24 * time.Hour
	cloneSweepEvery = 5 * time.Minute
	cloneFetchTime  = 10 * time.Minute // one fetch of a review's commits
	cloneGitTime    = 2 * time.Minute  // one local git command
	// gitWaitDelay is how long a git command's output is waited for once its
	// deadline has passed (a transport helper can hold the pipe open).
	gitWaitDelay = 2 * time.Second
)

// The clones share the disk with the bot's own database, which stops working
// when it's full. So one clone, and all of them together, may take only so
// much, and a fetch that would leave less than minFreeDisk free is stopped. A
// review whose clone doesn't fit reads through the API instead.
// (Variables so a test can lower them.)
var (
	maxCloneBytes  int64 = 1 << 30
	maxClonesBytes int64 = 10 << 30
	minFreeDisk    int64 = 2 << 30
	// cloneWatchEvery is how often a running fetch's size is looked at.
	cloneWatchEvery = 250 * time.Millisecond
	// cloneRefusedFor is how long a pull request whose clone was over
	// maxCloneBytes is left without one, so it isn't fetched at each review.
	cloneRefusedFor = 24 * time.Hour
	// diskFree returns the bytes the bot may still write where dir is.
	diskFree = diskFreeNow
)

var (
	errCloneTooLarge = errors.New("the repository is too large for a local clone")
	errDiskLow       = errors.New("the disk is too full for a local clone")
	errClonesFull    = errors.New("the local clones in use take all the room there is for them")
)

// maxLocalTreeFiles and maxLocalTreeBytes bound a clone's listing: as many
// files as a search may cover, and their paths' total length. A larger
// repository's listing is cut there, and said to be. Tests lower them.
var (
	maxLocalTreeFiles = maxLocalSearchFiles
	maxLocalTreeBytes = 64 << 20
)

// maxLocalRead is the largest file read whole from a clone, as through the
// API; a larger one is streamed for the lines asked (readRange). Tests lower it.
var maxLocalRead = 64 << 20

// minGitVersion is the oldest git that takes the settings clones need from
// the environment: GIT_CONFIG_COUNT (2.31) and GIT_CONFIG_GLOBAL (2.32).
// With an older one the tools read through the API.
var minGitVersion = [2]int{2, 32}

// errClonesOff: local clones aren't used (no git program, or the GitHub host
// isn't one the bot fetches from over Git). Nothing to warn about.
var errClonesOff = errors.New("local clones are off")

// errNoFile is a read of a path that isn't a file at that commit.
var errNoFile = errors.New("no such file at this version")

// errTooLarge is a file over the size a search reads.
var errTooLarge = errors.New("file too large")

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

type cloneManager struct {
	root string // the clones folder; each clone is a directory in it
	git  string // the git program; "" turns local clones off
	// remote says where to fetch a repository and with what token
	// (github.Client.GitRemote; tests replace it).
	remote func(ctx context.Context, cl *github.Client, repo string) (url, token string, err error)
	// config is more Git configuration for every command (tests allow the
	// file protocol with it).
	config [][2]string
	now    func() time.Time
	logf   func(level, repo string, number int, format string, args ...any)

	mu     sync.Mutex
	clones map[string]*prClone // by prNumberKey
	// undeleted holds directories whose removal failed, retried at each
	// sweep. They belong to no clone: no review uses them again.
	undeleted map[string]bool
	// mine holds the clone directories this run made and hasn't removed;
	// anything else in root is left from an earlier run.
	mine map[string]bool
	// rescan: root couldn't be emptied at start, nor listed, so the next
	// sweep looks again for what an earlier run left.
	rescan bool
	// sizes holds the bytes each clone directory takes, while it exists, as
	// last looked at (see checkRoom).
	sizes map[string]int64
	// refused holds the pull requests (by prNumberKey) whose clone was too
	// large, with when.
	refused map[string]time.Time
}

// prClone is one pull request's clone.
type prClone struct {
	repo   string
	number int
	fetch  sync.Mutex // one fetch into it at a time
	// The rest is guarded by cloneManager.mu.
	dir        string    // "" until made, and again once removed
	refs       int       // reviews using it
	lastCommit time.Time // when the branch last got a new commit (zero: not known yet)
	doomed     bool      // removed once no review uses it
}

func newCloneManager(dataDir string) *cloneManager {
	m := &cloneManager{
		root:      filepath.Join(dataDir, "clones"),
		now:       time.Now,
		logf:      func(string, string, int, string, ...any) {},
		clones:    map[string]*prClone{},
		undeleted: map[string]bool{},
		mine:      map[string]bool{},
		sizes:     map[string]int64{},
		refused:   map[string]time.Time{},
		remote: func(ctx context.Context, cl *github.Client, repo string) (string, string, error) {
			if cl == nil {
				return "", "", errClonesOff
			}
			u, tok, err := cl.GitRemote(ctx, repo)
			if errors.Is(err, github.ErrNoGitRemote) {
				err = errClonesOff
			}
			return u, tok, err
		},
	}
	if dataDir == "" {
		m.root = ""
		return m // off: there's nowhere to keep them
	}
	// No clone outlives the run that made it: one left by a run that ended
	// can't be timed, so it goes now (or is fetched again when needed). What
	// can't be removed now is retried at each sweep, with clones on or off.
	if removeTree(m.root) != nil {
		m.rescan = true
		m.findLeftovers()
	}
	if git, err := exec.LookPath("git"); err == nil && gitVersionOK(git) {
		m.git = git
	}
	return m
}

// gitVersionOK reports whether the git program is minGitVersion or later.
func gitVersionOK(git string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "version")
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = gitEnviron()
	out, err := cmd.Output()
	return err == nil && versionAtLeast(string(out), minGitVersion)
}

// versionAtLeast reads "git version X.Y[.Z...]" and compares X.Y with min.
func versionAtLeast(out string, min [2]int) bool {
	f := strings.Fields(out)
	if len(f) < 3 || f[0] != "git" || f[1] != "version" {
		return false
	}
	parts := strings.SplitN(f[2], ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return false
	}
	return major > min[0] || major == min[0] && minor >= min[1]
}

// findLeftovers queues for removal what root holds that this run didn't
// make. If root can't be listed, it's looked at again at the next sweep.
func (m *cloneManager) findLeftovers() {
	m.mu.Lock()
	if !m.rescan {
		m.mu.Unlock()
		return
	}
	entries, err := os.ReadDir(m.root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.mu.Unlock()
		return
	}
	var left []string
	for _, e := range entries {
		if dir := filepath.Join(m.root, e.Name()); !m.mine[dir] {
			m.undeleted[dir] = true
			left = append(left, dir)
		}
	}
	m.rescan = false
	m.mu.Unlock()
	for _, dir := range left {
		m.measureUndeleted(dir)
	}
}

// measureUndeleted counts what is left of dir, whose removal failed, in what
// the clones take (see usedBytes), until it's gone.
func (m *cloneManager) measureUndeleted(dir string) {
	size := dirBytes(dir)
	m.mu.Lock()
	if m.undeleted[dir] {
		m.sizes[dir] = size
	}
	m.mu.Unlock()
}

// gone records that dir was removed.
func (m *cloneManager) gone(dir string) {
	m.mu.Lock()
	delete(m.undeleted, dir)
	delete(m.mine, dir)
	delete(m.sizes, dir)
	m.mu.Unlock()
}

// on reports whether local clones are used.
func (m *cloneManager) on() bool { return m != nil && m.git != "" }

// acquire returns a local copy holding the commits head and base (base may be
// ""), fetching what it lacks, for one review; release must be called when
// the review ends. An error means the review reads through the API instead;
// errClonesOff is not worth a warning.
func (m *cloneManager) acquire(ctx context.Context, cl *github.Client, repo string, number int, head, base string) (lr *localRepo, release func(), err error) {
	noop := func() {}
	if !m.on() {
		return nil, noop, errClonesOff
	}
	// Where to fetch from first: a host the bot doesn't fetch from turns
	// clones off before anything else.
	if _, _, err := m.remote(ctx, cl, repo); err != nil {
		return nil, noop, err
	}
	shas := []string{head}
	if base != "" && base != head {
		shas = append(shas, base)
	}
	for _, s := range shas {
		if !commitRE.MatchString(s) {
			return nil, noop, fmt.Errorf("%q is not a commit id", s)
		}
	}
	key := prNumberKey(repo, number)
	m.mu.Lock()
	if at, ok := m.refused[key]; ok && m.now().Sub(at) < cloneRefusedFor {
		m.mu.Unlock()
		return nil, noop, errCloneTooLarge
	}
	c := m.clones[key]
	if c == nil {
		c = &prClone{repo: repo, number: number}
		m.clones[key] = c
	}
	c.refs++
	m.mu.Unlock()
	var once sync.Once
	release = func() { once.Do(func() { m.release(c) }) }
	lr, err = m.prepare(ctx, cl, c, shas)
	if err != nil {
		// Whatever it holds is suspect: the next review starts a new one.
		m.mu.Lock()
		m.doom(c)
		m.mu.Unlock()
		release()
		return nil, noop, err
	}
	return lr, release, nil
}

// prepare makes c's directory if it has none and fetches the commits it lacks.
func (m *cloneManager) prepare(ctx context.Context, cl *github.Client, c *prClone, shas []string) (*localRepo, error) {
	c.fetch.Lock()
	defer c.fetch.Unlock()
	m.mu.Lock()
	dir := c.dir
	m.mu.Unlock()
	fresh := dir == ""
	if fresh {
		if err := os.MkdirAll(m.root, 0o700); err != nil {
			return nil, err
		}
		// Made and recorded under the lock findLeftovers lists root under,
		// so a scan for leftovers never sees it unrecorded.
		m.mu.Lock()
		d, err := os.MkdirTemp(m.root, cloneDirPrefix(c.repo, c.number))
		if err == nil {
			m.mine[d] = true
		}
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if _, err := m.run(ctx, d, nil, "init", "--bare", "--quiet", d); err != nil {
			m.remove(c, d, "")
			return nil, fmt.Errorf("git init: %w", err)
		}
		m.mu.Lock()
		c.dir, dir = d, d
		m.mu.Unlock()
	}
	var missing []string
	for _, s := range shas {
		if !m.hasCommit(ctx, dir, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		if err := m.fetch(ctx, cl, c, dir, missing); err != nil {
			if fresh && errors.Is(err, errCloneTooLarge) {
				// These commits alone are too large, not what a clone of
				// long standing has gathered.
				m.mu.Lock()
				m.refused[prNumberKey(c.repo, c.number)] = m.now()
				m.mu.Unlock()
			}
			return nil, err
		}
	}
	lr := &localRepo{m: m, dir: dir, shas: map[string]bool{}}
	for _, s := range shas {
		lr.shas[s] = true
	}
	// The branch's last commit is the head's, as its committer dated it
	// (never later than now), unless a push was seen since (touch).
	when := m.now()
	if out, err := m.run(ctx, dir, nil, "show", "-s", "--format=%ct", shas[0]); err == nil {
		if sec, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64); err == nil && time.Unix(sec, 0).Before(when) {
			when = time.Unix(sec, 0)
		}
	}
	m.mu.Lock()
	if when.After(c.lastCommit) {
		c.lastCommit = when
	}
	m.mu.Unlock()
	return lr, nil
}

// fetch fetches shas into dir, each kept by a ref of its own so nothing
// collects it. A server that won't give a commit by its id gives the pull
// request's head ref instead.
func (m *cloneManager) fetch(ctx context.Context, cl *github.Client, c *prClone, dir string, shas []string) error {
	ctx, cancel := context.WithTimeout(ctx, cloneFetchTime)
	defer cancel()
	remote, token, err := m.remote(ctx, cl, c.repo)
	if err != nil {
		return err
	}
	auth := [][2]string{}
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		auth = append(auth, [2]string{"http." + remote + ".extraHeader", "Authorization: Basic " + basic})
	}
	if err := m.makeRoom(dir); err != nil {
		return err
	}
	args := []string{"fetch", "--quiet", "--no-tags", "--depth=1", remote}
	for _, s := range shas {
		args = append(args, "+"+s+":refs/prbot/"+s)
	}
	err = m.fetchWatched(ctx, dir, auth, args...)
	if err == nil || noRoom(err) {
		return err
	}
	pull := fmt.Sprintf("+refs/pull/%d/head:refs/prbot/pull", c.number)
	if err2 := m.fetchWatched(ctx, dir, auth, "fetch", "--quiet", "--no-tags", "--depth=1", remote, pull); err2 != nil {
		if noRoom(err2) {
			return err2
		}
		return fmt.Errorf("git fetch: %w", err)
	}
	for _, s := range shas {
		if !m.hasCommit(ctx, dir, s) {
			return fmt.Errorf("git fetch: commit %s not found (%w)", short(s), err)
		}
	}
	return nil
}

// makeRoom removes clones no review is using until one more of the largest
// size fits, the one whose branch has been still the longest first. With none
// left to remove, a fetch may still start while there is any room: it's
// stopped if it runs out (see fetchWatched).
func (m *cloneManager) makeRoom(dir string) error {
	for {
		free, err := diskFree(m.root)
		low := err == nil && free < minFreeDisk // where it can't be read, only the clones' own total counts
		m.mu.Lock()
		used := m.usedBytes(dir)
		if !low && used+maxCloneBytes <= maxClonesBytes {
			m.mu.Unlock()
			return nil
		}
		var oldest *prClone
		for _, c := range m.clones {
			if c.refs == 0 && c.dir != "" && (oldest == nil || c.lastCommit.Before(oldest.lastCommit)) {
				oldest = c
			}
		}
		if oldest == nil {
			m.mu.Unlock()
			switch {
			case low:
				return errDiskLow
			case used >= maxClonesBytes:
				return errClonesFull
			}
			return nil
		}
		m.doom(oldest)
		old := m.takeDir(oldest)
		m.mu.Unlock()
		m.remove(oldest, old, "its room was needed for another")
	}
}

// usedBytes is what the clone directories take, except's left out. The caller
// holds mu.
func (m *cloneManager) usedBytes(except string) (n int64) {
	for d, size := range m.sizes {
		if d != except {
			n += size
		}
	}
	return n
}

// checkRoom records what dir takes now, and says why it can't grow further,
// if it can't.
func (m *cloneManager) checkRoom(dir string) error {
	size := dirBytes(dir)
	m.mu.Lock()
	if m.mine[dir] {
		m.sizes[dir] = size
	}
	used := m.usedBytes(dir) + size
	m.mu.Unlock()
	if size > maxCloneBytes {
		return errCloneTooLarge
	}
	if used > maxClonesBytes {
		return errClonesFull
	}
	if free, err := diskFree(m.root); err == nil && free < minFreeDisk {
		return errDiskLow
	}
	return nil
}

// noRoom reports whether err is one of the limits on clones.
func noRoom(err error) bool {
	return errors.Is(err, errCloneTooLarge) || errors.Is(err, errClonesFull) || errors.Is(err, errDiskLow)
}

// fetchWatched runs a git fetch into dir, and stops it once dir has no more
// room to grow (see checkRoom). The server says nothing beforehand about how
// much it will send.
func (m *cloneManager) fetchWatched(ctx context.Context, dir string, auth [][2]string, args ...string) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(cloneWatchEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if err := m.checkRoom(dir); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	_, err := m.run(ctx, dir, auth, args...)
	close(done)
	<-stopped
	if cause := context.Cause(ctx); noRoom(cause) {
		return cause
	}
	if err != nil {
		return err
	}
	return m.checkRoom(dir)
}

// dirBytes is the total size of the files in dir. One removed while it looks
// (git's temporary files come and go) isn't counted.
func dirBytes(dir string) (n int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

func (m *cloneManager) hasCommit(ctx context.Context, dir, sha string) bool {
	_, err := m.run(ctx, dir, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// release ends a review's use of c, removing it if it's doomed or expired.
func (m *cloneManager) release(c *prClone) {
	m.mu.Lock()
	c.refs--
	if m.expired(c) {
		m.doom(c)
	}
	dir := m.takeDir(c)
	m.mu.Unlock()
	m.remove(c, dir, "")
}

// drop removes a pull request's clone, now or once the review using it ends:
// the pull request was closed (merged, or not).
func (m *cloneManager) drop(repo string, number int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	delete(m.refused, prNumberKey(repo, number))
	c := m.clones[prNumberKey(repo, number)]
	if c == nil {
		m.mu.Unlock()
		return
	}
	m.doom(c)
	dir := m.takeDir(c)
	m.mu.Unlock()
	m.remove(c, dir, "the pull request was closed")
}

// touch records a new commit on a pull request's branch, now.
func (m *cloneManager) touch(repo string, number int) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if c := m.clones[prNumberKey(repo, number)]; c != nil && !c.doomed {
		c.lastCommit = m.now()
	}
	m.mu.Unlock()
}

// sweep removes the clones whose branch had no new commit for cloneIdle.
func (m *cloneManager) sweep() {
	if m == nil {
		return
	}
	type doomedDir struct {
		c   *prClone
		dir string
	}
	m.findLeftovers()
	var rm []doomedDir
	m.mu.Lock()
	var retry []string
	for dir := range m.undeleted {
		retry = append(retry, dir)
	}
	for k, at := range m.refused {
		if m.now().Sub(at) >= cloneRefusedFor {
			delete(m.refused, k)
		}
	}
	for _, c := range m.clones {
		if m.expired(c) {
			m.doom(c)
			if dir := m.takeDir(c); dir != "" {
				rm = append(rm, doomedDir{c, dir})
			}
		}
	}
	m.mu.Unlock()
	for _, dir := range retry {
		if removeTree(dir) == nil {
			m.gone(dir)
		} else {
			m.measureUndeleted(dir)
		}
	}
	for _, g := range rm {
		m.remove(g.c, g.dir, "no new commit for 24 hours")
	}
}

// closeAll dooms every clone at shutdown: those in use go when released.
func (m *cloneManager) closeAll() {
	if m == nil {
		return
	}
	var rm []string
	m.mu.Lock()
	for _, c := range m.clones {
		m.doom(c)
		if dir := m.takeDir(c); dir != "" {
			rm = append(rm, dir)
		}
	}
	m.mu.Unlock()
	for _, dir := range rm {
		if removeTree(dir) == nil {
			m.gone(dir)
		} else {
			// The next start removes the clones folder; until then it's
			// listed for any sweep that still runs.
			m.mu.Lock()
			m.undeleted[dir] = true
			m.mu.Unlock()
		}
	}
}

// janitor sweeps the clones until ctx ends, then removes them all. It runs
// with clones off too, to retry removing what an earlier run left.
func (m *cloneManager) janitor(ctx context.Context) {
	if m == nil || m.root == "" {
		return
	}
	t := time.NewTicker(cloneSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			m.closeAll()
			return
		case <-t.C:
			m.sweep()
		}
	}
}

// expired reports whether c's branch has had no new commit for cloneIdle.
// With m.mu held.
func (m *cloneManager) expired(c *prClone) bool {
	return !c.lastCommit.IsZero() && m.now().Sub(c.lastCommit) >= cloneIdle
}

// doom marks c for removal and takes it out of the map, so a later review
// makes a new clone. With m.mu held.
func (m *cloneManager) doom(c *prClone) {
	c.doomed = true
	if key := prNumberKey(c.repo, c.number); m.clones[key] == c {
		delete(m.clones, key)
	}
}

// takeDir returns c's directory for removal if c is doomed and unused, and
// forgets it; "" otherwise. With m.mu held.
func (m *cloneManager) takeDir(c *prClone) string {
	if !c.doomed || c.refs > 0 {
		return ""
	}
	dir := c.dir
	c.dir = ""
	return dir
}

func (m *cloneManager) remove(c *prClone, dir, why string) {
	if dir == "" {
		return
	}
	if err := removeTree(dir); err != nil {
		m.logf("warn", c.repo, c.number, "couldn't remove the local clone %s, so it's tried again at the next sweep: %v", dir, err)
		m.mu.Lock()
		m.undeleted[dir] = true
		m.mu.Unlock()
		m.measureUndeleted(dir)
		return
	}
	m.gone(dir)
	if why != "" {
		m.logf("info", c.repo, c.number, "removed the local clone: %s", why)
	}
}

// cloneDirPrefix names a clone's directory after its pull request, for
// people looking at the folder; os.MkdirTemp makes it unique.
func cloneDirPrefix(repo string, number int) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.':
			return r
		}
		return '_'
	}, repo)
	return fmt.Sprintf("%s-%d-", strings.TrimLeft(safe, "."), number)
}

// removeTree is removeTreeNow; tests watch what it removes.
var removeTree = removeTreeNow

// removeTreeNow removes dir and everything in it, read-only files included
// (Git makes its pack files read-only, which Windows won't delete).
func removeTreeNow(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		// Only what is dir's own: a link's mode is that of what it points to.
		if err == nil && (d.IsDir() || d.Type().IsRegular()) {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// gitConfig is the configuration every git command runs with: only HTTPS,
// no redirects (the token stays on the host it was meant for), and nothing
// that runs code or changes the repository in the background.
var gitConfig = [][2]string{
	{"protocol.allow", "never"},
	{"protocol.https.allow", "always"},
	{"http.followRedirects", "false"},
	{"credential.helper", ""},
	{"core.hooksPath", os.DevNull},
	{"core.fsmonitor", "false"},
	{"gc.auto", "0"},
	{"maintenance.auto", "false"},
	{"fetch.recurseSubmodules", "false"},
	{"fetch.writeCommitGraph", "false"},
}

// run runs git on the repository in dir and returns its output. Settings
// are passed in the environment, not on the command line, so a token isn't
// in the process list; the user's and system's Git configuration is ignored.
func (m *cloneManager) run(ctx context.Context, dir string, extra [][2]string, args ...string) (string, error) {
	if len(args) == 0 || args[0] != "fetch" { // a fetch has its own deadline (cloneFetchTime)
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cloneGitTime)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, m.git, append([]string{"--git-dir=" + dir}, args...)...)
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = m.env(extra)
	if len(args) > 0 && args[0] == "fetch" {
		stopWithChildren(cmd) // the transfer runs in processes git starts
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			msg := strings.TrimSpace(string(ee.Stderr))
			return "", fmt.Errorf("%w: %s", err, redactAuth(lastLine(msg)))
		}
		return "", err
	}
	return string(out), nil
}

// gitVars are the environment variables git is given, in upper case: what it
// needs to find its own programs and a place for temporary files, and to get
// through the network's proxy with the right certificates. The rest of the
// bot's environment, which may hold its secret key, isn't git's business.
var gitVars = map[string]bool{
	"PATH": true, "HOME": true, "LD_LIBRARY_PATH": true,
	"TMPDIR": true, "TEMP": true, "TMP": true,
	"LANG": true, "LC_ALL": true, "TZ": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "CURL_CA_BUNDLE": true,
	// Windows
	"USERPROFILE": true, "HOMEDRIVE": true, "HOMEPATH": true, "APPDATA": true, "LOCALAPPDATA": true, "PROGRAMDATA": true,
	"SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true,
}

// gitEnviron is the part of the bot's environment git is given.
func gitEnviron() []string {
	var env []string
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); gitVars[strings.ToUpper(name)] {
			env = append(env, e)
		}
	}
	return env
}

func (m *cloneManager) env(extra [][2]string) []string {
	env := append(gitEnviron(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_ASKPASS=", "SSH_ASKPASS=")
	cfg := append(append(append([][2]string{}, gitConfig...), m.config...), extra...)
	env = append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(len(cfg)))
	for i, kv := range cfg {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
	}
	return env
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

var authRE = regexp.MustCompile(`(?i)(authorization:\s*basic\s+)\S+|x-access-token:[^@\s]+`)

// redactAuth keeps a token out of an error message.
func redactAuth(s string) string { return authRE.ReplaceAllString(s, "${1}[redacted]") }

// ---------- reading a clone ----------

// localRepo reads the commits one review fetched into a clone.
type localRepo struct {
	m    *cloneManager
	dir  string
	shas map[string]bool // the commits it holds
}

// has reports whether l holds commit ref.
func (l *localRepo) has(ref string) bool { return l != nil && l.shas[ref] }

// tree lists the files of commit ref, with their sizes.
func (l *localRepo) tree(ctx context.Context, ref string) (files []github.TreeFile, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, cloneGitTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.m.git, "--git-dir="+l.dir, "ls-tree", "-r", "-l", "-z", "--full-tree", ref)
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = l.m.env(nil)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	// Streamed, and cut at what the tools can use (maxLocalTreeFiles, and
	// maxLocalTreeBytes of paths), so a repository of millions of files
	// can't take the bot's memory.
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 64<<10)
	sc.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		if atEOF && len(data) > 0 {
			return len(data), data, nil
		}
		return 0, nil, nil
	})
	pathBytes := 0
	for sc.Scan() {
		meta, path, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta) // mode, type, object, size
		if len(f) != 4 || f[1] != "blob" {
			continue
		}
		if len(files) == maxLocalTreeFiles || pathBytes+len(path) > maxLocalTreeBytes {
			truncated = true
			break
		}
		size, _ := strconv.Atoi(f[3])
		files = append(files, github.TreeFile{Path: path, Size: size})
		pathBytes += len(path)
	}
	scanErr := sc.Err()
	if truncated {
		cancel() // the rest isn't wanted: stop git rather than drain it
		_ = cmd.Wait()
		return files, true, nil
	}
	if err := cmd.Wait(); err != nil {
		return nil, false, err
	}
	if scanErr != nil {
		return nil, false, fmt.Errorf("git ls-tree: %w", scanErr)
	}
	return files, false, nil
}

// read returns one file of commit ref (errNoFile if there's none, errTooLarge
// if it's over maxLocalRead).
func (l *localRepo) read(ctx context.Context, ref, path string) (string, error) {
	var content string
	var rerr error
	err := l.readEach(ctx, ref, []string{path}, maxLocalRead, func(_ int, c string, err error) { content, rerr = c, err })
	if err != nil {
		return "", err
	}
	return content, rerr
}

// readEach reads files of commit ref in one git process, calling fn with
// each one's index in paths and its content, or errNoFile (not a file) or
// errTooLarge (over maxBytes, which is never read into memory). An error ends
// the reading.
func (l *localRepo) readEach(ctx context.Context, ref string, paths []string, maxBytes int, fn func(i int, content string, err error)) error {
	var asked []int       // the indexes sent to git, in order
	var requests []string // what was asked for each
	var in strings.Builder
	for i, p := range paths {
		if p == "" || strings.ContainsRune(p, 0) || hasDotDot(p) {
			fn(i, "", errNoFile)
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.Contains(p, "\n") || strings.HasSuffix(p, "\r") {
			// The batch takes one request a line, and drops a carriage
			// return before the line's end: such a path is read on its own.
			content, err := l.readOne(ctx, ref, p, maxBytes)
			fn(i, content, err)
			continue
		}
		asked = append(asked, i)
		requests = append(requests, ref+":"+p)
		in.WriteString(ref + ":" + p + "\n")
	}
	if len(asked) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, cloneGitTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.m.git, "--git-dir="+l.dir, "cat-file", "--batch")
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = l.m.env(nil)
	cmd.Stdin = strings.NewReader(in.String())
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := func() error {
		r := bufio.NewReaderSize(stdout, 64<<10)
		for k, i := range asked {
			header, err := r.ReadString('\n')
			if err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			// A miss repeats the request, which may hold spaces: it's
			// matched whole, before the header is split into fields.
			line := strings.TrimSuffix(header, "\n")
			if line == requests[k]+" missing" || line == requests[k]+" ambiguous" {
				fn(i, "", errNoFile)
				continue
			}
			f := strings.Fields(line)
			if len(f) != 3 {
				return fmt.Errorf("git cat-file: unexpected %q", strings.TrimSpace(header))
			}
			size, err := strconv.Atoi(f[2])
			if err != nil || size < 0 {
				return fmt.Errorf("git cat-file: unexpected %q", strings.TrimSpace(header))
			}
			if f[1] != "blob" || size > maxBytes {
				if _, err := io.CopyN(io.Discard, r, int64(size)+1); err != nil {
					return fmt.Errorf("git cat-file: %w", err)
				}
				if f[1] != "blob" {
					fn(i, "", errNoFile)
				} else {
					fn(i, "", errTooLarge)
				}
				continue
			}
			buf := make([]byte, size+1) // and the newline after it
			if _, err := io.ReadFull(r, buf); err != nil {
				return fmt.Errorf("git cat-file: %w", err)
			}
			fn(i, string(buf[:size]), nil)
		}
		return nil
	}()
	if readErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return readErr
	}
	return cmd.Wait()
}

// readOne reads one file of commit ref with commands of its own, for a path
// the batch can't carry (see readEach): errNoFile if ref has no such
// file, errTooLarge if it's over maxBytes.
func (l *localRepo) readOne(ctx context.Context, ref, path string, maxBytes int) (string, error) {
	obj := ref + ":" + path
	kind, err := l.m.run(ctx, l.dir, nil, "cat-file", "-t", obj)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) { // git found no such object
			return "", errNoFile
		}
		return "", err
	}
	if strings.TrimSpace(kind) != "blob" {
		return "", errNoFile
	}
	size, err := l.m.run(ctx, l.dir, nil, "cat-file", "-s", obj)
	if err != nil {
		return "", err
	}
	n, err := strconv.Atoi(strings.TrimSpace(size))
	if err != nil || n < 0 {
		return "", fmt.Errorf("git cat-file: unexpected size %q", strings.TrimSpace(size))
	}
	if n > maxBytes {
		return "", errTooLarge
	}
	return l.m.run(ctx, l.dir, nil, "cat-file", "blob", obj)
}

// readRange streams one file of commit ref, for a file too large to read
// whole (see maxLocalRead): it keeps lines from..to (1-based; to 0 or less
// for the end), each cut to budget bytes, while those kept come to at most
// about budget, and counts every line, as fileLines would. binary is whether
// the file holds a NUL byte.
func (l *localRepo) readRange(ctx context.Context, ref, path string, from, to, budget int) (kept []string, total int, binary bool, err error) {
	if path == "" || strings.ContainsRune(path, 0) || hasDotDot(path) {
		return nil, 0, false, errNoFile
	}
	ctx, cancel := context.WithTimeout(ctx, cloneGitTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.m.git, "--git-dir="+l.dir, "cat-file", "blob", ref+":"+path)
	cmd.WaitDelay = gitWaitDelay
	cmd.Env = l.m.env(nil)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, false, err
	}
	r := bufio.NewReaderSize(stdout, 64<<10)
	used := 0
	var cur []byte // the line being read, cut to budget
	partial := false
	for {
		chunk, rerr := r.ReadSlice('\n')
		if bytes.IndexByte(chunk, 0) >= 0 {
			binary = true
		}
		if room := budget - len(cur); room > 0 {
			cur = append(cur, chunk[:min(len(chunk), room)]...)
		}
		partial = partial || len(chunk) > 0
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue // the same line goes on
		}
		if ended := len(chunk) > 0 && chunk[len(chunk)-1] == '\n'; ended || (rerr != nil && partial) {
			total++
			if total >= from && (to <= 0 || total <= to) && used < budget {
				line := string(cur)
				if strings.HasSuffix(line, "\n") {
					// "\r\n" ends a line as "\n" does (see fileLines); a
					// bare "\r" is part of it.
					line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
				}
				kept = append(kept, line)
				used += len(line) + 10 // and its number
			}
			cur, partial = cur[:0], false
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, 0, false, fmt.Errorf("git cat-file: %w", rerr)
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, 0, false, err
	}
	return kept, total, binary, nil
}

// hasDotDot reports whether a repository path climbs out with "..".
func hasDotDot(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}
