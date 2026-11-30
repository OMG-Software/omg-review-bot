package bot

import (
	"regexp"
	"strings"
)

// compileGlobs turns gitignore-style patterns into regexps:
//
//	*.lock      any file ending in .lock, in any directory
//	vendor/     anything under a "vendor" directory anywhere
//	docs/*.md   anchored at the repo root because it contains a slash
//	**/gen/**   "**" matches across directories
//	*.{md,mdx}  either alternative (they may nest)
func compileGlobs(patterns []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range patterns {
		if re := globToRegexp(p); re != nil {
			out = append(out, re)
		}
	}
	return out
}

func globToRegexp(p string) *regexp.Regexp {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" || strings.HasPrefix(p, "#") {
		return nil
	}
	dirOnly := strings.HasSuffix(p, "/")
	p = strings.TrimSuffix(p, "/")
	anchored := strings.Contains(p, "/")
	p = strings.TrimPrefix(p, "/")

	var sb strings.Builder
	sb.WriteString("^")
	if !anchored || strings.HasPrefix(p, "**/") {
		sb.WriteString("(?:.*/)?")
		p = strings.TrimPrefix(p, "**/")
	}
	sb.WriteString(globBody(p))
	if dirOnly {
		sb.WriteString("/.*")
	}
	sb.WriteString("$")
	re, err := regexp.Compile(sb.String())
	if err != nil {
		return nil
	}
	return re
}

// globBody turns the text of a glob into regexp source (no anchors).
func globBody(p string) string {
	var sb strings.Builder
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					sb.WriteString("(?:.*/)?")
					i += 2
				} else {
					sb.WriteString(".*")
					i++
				}
			} else {
				sb.WriteString("[^/]*")
			}
		case '?':
			sb.WriteString("[^/]")
		case '{':
			// {a,b} is either a or b, and may nest. Braces with no comma, or
			// never closed, are just characters.
			if end, alts := braceAlternatives(p[i:]); alts != nil {
				for k, a := range alts {
					alts[k] = globBody(a)
				}
				sb.WriteString("(?:" + strings.Join(alts, "|") + ")")
				i += end
				continue
			}
			sb.WriteString(regexp.QuoteMeta("{"))
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return sb.String()
}

// braceAlternatives reads the "{a,b,c}" that s starts with: the index of its
// closing brace and the alternatives between the commas that aren't inside a
// nested brace. nil alternatives: s doesn't start a brace group with a comma
// that closes.
func braceAlternatives(s string) (end int, alts []string) {
	depth, start := 0, 1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case ',':
			if depth == 1 {
				alts = append(alts, s[start:i])
				start = i + 1
			}
		case '}':
			depth--
			if depth == 0 {
				if len(alts) == 0 {
					return 0, nil
				}
				return i, append(alts, s[start:i])
			}
		}
	}
	return 0, nil
}

func matchAny(res []*regexp.Regexp, path string) bool {
	for _, re := range res {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}
