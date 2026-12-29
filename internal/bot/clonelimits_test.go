package bot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// incompressible is n bytes that git can't make smaller.
func incompressible(n int) string {
	var sb strings.Builder
	x := uint64(88172645463325252)
	for sb.Len() < n {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		sb.WriteByte('!' + byte(x%90))
	}
	return sb.String()
}

// cloneLimits sets the limits on clones for one test.
func cloneLimits(t *testing.T, one, all, free int64) {
	o, a, f, e, d := maxCloneBytes, maxClonesBytes, minFreeDisk, cloneWatchEvery, diskFree
	t.Cleanup(func() { maxCloneBytes, maxClonesBytes, minFreeDisk, cloneWatchEvery, diskFree = o, a, f, e, d })
	maxCloneBytes, maxClonesBytes, minFreeDisk, cloneWatchEvery = one, all, free, 5*time.Millisecond
	diskFree = func(string) (int64, error) { return 1 << 40, nil }
}

func cloneDirs(t *testing.T, m *cloneManager) int {
	t.Helper()
	es, err := os.ReadDir(m.root)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(es)
}

// A repository too large to clone leaves nothing behind and isn't fetched
// again at each review, while others are cloned as usual.
func TestCloneTooLarge(t *testing.T) {
	src := newSrcRepo(t, map[string]string{"big.bin": incompressible(400 << 10)}, time.Time{})
	small := newSrcRepo(t, nil, time.Time{})
	cloneLimits(t, 300<<10, 10<<20, 1)
	now := time.Now()
	m := testClones(t, src, &now)
	ctx := context.Background()
	if _, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base); !errors.Is(err, errCloneTooLarge) {
		release()
		t.Fatalf("err = %v, want too large", err)
	}
	if n := cloneDirs(t, m); n != 0 || m.usedBytes("") != 0 {
		t.Errorf("%d directories and %d bytes left", n, m.usedBytes(""))
	}
	maxCloneBytes = 10 << 20
	if _, _, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base); !errors.Is(err, errCloneTooLarge) {
		t.Errorf("fetched again at the next review: %v", err)
	}
	now = now.Add(cloneRefusedFor)
	if _, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base); err != nil {
		t.Errorf("a day later: %v", err)
	} else {
		release()
	}
	maxCloneBytes = 300 << 10
	m2 := testClones(t, small, nil)
	_, release, err := m2.acquire(ctx, nil, "acme/web", 8, small.head, small.base)
	if err != nil {
		t.Fatalf("a small repository: %v", err)
	}
	release()
}

// Together the clones keep to one limit: those no review is using make way,
// the one still the longest first, and one that is in use never does.
func TestClonesKeepToTheirTotal(t *testing.T) {
	src := newSrcRepo(t, map[string]string{"some.bin": incompressible(100 << 10)}, time.Time{})
	cloneLimits(t, 200<<10, 1<<40, 1)
	now := time.Now().Add(time.Hour)
	m := testClones(t, src, &now)
	ctx := context.Background()
	get := func(n int) (func(), error) {
		_, release, err := m.acquire(ctx, nil, "acme/web", n, src.head, src.base)
		return release, err
	}
	for n := 1; n <= 3; n++ {
		release, err := get(n)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			release()
		}
		now = now.Add(time.Minute)
		m.touch("acme/web", n)
	}
	one := m.usedBytes("") / 3
	maxClonesBytes = 3*one + maxCloneBytes - 1 // room for one more once one is gone
	release, err := get(4)
	if err != nil {
		t.Fatal(err)
	}
	release()
	has := func(n int) bool { return m.clones[prNumberKey("acme/web", n)] != nil }
	if !has(1) || has(2) || !has(3) || !has(4) {
		t.Errorf("clones 1 to 4 kept: %v %v %v %v; want only the idle one that was still the longest gone", has(1), has(2), has(3), has(4))
	}
	// With what's in use taking it all, there's no clone.
	maxClonesBytes = one
	if _, err := get(5); !errors.Is(err, errClonesFull) {
		t.Errorf("err = %v, want no room", err)
	}
	if !has(1) || cloneDirs(t, m) != 1 {
		t.Errorf("the clone in use: %v, with %d directories", has(1), cloneDirs(t, m))
	}
}

// A clone never takes the last of the disk, which the database needs.
func TestCloneLeavesDiskFree(t *testing.T) {
	src := newSrcRepo(t, nil, time.Time{})
	cloneLimits(t, 1<<20, 10<<20, 1<<20)
	m := testClones(t, src, nil)
	free := int64(1<<20 - 1)
	diskFree = func(string) (int64, error) { return free, nil }
	if _, _, err := m.acquire(context.Background(), nil, "acme/web", 7, src.head, src.base); !errors.Is(err, errDiskLow) {
		t.Fatalf("err = %v, want the disk too full", err)
	}
	free++
	_, release, err := m.acquire(context.Background(), nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatalf("with room again: %v", err)
	}
	release()
	// Where the free space can't be read, the clones' own limits do.
	diskFree = func(string) (int64, error) { return 0, errors.ErrUnsupported }
	_, release, err = m.acquire(context.Background(), nil, "acme/web", 8, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if n, err := diskFreeNow(t.TempDir()); err == nil && n <= 0 {
		t.Errorf("free disk = %d", n)
	}
}

// git is given what it needs of the bot's environment, and none of the rest.
func TestGitEnvironment(t *testing.T) {
	t.Setenv("PRBOT_SECRET_KEY", "hidden")
	t.Setenv("GIT_DIR", "/elsewhere")
	t.Setenv("https_proxy", "http://proxy.example:3128")
	env := (&cloneManager{}).env(nil)
	for _, e := range env {
		if strings.Contains(e, "hidden") || strings.HasPrefix(e, "GIT_DIR=") {
			t.Errorf("git gets %s", e)
		}
	}
	name := "PATH=" + os.Getenv("PATH")
	if runtime.GOOS != "windows" && !slices.Contains(env, name) || !slices.Contains(env, "https_proxy=http://proxy.example:3128") {
		t.Errorf("git misses its search path or the proxy: %q", env)
	}
}

// Removing a clone changes nothing outside it, links in it included.
func TestRemoveTreeLeavesLinkTargetsAlone(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "kept")
	if err := os.WriteFile(outside, []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "clone")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip("no symbolic links here")
	}
	if err := removeTreeNow(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm()&0o200 != 0 {
		t.Errorf("the link's target = %v, %v; want it as it was", info, err)
	}
}

// A path that ends in a carriage return is read, and doesn't put the files
// after it in the batch out of step.
func TestCloneReadsAPathEndingInACarriageReturn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names can't hold a carriage return")
	}
	ctx := context.Background()
	src := newSrcRepo(t, map[string]string{"odd\r": "the odd one\n", "odd": "not this one\n"}, time.Time{})
	m := testClones(t, src, nil)
	lr, release, err := m.acquire(ctx, nil, "acme/web", 7, src.head, src.base)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	paths := []string{"odd\r", "gone\r", "odd", "main.go"}
	got := make([]string, len(paths))
	if err := lr.readEach(ctx, src.head, paths, maxLocalRead, func(i int, c string, err error) {
		got[i] = c
		if err != nil {
			got[i] = "error"
			if !errors.Is(err, errNoFile) {
				t.Errorf("%q: %v", paths[i], err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got[0] != "the odd one\n" || got[1] != "error" || got[2] != "not this one\n" || !strings.HasPrefix(got[3], "package main") {
		t.Errorf("read %q", got)
	}
}
