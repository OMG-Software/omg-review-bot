package skill

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultIsEmbeddedSkill(t *testing.T) {
	s := Default()
	if !s.Builtin || s.Name != "code-change-review-bot" || !strings.HasPrefix(s.Body, "# Code Change Review (bot)") {
		t.Fatalf("default skill = %q (builtin %v), body starts %q", s.Name, s.Builtin, s.Body[:min(40, len(s.Body))])
	}
	paths := map[string]bool{}
	for _, r := range s.References {
		paths[r.Path] = true
		if strings.TrimSpace(r.Content) == "" {
			t.Errorf("reference %s is empty", r.Path)
		}
	}
	for _, want := range []string{"references/review-angles.md", "references/reporting.md", "references/verification.md",
		"references/languages/go.md", "references/axes/web.md"} {
		if !paths[want] {
			t.Errorf("built-in skill lacks %s", want)
		}
	}
	if !strings.HasPrefix(DefaultText(), "---\nname: code-change-review-bot\n") {
		t.Errorf("DefaultText starts %q", DefaultText()[:min(40, len(DefaultText()))])
	}
	// Each call is its own copy.
	s.References = s.References[:0]
	if len(Default().References) == 0 {
		t.Error("changing one Default() changed the next")
	}
}

func TestBuiltinSource(t *testing.T) {
	src := BuiltinSource()
	if src.Repository != "https://github.com/OMG-Software/skills" || src.Path != "code-change-review-bot-skill/skill/code-change-review-bot" || len(src.Commit) < 40 {
		t.Fatalf("source = %+v", src)
	}
	if want := src.Repository + "/tree/" + src.Commit + "/" + src.Path; src.URL() != want {
		t.Errorf("URL = %q, want %q", src.URL(), want)
	}
	if len(src.ShortCommit()) != 12 {
		t.Errorf("short commit = %q", src.ShortCommit())
	}
}

func TestInstallBuiltin(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skill")
	if err := os.MkdirAll(filepath.Join(dir, "references"), 0o755); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(dir, "references", "reporting.md")
	if err := os.WriteFile(mine, []byte("my reporting rules"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := InstallBuiltin(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(mine); string(b) != "my reporting rules" {
		t.Errorf("an existing file was overwritten: %q", b)
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Builtin || s.Name != "code-change-review-bot" || len(s.References) != len(Default().References) {
		t.Errorf("installed copy = %q with %d references, want %d", s.Name, len(s.References), len(Default().References))
	}
}

func TestLoadErrorsNameTheFolder(t *testing.T) {
	empty := t.TempDir()
	if _, err := Load(empty); err == nil || err.Error() != "no SKILL.md in "+empty {
		t.Errorf("empty folder: %v", err)
	}
	missing := filepath.Join(empty, "nope")
	if _, err := Load(missing); err == nil || !strings.Contains(err.Error(), missing) || !os.IsNotExist(err) {
		t.Errorf("missing folder: %v", err)
	}
}
