package skill

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// The built-in skill is a copy of code-change-review-bot, refreshed with
// builtin/update.sh; builtin/UPSTREAM records the commit it came from.
//
//go:embed builtin/code-change-review-bot builtin/UPSTREAM
var builtinFS embed.FS

const builtinRoot = "builtin/code-change-review-bot"

var builtinSkill = sync.OnceValue(func() *Skill {
	sub, err := fs.Sub(builtinFS, builtinRoot)
	if err != nil {
		panic(fmt.Sprintf("built-in skill: %v", err))
	}
	s, err := loadFS(sub)
	if err != nil {
		panic(fmt.Sprintf("built-in skill: %v", err))
	}
	s.Builtin = true
	return s
})

// Default is the skill used while none is installed: the built-in copy of
// code-change-review-bot, with its reference files.
func Default() *Skill {
	s := *builtinSkill()
	s.References = slices.Clone(s.References)
	return &s
}

// DefaultText is the built-in SKILL.md, shown as a starting point in the editor.
func DefaultText() string {
	b, err := builtinFS.ReadFile(builtinRoot + "/" + skillFileName)
	if err != nil {
		panic(fmt.Sprintf("built-in skill: %v", err))
	}
	return normalize(string(b))
}

// Source says where the built-in skill was copied from.
type Source struct {
	Repository string // e.g. https://github.com/OMG-Software/skills
	Path       string // the skill's folder in that repository
	Commit     string
}

// URL links to the skill's folder at the copied commit.
func (s Source) URL() string {
	if s.Repository == "" || s.Commit == "" {
		return s.Repository
	}
	return s.Repository + "/tree/" + s.Commit + "/" + s.Path
}

// ShortCommit is the commit's first 12 characters.
func (s Source) ShortCommit() string {
	if len(s.Commit) > 12 {
		return s.Commit[:12]
	}
	return s.Commit
}

// BuiltinSource reads builtin/UPSTREAM.
func BuiltinSource() Source {
	var src Source
	b, _ := builtinFS.ReadFile("builtin/UPSTREAM")
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "repository":
			src.Repository = v
		case "path":
			src.Path = v
		case "commit":
			src.Commit = v
		}
	}
	return src
}

// InstallBuiltin writes the built-in skill's files into dir, keeping any file
// already there. Call it before saving an edited SKILL.md into a folder that
// has none, so the edit keeps the built-in skill's reference files.
func InstallBuiltin(dir string) error {
	sub, err := fs.Sub(builtinFS, builtinRoot)
	if err != nil {
		return err
	}
	return fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(p))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := fs.ReadFile(sub, p)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := f.Write(b); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
}
