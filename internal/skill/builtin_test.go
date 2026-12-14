package skill

import (
	"os"
	"path/filepath"
	"slices"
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

// Each kind of file the built-in skill's language guides say they cover gets
// that guide, as the skill's own detector routes it.
func TestBuiltinLanguageGuidesReachTheirFiles(t *testing.T) {
	cases := map[string]string{
		"CLAUDE.md":                       "instructions.md",
		"docs/AGENTS.md":                  "instructions.md",
		"skills/review/SKILL.md":          "instructions.md",
		".claude/commands/ship.md":        "instructions.md",
		".cursor/rules/style.mdc":         "instructions.md",
		".github/copilot-instructions.md": "instructions.md",
		"api/service.proto":               "schemas.md",
		"schema.graphql":                  "schemas.md",
		"prisma/schema.prisma":            "schemas.md",
		"composer.json":                   "php.md",
		"src/Main.scala":                  "java-kotlin.md",
		"build.gradle":                    "java-kotlin.md",
		"ios/View.m":                      "c-cpp.md",
		"Makefile":                        "c-cpp.md",
		"infra/main.tf.json":              "infrastructure.md",
		"flake.nix":                       "infrastructure.md",
	}
	sk := Default()
	for file, guide := range cases {
		_, sent, _ := sk.Prompt([]string{file}, 0)
		if !slices.Contains(sent, "references/languages/"+guide) {
			t.Errorf("%s: sent %v, want %s", file, sent, guide)
		}
	}
	// Plain docs aren't instructions.
	if _, sent, _ := sk.Prompt([]string{"docs/guide.md"}, 0); slices.Contains(sent, "references/languages/instructions.md") {
		t.Error("docs/guide.md got the instructions guide")
	}
}

// A failed install leaves no SKILL.md, so the folder isn't taken for an
// installed skill and the next save installs the references again.
func TestInstallBuiltinFailureLeavesNoSkillFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "references"), []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := InstallBuiltin(dir); err == nil {
		t.Fatal("install succeeded with a file where references/ goes")
	}
	if HasSkillFile(dir) {
		t.Error("a failed install left SKILL.md behind")
	}
	if err := os.Remove(filepath.Join(dir, "references")); err != nil {
		t.Fatal(err)
	}
	if err := InstallBuiltin(dir); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if s, err := Load(dir); err != nil || len(s.References) != len(Default().References) {
		t.Errorf("after the retry: %v, %d references", err, len(s.References))
	}
}
