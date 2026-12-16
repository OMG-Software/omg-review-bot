package skill

import (
	"path"
	"slices"
	"strings"
	"unicode"
)

// Reference files inside a folder with one of these names are language
// specific: they are only sent to the model when the PR touches that language.
var langDirs = map[string]bool{"languages": true, "language": true, "langs": true, "lang": true}

// IsLanguageRef reports whether a reference file (slash path relative to the
// skill root) lives under a languages/ folder.
func IsLanguageRef(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	for _, d := range parts[:len(parts)-1] {
		if langDirs[d] {
			return true
		}
	}
	return false
}

// IsAxisRef reports whether a reference file lives under an axes/ folder:
// checks that apply only to some kinds of code (web requests, caches, money,
// ...). They are always sent, but after the general and language references.
func IsAxisRef(p string) bool {
	parts := strings.Split(strings.ToLower(p), "/")
	return slices.Contains(parts[:len(parts)-1], "axes")
}

var (
	infra = []string{"infrastructure", "infra", "iac"}

	extTokens = map[string][]string{
		".c": {"c", "cpp"}, ".h": {"c", "cpp"},
		".cc": {"cpp", "c"}, ".cpp": {"cpp", "c"}, ".cxx": {"cpp", "c"}, ".c++": {"cpp", "c"},
		".hpp": {"cpp", "c"}, ".hh": {"cpp", "c"}, ".hxx": {"cpp", "c"}, ".ipp": {"cpp", "c"}, ".inl": {"cpp", "c"}, ".cppm": {"cpp", "c"},
		".cs": {"csharp", "cs", "dotnet"}, ".csx": {"csharp", "cs", "dotnet"}, ".csproj": {"csharp", "dotnet"},
		".sln": {"csharp", "dotnet"}, ".razor": {"csharp", "dotnet"}, ".cshtml": {"csharp", "dotnet"},
		".fs": {"fsharp", "dotnet"}, ".vb": {"vb", "dotnet"},
		".go":   {"go", "golang"},
		".java": {"java"}, ".kt": {"kotlin", "kt"}, ".kts": {"kotlin", "kt"}, ".gradle": {"java", "kotlin", "gradle"},
		".groovy": {"groovy", "java"}, ".scala": {"scala", "java"}, ".sc": {"scala", "java"},
		".js": {"javascript", "js"}, ".mjs": {"javascript", "js"}, ".cjs": {"javascript", "js"}, ".jsx": {"javascript", "js", "react"},
		".ts": {"typescript", "ts"}, ".mts": {"typescript", "ts"}, ".cts": {"typescript", "ts"}, ".tsx": {"typescript", "ts", "react"},
		".vue": {"javascript", "typescript", "vue"}, ".svelte": {"javascript", "typescript", "svelte"},
		".php": {"php"}, ".phtml": {"php"},
		".py": {"python", "py"}, ".pyi": {"python", "py"}, ".pyw": {"python", "py"}, ".ipynb": {"python", "py"},
		".astro": {"javascript", "typescript"},
		".rb":    {"ruby", "rb"}, ".rake": {"ruby"}, ".gemspec": {"ruby"}, ".erb": {"ruby"},
		".rs": {"rust", "rs"},
		".sh": {"shell", "bash", "sh"}, ".bash": {"shell", "bash", "sh"}, ".zsh": {"shell", "zsh"}, ".ksh": {"shell"},
		".ps1": {"powershell", "shell"}, ".psm1": {"powershell", "shell"}, ".bat": {"batch", "shell"}, ".cmd": {"batch", "shell"},
		".sql": {"sql"}, ".psql": {"sql", "postgres"},
		".swift": {"swift"}, ".m": {"objc", "objective", "cpp"}, ".mm": {"objc", "objective", "cpp"},
		".dart": {"dart", "flutter"}, ".lua": {"lua"}, ".pl": {"perl"}, ".pm": {"perl"},
		".ex": {"elixir"}, ".exs": {"elixir"}, ".erl": {"erlang"}, ".hs": {"haskell"}, ".clj": {"clojure"},
		".html": {"html", "web"}, ".css": {"css", "web"}, ".scss": {"css", "web"},
		".yml": append([]string{"yaml"}, infra...), ".yaml": append([]string{"yaml"}, infra...),
		".tf": append([]string{"terraform"}, infra...), ".tfvars": append([]string{"terraform"}, infra...),
		".hcl": append([]string{"terraform", "hcl"}, infra...), ".bicep": append([]string{"bicep", "azure"}, infra...),
		".dockerfile": append([]string{"docker"}, infra...),
		".cmake":      {"cmake", "build"}, ".mk": {"make", "build"}, ".spec": {"rpm", "packaging"},
		".bzl": append([]string{"bazel"}, infra...), ".nix": append([]string{"nix"}, infra...),
		".proto": {"protobuf", "proto", "schemas"}, ".graphql": {"graphql", "schemas"}, ".gql": {"graphql", "schemas"},
		".graphqls": {"graphql", "schemas"}, ".prisma": {"prisma", "schemas"},
	}

	nameTokens = map[string][]string{
		"dockerfile":         append([]string{"docker"}, infra...),
		"containerfile":      append([]string{"docker"}, infra...),
		"docker-compose.yml": append([]string{"docker"}, infra...),
		"makefile":           {"make", "build", "cpp", "c"},
		"meson.build":        {"meson", "build", "cpp", "c"},
		"conanfile.txt":      {"conan", "cpp", "c"},
		"vcpkg.json":         {"vcpkg", "cpp", "c"},
		"cmakelists.txt":     {"cmake", "build", "cpp", "c"},
		"go.mod":             {"go", "golang"},
		"gemfile":            {"ruby"},
		"rakefile":           {"ruby"},
		"cargo.toml":         {"rust"},
		"package.json":       {"javascript", "typescript", "node"},
		"pom.xml":            {"java"},
		"build.gradle":       {"java", "kotlin", "gradle"},
		"settings.gradle":    {"java", "kotlin", "gradle"},
		"gradle.properties":  {"java", "kotlin", "gradle"},
		"composer.json":      {"php"},
		"composer.lock":      {"php"},
		"pyproject.toml":     {"python"},
		"requirements.txt":   {"python"},
		"jenkinsfile":        append([]string{"ci", "groovy"}, infra...),
		"vagrantfile":        append([]string{"ruby"}, infra...),
		"flake.nix":          append([]string{"nix"}, infra...),
		"flake.lock":         append([]string{"nix"}, infra...),
		"build.bazel":        append([]string{"bazel"}, infra...),
		"module.bazel":       append([]string{"bazel"}, infra...),
		"workspace.bazel":    append([]string{"bazel"}, infra...),
		".dockerignore":      append([]string{"docker"}, infra...),
		// Markdown a model follows as instructions.
		"claude.md":               {"instructions"},
		"agents.md":               {"instructions"},
		"gemini.md":               {"instructions"},
		"skill.md":                {"instructions"},
		"copilot-instructions.md": {"instructions"},
		".cursorrules":            {"instructions"},
	}
)

// LanguageTokens describes the languages of the given file paths as a set of
// lowercase tokens ("cpp", "shell", "infrastructure", ...).
func LanguageTokens(paths []string) map[string]bool {
	out := map[string]bool{}
	add := func(ts []string) {
		for _, t := range ts {
			out[t] = true
		}
	}
	for _, p := range paths {
		lp := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
		base := path.Base(lp)
		add(nameTokens[base])
		add(extTokens[path.Ext(base)])
		if strings.HasPrefix(base, "dockerfile") || strings.HasPrefix(base, "containerfile") {
			add(nameTokens["dockerfile"])
		}
		if strings.HasSuffix(base, ".tf.json") || strings.HasSuffix(base, ".tfvars.json") {
			add(extTokens[".tf"])
		}
		// Skills, agent prompts and Cursor rules are instructions wherever they're named.
		if ext := path.Ext(base); ext == ".md" || ext == ".mdc" {
			for _, k := range []string{"skills/", ".claude/", "prompts/", "agents/", ".cursor/rules/"} {
				if strings.Contains("/"+lp, "/"+k) {
					add([]string{"instructions"})
				}
			}
		}
		for _, ci := range []string{".github/workflows/", ".gitlab-ci", ".circleci/", "azure-pipelines", ".buildkite/", ".drone"} {
			if strings.Contains("/"+lp, "/"+ci) {
				add(append([]string{"ci"}, infra...))
			}
		}
		for _, k := range []string{"k8s/", "kubernetes/", "helm/", "charts/", "terraform/", "ansible/", "deploy/"} {
			if strings.Contains("/"+lp, "/"+k) {
				add(infra)
			}
		}
		// Migrations need the SQL guidance whatever language they're written in.
		for _, k := range []string{"migration/", "migrations/", "migrate/", "alembic/versions/", "flyway/", "liquibase/"} {
			if strings.Contains("/"+lp, "/"+k) {
				add([]string{"sql"})
			}
		}
	}
	return out
}

// refMatches reports whether a language reference's file name names one of
// the tokens: "references/languages/c-cpp.md" matches "c" or "cpp".
func refMatches(refPath string, tokens map[string]bool) bool {
	base := path.Base(strings.ToLower(refPath))
	stem := strings.TrimSuffix(base, path.Ext(base))
	for _, w := range strings.FieldsFunc(stem, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if tokens[w] {
			return true
		}
	}
	return false
}
