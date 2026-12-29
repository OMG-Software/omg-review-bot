// Package skill loads a review "skill": a folder containing SKILL.md (YAML
// frontmatter + markdown instructions) plus optional reference files.
package skill

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/OMG-Software/omg-review-bot/internal/textutil"
)

type File struct {
	Path    string
	Content string
}

type Skill struct {
	Name        string
	Description string
	Body        string
	References  []File
	Dir         string
	Builtin     bool
}

const (
	maxRefFile    = 256 << 10
	maxZipTotal   = 20 << 20
	skillFileName = "SKILL.md"
)

var refExts = map[string]bool{".md": true, ".markdown": true, ".txt": true}

// Load reads the skill in dir.
func Load(dir string) (*Skill, error) {
	s, err := loadFS(os.DirFS(dir))
	if err != nil {
		// os.DirFS names paths relative to dir; name the real one.
		var pe *fs.PathError
		if errors.As(err, &pe) {
			pe.Path = filepath.Join(dir, filepath.FromSlash(pe.Path))
		}
		if errors.Is(err, errNoSkillFile) {
			return nil, fmt.Errorf("no %s in %s", skillFileName, dir)
		}
		return nil, err
	}
	s.Dir = dir
	if s.Name == "" {
		s.Name = filepath.Base(dir)
	}
	return s, nil
}

var errNoSkillFile = errors.New("no " + skillFileName)

// loadFS reads the skill at the root of fsys: SKILL.md plus every reference
// file (.md, .markdown, .txt) outside hidden folders, up to maxRefFile each.
func loadFS(fsys fs.FS) (*Skill, error) {
	file, err := findSkillFile(fsys)
	if err != nil {
		return nil, err
	}
	data, err := fs.ReadFile(fsys, file)
	if err != nil {
		return nil, err
	}
	s := Parse(string(data))
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if p == file || !refExts[strings.ToLower(path.Ext(p))] {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > maxRefFile {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		s.References = append(s.References, File{Path: p, Content: normalize(string(b))})
		return nil
	})
	sort.Slice(s.References, func(i, j int) bool { return s.References[i].Path < s.References[j].Path })
	return s, nil
}

// ReadRaw returns the raw SKILL.md text in dir.
func ReadRaw(dir string) (string, error) {
	file, err := findSkillFile(os.DirFS(dir))
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(filepath.Join(dir, file))
	return string(b), err
}

// HasSkillFile reports whether dir holds a SKILL.md.
func HasSkillFile(dir string) bool {
	_, err := findSkillFile(os.DirFS(dir))
	return err == nil
}

// findSkillFile returns the name of SKILL.md at the root of fsys, matched
// case-insensitively.
func findSkillFile(fsys fs.FS) (string, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.EqualFold(e.Name(), skillFileName) {
			return e.Name(), nil
		}
	}
	return "", errNoSkillFile
}

func normalize(s string) string {
	s = strings.TrimPrefix(s, string(rune(0xFEFF))) // UTF-8 byte-order mark
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// Parse splits SKILL.md text into frontmatter fields and body.
func Parse(text string) *Skill {
	s := &Skill{}
	text = normalize(text)
	if strings.HasPrefix(text, "---\n") {
		rest := text[4:]
		if end := strings.Index(rest, "\n---"); end >= 0 {
			var meta map[string]any
			if yaml.Unmarshal([]byte(rest[:end]), &meta) == nil {
				s.Name, _ = meta["name"].(string)
				s.Description, _ = meta["description"].(string)
			}
			// Unquoted YAML treats " #" as a comment start, which truncates
			// descriptions like `... "review PR #45" ...`. Like Claude Code,
			// prefer the whole raw line for single-line plain values.
			s.Name = rawScalar(rest[:end], "name", s.Name)
			s.Description = rawScalar(rest[:end], "description", s.Description)
			after := rest[end+4:]
			if i := strings.IndexByte(after, '\n'); i >= 0 {
				after = after[i+1:]
			} else {
				after = ""
			}
			text = after
		}
	}
	s.Body = strings.TrimSpace(text)
	return s
}

// rawScalar returns the full text of a single-line, unquoted `key: value`
// frontmatter entry, or parsed when the entry is quoted, multi-line or absent.
func rawScalar(frontmatter, key, parsed string) string {
	for _, line := range strings.Split(frontmatter, "\n") {
		v, ok := strings.CutPrefix(line, key+":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" || strings.ContainsAny(v[:1], `"'|>[{`) || !strings.HasPrefix(v, parsed) {
			return parsed
		}
		return v
	}
	return parsed
}

// Prompt renders the skill as system-prompt text within maxChars.
//
// Claude-style skills load reference files on demand; a plain chat model
// can't, so references are inlined. General references are always included;
// those under a languages/ folder only when one of paths (the files being
// reviewed) is in that language. A nil paths includes every reference.
// References that don't fit the budget are skipped, filled in this order:
// general references, then the languages', then those under an axes/ folder,
// which apply only to some kinds of code and so give way first.
func (s *Skill) Prompt(paths []string, maxChars int) (text string, included []string, truncated bool) {
	var tokens map[string]bool
	if paths != nil {
		tokens = LanguageTokens(paths)
	}
	var general, langs, axes []File
	for _, r := range s.References {
		switch {
		case IsLanguageRef(r.Path):
			if tokens == nil || refMatches(r.Path, tokens) {
				langs = append(langs, r)
			}
		case IsAxisRef(r.Path):
			axes = append(axes, r)
		default:
			general = append(general, r)
		}
	}
	var sb strings.Builder
	sb.WriteString(s.Body)
	for _, r := range slices.Concat(general, langs, axes) {
		chunk := "\n\n---\n## Reference: " + r.Path + "\n\n" + strings.TrimSpace(r.Content)
		if maxChars > 0 && sb.Len()+len(chunk) > maxChars {
			truncated = true
			continue
		}
		sb.WriteString(chunk)
		included = append(included, r.Path)
	}
	out := sb.String()
	if maxChars > 0 && len(out) > maxChars {
		out = textutil.Truncate(out, maxChars) + "\n(guidelines truncated to fit the model context)"
		truncated = true
	}
	return out, included, truncated
}

func refSize(r File) int { return len(r.Content) + len(r.Path) + 20 }

// Size returns the character size of body + every reference.
func (s *Skill) Size() int {
	n := len(s.Body)
	for _, r := range s.References {
		n += refSize(r)
	}
	return n
}

// BaseSize returns the size always sent: body + non-language references.
func (s *Skill) BaseSize() int {
	n := len(s.Body)
	for _, r := range s.References {
		if !IsLanguageRef(r.Path) {
			n += refSize(r)
		}
	}
	return n
}

// RefSize is the prompt size of one reference (for display).
func (f File) Size() int { return refSize(f) }

// IsLanguage reports whether this reference is loaded per language.
func (f File) IsLanguage() bool { return IsLanguageRef(f.Path) }

// WriteSkillFile writes SKILL.md content into dir (creating it).
func WriteSkillFile(dir, content string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	target := filepath.Join(dir, skillFileName)
	if existing, err := findSkillFile(os.DirFS(dir)); err == nil {
		target = filepath.Join(dir, existing)
	}
	return os.WriteFile(target, []byte(normalize(content)), 0o644)
}

// InstallZip replaces the skill in dest with the contents of a zip archive.
// The folder containing SKILL.md becomes the skill root, and paths that would
// escape dest (zip-slip) are rejected.
func InstallZip(data []byte, dest string) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return errors.New("that file isn't a valid zip archive")
	}
	root, err := zipSkillRoot(zr.File)
	if err != nil {
		return err
	}
	dest = filepath.Clean(dest)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	// A new folder next to dest, on the same disk so the skill can be moved
	// into place. Its name is made up: one built from dest's could be a
	// folder of the user's.
	work, err := os.MkdirTemp(filepath.Dir(dest), ".prbot-skill-*")
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(work)
		}
	}()
	tmp := filepath.Join(work, "new")
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	left := int64(maxZipTotal)
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		rel := name
		if root != "." {
			if !strings.HasPrefix(name, root+"/") {
				continue
			}
			rel = name[len(root)+1:]
		}
		if rel == "" || rel == "." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) || strings.Contains(rel, ":") {
			continue
		}
		target := filepath.Join(tmp, filepath.FromSlash(rel))
		if !strings.HasPrefix(target, tmp+string(os.PathSeparator)) {
			continue
		}
		n, err := extract(f, target, left)
		if err != nil {
			return err
		}
		left -= n
	}
	if err := writeInstalled(tmp); err != nil {
		return err
	}
	keep, err = swapDir(tmp, dest, filepath.Join(work, "old"))
	return err
}

// installedName is the file in an installed skill's folder that lists the
// files the upload put there, so the next upload may replace them.
const installedName = ".prbot-installed.json"

// writeInstalled lists dir's files in its installedName.
func writeInstalled(dir string) error {
	files := [][]byte{} // as bytes (base64 in the file): a name needn't be valid UTF-8
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err == nil && rel != installedName {
			files = append(files, []byte(filepath.ToSlash(rel)))
		}
		return err
	})
	if err != nil {
		return err
	}
	j, err := json.Marshal(files)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, installedName), j, 0o644)
}

// installedFiles is what dir's installedName lists, as slash-separated paths
// in it. Without a readable list, it's empty.
func installedFiles(dir string) map[string]bool {
	out := map[string]bool{}
	var files [][]byte
	if j, err := os.ReadFile(filepath.Join(dir, installedName)); err == nil && json.Unmarshal(j, &files) == nil {
		out[installedName] = true
		for _, f := range files {
			out[string(f)] = true
		}
	}
	return out
}

// skillFileNames are the files without a reference's extension that a skill
// folder often holds.
var skillFileNames = map[string]bool{"license": true, "notice": true, "copying": true, ".ds_store": true, ".gitignore": true}

// OnlySkill reports, as an error, why InstallZip must not replace dir: it
// holds something other than a skill's SKILL.md and text files, or what an
// earlier InstallZip put there, which would be deleted. A folder that's empty or doesn't exist is fine.
func OnlySkill(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return nil // only the link is replaced, not what it leads to
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(entries) == 0 {
		return nil
	}
	const advice = "so the upload won't replace it: empty the folder, or clear Settings → Skill folder to install into the bot's own"
	if err != nil {
		return fmt.Errorf("the skill folder %s can't be read (%w), %s", dir, err, advice)
	}
	if !HasSkillFile(dir) {
		return fmt.Errorf("the skill folder %s isn't empty and has no %s, %s", dir, skillFileName, advice)
	}
	installed := installedFiles(dir)
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("the skill folder %s can't be read (%w), %s", dir, err, advice)
		}
		name := strings.ToLower(d.Name())
		if d.IsDir() || d.Type().IsRegular() && (refExts[filepath.Ext(name)] || skillFileNames[name]) {
			return nil
		}
		if rel, err := filepath.Rel(dir, p); err == nil && d.Type().IsRegular() && installed[filepath.ToSlash(rel)] {
			return nil
		}
		return fmt.Errorf("the skill folder %s holds a file that isn't part of a skill's text (%s), %s", dir, p, advice)
	})
}

// zipSkillRoot finds the skill inside an archive: the shallowest folder with a
// SKILL.md. Several at that depth means several skills, which is refused
// rather than installing one of them by chance.
func zipSkillRoot(files []*zip.File) (string, error) {
	var roots []string
	best := -1
	for _, f := range files {
		name := path.Clean(strings.ReplaceAll(f.Name, "\\", "/"))
		if f.FileInfo().IsDir() || !strings.EqualFold(path.Base(name), skillFileName) || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		d := path.Dir(name)
		depth := 0
		if d != "." {
			depth = strings.Count(d, "/") + 1
		}
		switch {
		case best < 0 || depth < best:
			best, roots = depth, []string{d}
		case depth == best:
			roots = append(roots, d)
		}
	}
	switch len(roots) {
	case 0:
		return "", fmt.Errorf("zip does not contain a %s", skillFileName)
	case 1:
		return roots[0], nil
	}
	sort.Strings(roots)
	return "", fmt.Errorf("zip contains %d skills (%s); upload a zip with just one", len(roots), strings.Join(roots, ", "))
}

var errZipTooLarge = errors.New("skill archive is larger than 20 MB uncompressed")

// extract writes f to target and returns its size. It counts the bytes that
// come out, as the size the archive states may be wrong, and fails once they
// pass left.
func extract(f *zip.File, target string, left int64) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return 0, err
	}
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	out, err := os.Create(target)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(rc, left+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if n > left {
		return n, errZipTooLarge
	}
	return n, err
}

// swapDir moves tmp to dest, and what was there to old, which the caller
// deletes. It reports whether old has to be kept instead, as the only copy
// left of the earlier skill.
func swapDir(tmp, dest, old string) (keep bool, err error) {
	replaced := false
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Rename(dest, old); err != nil {
			return false, err
		}
		replaced = true
	}
	if err := os.Rename(tmp, dest); err != nil {
		if replaced {
			if rerr := os.Rename(old, dest); rerr != nil {
				return true, fmt.Errorf("couldn't install the skill (%w), nor put the earlier one back: it's in %s", err, old)
			}
		}
		return false, err
	}
	return false, nil
}
