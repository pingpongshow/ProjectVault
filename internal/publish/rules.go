// Package publish builds the public copy of a project's history and pushes it
// to GitHub: the same private history always gives the same public commits, so
// GitHub only ever gets fast-forward pushes.
package publish

import (
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// RulesFile is the per-project file with the public rules. It is never public.
const RulesFile = ".projectvault.toml"

// AllowFile lists check findings the owner allowed, one key per line. It is
// never public.
const AllowFile = ".projectvault-allow"

// Rules are the contents of RulesFile.
type Rules struct {
	Public struct {
		GitHub string   `toml:"github"`
		Branch string   `toml:"branch"`
		Never  []string `toml:"never"`
		Allow  []string `toml:"allow"` // "<blob or commit sha>:<kind>" findings the owner allowed
	} `toml:"public"`
}

// AlwaysNever is applied before a project's own rules. A project can bring a
// file back with "!name". Examples and templates (.env.example) are public
// unless a project's own rules say otherwise.
var AlwaysNever = []string{".env", ".env.*", "*.key", "id_rsa", "id_rsa.*", "id_ed25519", "id_ed25519.*", "id_ecdsa", "id_ecdsa.*",
	"!*.example", "!*.sample", "!*.template"}

// exampleFile is a file name that holds defaults, not secrets.
var exampleFile = regexp.MustCompile(`(?i)\.(example|sample|template)$`)

// ParseRules reads RulesFile's text.
func ParseRules(b []byte) (*Rules, error) {
	var r Rules
	if len(b) > 0 {
		if _, err := toml.Decode(string(b), &r); err != nil {
			return nil, err
		}
	}
	if r.Public.Branch == "" {
		r.Public.Branch = "main"
	}
	return &r, nil
}

// Matcher decides which paths never go public.
type Matcher struct {
	pats  []pattern
	owner *Matcher // the project's own rules alone
}

type pattern struct {
	re      *regexp.Regexp
	neg     bool
	dirOnly bool
}

// NewMatcher compiles gitignore-style patterns: AlwaysNever, then the given ones.
func NewMatcher(never []string) *Matcher {
	m := compileAll(append(append([]string{}, AlwaysNever...), never...))
	m.owner = compileAll(never)
	return m
}

func compileAll(pats []string) *Matcher {
	m := &Matcher{}
	for _, p := range pats {
		if pat, ok := compile(p); ok {
			m.pats = append(m.pats, pat)
		}
	}
	return m
}

// ByDefaultOnly reports whether path is private only because of AlwaysNever,
// not because of the project's own rules.
func (m *Matcher) ByDefaultOnly(path string) bool {
	return m.owner != nil && m.Private(path) && !m.owner.Private(path) && path != RulesFile && path != AllowFile
}

func compile(p string) (pattern, bool) {
	p = strings.TrimRight(p, " \t\r")
	if p == "" || strings.HasPrefix(p, "#") {
		return pattern{}, false
	}
	var pat pattern
	if strings.HasPrefix(p, "!") {
		pat.neg = true
		p = p[1:]
	}
	if strings.HasSuffix(p, "/") {
		pat.dirOnly = true
		p = strings.TrimRight(p, "/")
	}
	if p == "" {
		return pattern{}, false
	}
	anchored := strings.Contains(p, "/")
	p = strings.TrimPrefix(p, "/")
	var b strings.Builder
	b.WriteString("^")
	if !anchored {
		b.WriteString("(?:.*/)?")
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "/**") && i+3 == len(p):
			b.WriteString("/.*")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			j := strings.IndexByte(p[i:], ']')
			if j < 0 {
				b.WriteString(`\[`)
				continue
			}
			cls := p[i+1 : i+j]
			if strings.HasPrefix(cls, "!") {
				cls = "^" + cls[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(cls, `\`, `\\`) + "]")
			i += j
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return pattern{}, false
	}
	pat.re = re
	return pat, true
}

// Private reports whether a file path (slash-separated, from the project's top)
// never goes public. A folder that matches takes everything in it along.
func (m *Matcher) Private(path string) bool {
	if path == RulesFile || path == AllowFile {
		return true
	}
	parts := strings.Split(path, "/")
	for i := 1; i <= len(parts); i++ {
		sub := strings.Join(parts[:i], "/")
		isDir := i < len(parts)
		res := false
		for _, p := range m.pats {
			if p.dirOnly && !isDir {
				continue
			}
			if p.re.MatchString(sub) {
				res = !p.neg
			}
		}
		if res {
			return true
		}
	}
	return false
}

// RuleHits lists the paths one rule matches (a "!" rule: the paths it would
// make public again), for showing what a rule does before it is saved.
func RuleHits(rule string, paths []string) (hits []string, negated, valid bool) {
	pat, ok := compile(rule)
	if !ok {
		return nil, false, false
	}
	pat.neg = false
	m := &Matcher{pats: []pattern{pat}}
	for _, p := range paths {
		if p == RulesFile || p == AllowFile {
			continue
		}
		if m.Private(p) {
			hits = append(hits, p)
		}
	}
	return hits, strings.HasPrefix(strings.TrimSpace(rule), "!"), true
}
