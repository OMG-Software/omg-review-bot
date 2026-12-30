package bot

import (
	"context"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/OMG-Software/omg-review-bot/internal/diff"
	"github.com/OMG-Software/omg-review-bot/internal/github"
	"github.com/OMG-Software/omg-review-bot/internal/settings"
	"github.com/OMG-Software/omg-review-bot/internal/store"
)

// GitHub stops sending patches part-way through a pull request whose diff is
// large (around a megabyte), and refuses its raw diff outright past 20,000
// lines. The files after the cut come back with no patch and no line counts,
// just as a binary file does, so a large pull request had its last files
// skipped on every review. fillPatches rebuilds those patches from the
// files' contents at the merge base and head.

const (
	// maxRebuildBytes is the largest file whose patch is rebuilt.
	maxRebuildBytes = 1 << 20
	// rebuildWorkers is how many files are fetched at once.
	rebuildWorkers = 4
	// patchContext is the context lines a rebuilt patch has, as GitHub's do.
	patchContext = 3
	// maxFailedRebuilds is how many files a review fetches without getting a
	// patch it can comment on (binary, too large, unreadable, or only lines
	// removed) before it stops trying: such a file leaves its slot for the
	// next, so without a cap a pull request full of assets would cost a
	// fetch of each on every push. Files set aside without a fetch (a known
	// binary type, one that hasn't changed, or no merge base) don't count.
	maxFailedRebuilds = 20
	// maxUnchangedRebuilds is the same for files that turn out not to have
	// changed. That's no failure: nothing in them needs a review. Nearly all
	// are known without a fetch (see markUnchanged).
	maxUnchangedRebuilds = 100
	// emptyBlob is the SHA git gives contents of no bytes.
	emptyBlob = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
)

// binaryExts are the extensions of files taken as binary without fetching
// them: images, fonts, archives, media, documents and compiled code.
var binaryExts = map[string]bool{}

func init() {
	for _, e := range strings.Fields(`
		png jpg jpeg gif webp bmp ico icns tif tiff avif heic psd
		woff woff2 ttf otf eot
		zip gz tgz bz2 xz zst 7z rar tar jar war
		mp3 mp4 m4a mov avi wav ogg flac webm mkv
		pdf doc docx xls xlsx ppt pptx
		exe dll so dylib a o lib obj class pyc wasm`) {
		binaryExts["."+e] = true
	}
}

// Why GitHub's or the bot's diff of a file is missing (PRFile.NoDiff), where
// the review's plan goes by it.
const (
	noDiffBinary    = "binary"
	noDiffUnchanged = "unchanged"
	noDiffLimit     = "file limit reached"
)

// isMedia reports whether a file is an image, a font, or sound or video, by
// its extension.
func isMedia(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".ico", ".icns", ".tif", ".tiff", ".avif", ".heic",
		".woff", ".woff2", ".ttf", ".otf", ".eot",
		".mp3", ".mp4", ".m4a", ".mov", ".avi", ".wav", ".ogg", ".flac", ".webm", ".mkv":
		return true
	}
	return false
}

// fillPatches gives each file in files that GitHub sent no patch for a patch
// built from its contents, or, where that can't be done, a NoDiff saying why.
// Deleted and ignored files are left alone. Files are rebuilt until there
// are as many patches as the review could take; one that takes no review
// slot (a binary file, or one whose lines were only removed) doesn't count,
// so the next is tried in its place.
func (b *Bot) fillPatches(ctx context.Context, cl *github.Client, st settings.Settings, pr *store.PR, files []github.PRFile, base, head string) {
	ignore := compileGlobs(st.Review.IgnorePatterns)
	var todo []int
	have, needBase, mayBeSame := 0, false, false
	for i, f := range files {
		switch {
		case f.Status == "removed" || matchAny(ignore, f.Filename):
		case f.Patch != "":
			if takesSlot(f.Patch) {
				have++
			}
		case binaryExts[strings.ToLower(path.Ext(f.Filename))]:
			files[i].NoDiff = noDiffBinary
		case f.Status == "added" && f.SHA == emptyBlob:
			files[i].NoDiff = noDiffUnchanged // an empty file: nothing to review
		default:
			todo = append(todo, i)
			needBase = needBase || f.Status != "added"
			mayBeSame = mayBeSame || f.Status != "added" && f.SHA != ""
		}
	}
	room := max(st.Review.MaxFiles-have, 0)
	if len(todo) == 0 || room == 0 && !mayBeSame {
		for _, i := range todo {
			files[i].NoDiff = noDiffLimit
		}
		return
	}
	mergeBase := ""
	if needBase {
		mb, err := cl.MergeBase(ctx, pr.Repo, base, head)
		if err != nil {
			b.logf("warn", pr.Repo, pr.Number, "could not find where %s branched from %s, so only added files GitHub sent no diff for are rebuilt: %v", short(head), short(base), err)
		}
		mergeBase = mb
	}
	if mayBeSame && mergeBase != "" {
		todo = b.markUnchanged(ctx, cl, pr, files, todo, mergeBase)
	}

	// Each file is handed out only while fewer patches that take a review
	// slot than room have been rebuilt, and fewer than maxFailedRebuilds
	// fetches have given the review nothing, so the workers in flight
	// overshoot by at most a few files, which the review's own file limit
	// then leaves out. stop says why the rest aren't tried.
	var mu sync.Mutex
	rebuilt, failed, unchanged := 0, 0, 0
	stop := func() string {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case rebuilt >= room:
			return noDiffLimit
		case failed >= maxFailedRebuilds:
			return "GitHub sent no diff, and the review stopped rebuilding after " + strconv.Itoa(maxFailedRebuilds) + " files it couldn't use"
		case unchanged >= maxUnchangedRebuilds:
			return "GitHub sent no diff, and the review stopped looking after " + strconv.Itoa(maxUnchangedRebuilds) + " files that hadn't changed"
		}
		return ""
	}
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(rebuildWorkers, len(todo)) {
		wg.Go(func() {
			for i := range work {
				f := &files[i]
				var failure error
				func() {
					defer b.recovered(pr.Repo, pr.Number, "rebuilding a diff", &failure)
					f.Patch, f.Additions, f.Deletions, f.NoDiff = rebuildPatch(ctx, cl, pr.Repo, *f, mergeBase, head)
				}()
				if failure != nil {
					f.Patch, f.NoDiff = "", failure.Error()
				}
				mu.Lock()
				switch {
				case takesSlot(f.Patch):
					rebuilt++
				case f.NoDiff == noDiffUnchanged:
					unchanged++
				default:
					failed++ // fetched, and nothing the review can comment on
				}
				mu.Unlock()
			}
		})
	}
	for _, i := range todo {
		// Without the merge base, a file that isn't new can't be diffed:
		// it's set aside here, with no fetch, so it neither costs a request
		// nor counts toward maxFailedRebuilds against the added files after it.
		if files[i].Status != "added" && mergeBase == "" {
			files[i].NoDiff = noMergeBase
			continue
		}
		if why := stop(); why != "" {
			files[i].NoDiff = why
			continue
		}
		work <- i
	}
	close(work)
	wg.Wait()
	b.logf("info", pr.Repo, pr.Number, "GitHub sent no diff for %d file(s); rebuilt %d for review from their contents", len(todo), rebuilt)
}

// markUnchanged sets aside the files of todo whose contents are those they had
// at the merge base (they were only renamed, or given other permissions), and
// returns the others. GitHub's line counts can't tell:
// they're 0 for a large diff it left out too. One listing of the repository
// covers them all; without it, or where it's cut short, they're fetched.
func (b *Bot) markUnchanged(ctx context.Context, cl *github.Client, pr *store.PR, files []github.PRFile, todo []int, mergeBase string) []int {
	tree, _, err := cl.TreeFiles(ctx, pr.Repo, mergeBase)
	if err != nil {
		b.logf("warn", pr.Repo, pr.Number, "could not list the files at %s, so files that may only have been renamed are compared one by one: %v", short(mergeBase), err)
		return todo
	}
	was := make(map[string]string, len(tree))
	for _, f := range tree {
		was[f.Path] = f.SHA
	}
	var rest []int
	for _, i := range todo {
		f := &files[i]
		name := f.Filename
		if f.PreviousFilename != "" {
			name = f.PreviousFilename
		}
		if f.Status != "added" && f.SHA != "" && was[name] == f.SHA {
			f.NoDiff = noDiffUnchanged
			continue
		}
		rest = append(rest, i)
	}
	return rest
}

// noMergeBase is why a file that isn't new isn't rebuilt without the merge base.
const noMergeBase = "GitHub sent no diff, and the commit it branched from couldn't be found"

// takesSlot reports whether a patch uses one of the review's file slots, as
// buildPlan counts them: it has a line to comment on. A patch that only
// removes lines has none, and buildPlan lists it as not reviewed.
func takesSlot(patch string) bool {
	return patch != "" && !diff.Parse("", patch).Empty()
}

// rebuildPatch diffs one file between the merge base (the previous name, if
// it was renamed) and head. An empty patch comes with the reason.
func rebuildPatch(ctx context.Context, cl *github.Client, repo string, f github.PRFile, mergeBase, head string) (patch string, added, removed int, noDiff string) {
	const unread = "GitHub sent no diff, and its contents couldn't be read"
	if f.Status != "added" && mergeBase == "" {
		return "", 0, 0, noMergeBase
	}
	// One byte past the limit is enough to tell a file is too large, and
	// head is checked before the old version is fetched at all.
	read := func(file, ref string) (text, noDiff string) {
		text, err := cl.FileContentUpTo(ctx, repo, file, ref, maxRebuildBytes+1)
		switch {
		case err != nil:
			return "", unread
		case gitBinary(text):
			return "", noDiffBinary
		case len(text) > maxRebuildBytes:
			return "", "too large for a diff"
		}
		return text, ""
	}
	newText, why := read(f.Filename, head)
	if why != "" {
		return "", 0, 0, why
	}
	oldText := ""
	if f.Status != "added" {
		name := f.Filename
		if f.PreviousFilename != "" {
			name = f.PreviousFilename
		}
		if oldText, why = read(name, mergeBase); why != "" {
			return "", 0, 0, why
		}
	}
	patch, added, removed = diff.Unified(oldText, newText, patchContext)
	if patch == "" {
		return "", 0, 0, noDiffUnchanged
	}
	return patch, added, removed, ""
}

// gitBinary reports whether text looks like a binary file as git decides:
// a NUL byte in its first 8000 bytes. Unlike isBinary (a NUL anywhere, for
// the size-capped files the model reads through its tools), it allows a
// NUL further in, as git's own diff of the file would.
func gitBinary(text string) bool {
	return strings.IndexByte(text[:min(len(text), 8000)], 0) >= 0
}
