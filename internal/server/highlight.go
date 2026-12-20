package server

import (
	"html"
	"html/template"
	"path"
	"strings"
	"unicode"
)

// A small highlighter for showing files: comments, strings, numbers and
// keywords, by the file's kind. Everything is escaped; only <span>s are added.

type lang struct {
	line       []string // line comment starts
	blockOpen  string
	blockClose string
	quotes     string
	keywords   map[string]bool
	markup     bool // <tags>
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

var cLike = words(`break case catch class const continue default defer do else enum export extends false final finally for func function go goto if implements import in interface let match mod mut namespace new nil null package private protected pub public return select self static struct super switch this throw throws true try type typedef union use var void while yield async await fn impl trait where let guard extension protocol override init deinit lazy weak inout readonly abstract sealed object val when fun internal open operator data int char float double long short unsigned signed bool boolean string byte uint8_t uint16_t uint32_t uint64_t int8_t int16_t int32_t int64_t size_t auto volatile register extern sizeof include define ifdef ifndef endif pragma template typename virtual delete friend using constexpr nullptr chan map range fallthrough undefined typeof instanceof`)
var scriptLike = words(`and as assert async await break class continue def del elif else except False finally for from global if import in is lambda None nonlocal not or pass raise return True try while with yield then fi do done case esac function local export echo exit in begin end elsif unless until module require puts nil self true false`)
var sqlLike = words(`select from where insert into values update set delete create table drop alter index join left right inner outer on group by order having limit and or not null primary key foreign references as distinct union all local function end then if else elseif return for while do repeat until nil true false`)

var (
	langC      = &lang{line: []string{"//"}, blockOpen: "/*", blockClose: "*/", quotes: "\"'`", keywords: cLike}
	langScript = &lang{line: []string{"#"}, quotes: "\"'`", keywords: scriptLike}
	langSQL    = &lang{line: []string{"--"}, blockOpen: "/*", blockClose: "*/", quotes: "\"'", keywords: sqlLike}
	langCSS    = &lang{blockOpen: "/*", blockClose: "*/", quotes: "\"'"}
	langJSON   = &lang{quotes: "\"", keywords: words("true false null")}
	langMarkup = &lang{blockOpen: "<!--", blockClose: "-->", quotes: "\"'", markup: true}
	langINI    = &lang{line: []string{"#", ";"}, quotes: "\"'", keywords: words("true false yes no on off")}
)

var langByExt = map[string]*lang{}

func init() {
	for _, e := range strings.Fields("go c h cc cpp cxx hpp hh m mm swift java js mjs cjs ts jsx tsx rs kt kts cs scala dart groovy gradle ino pde proto php zig v sv vhd") {
		langByExt[e] = langC
	}
	for _, e := range strings.Fields("py pyw sh bash zsh fish rb pl pm r ps1 mk cmake nix tcl awk dockerfile makefile yaml yml") {
		langByExt[e] = langScript
	}
	for _, e := range strings.Fields("sql lua hs elm") {
		langByExt[e] = langSQL
	}
	for _, e := range strings.Fields("css scss less") {
		langByExt[e] = langCSS
	}
	for _, e := range strings.Fields("json jsonc geojson") {
		langByExt[e] = langJSON
	}
	for _, e := range strings.Fields("html htm xml svg plist xib storyboard vue") {
		langByExt[e] = langMarkup
	}
	for _, e := range strings.Fields("toml ini cfg conf properties env gitignore gitattributes") {
		langByExt[e] = langINI
	}
}

func langFor(name string) *lang {
	base := strings.ToLower(path.Base(name))
	switch base {
	case "makefile", "dockerfile", "gnumakefile", "cmakelists.txt", "podfile", "gemfile", "rakefile", "vagrantfile":
		return langScript
	case ".gitignore", ".gitattributes", ".dockerignore", ".editorconfig", ".projectvault.toml":
		return langINI
	}
	ext := strings.TrimPrefix(path.Ext(base), ".")
	return langByExt[ext]
}

// highlight returns text as numbered lines with highlighting where the
// file's kind is known.
func highlight(name, text string) template.HTML {
	l := langFor(name)
	if len(text) > 512<<10 {
		l = nil
	}
	var b strings.Builder
	inBlock := false
	text = strings.TrimSuffix(text, "\n")
	for _, ln := range strings.Split(text, "\n") {
		b.WriteString(`<span class="ln">`)
		if l == nil {
			b.WriteString(html.EscapeString(ln))
		} else {
			inBlock = l.line1(&b, strings.TrimSuffix(ln, "\r"), inBlock)
		}
		b.WriteString("</span>\n")
	}
	return template.HTML(b.String())
}

func span(b *strings.Builder, class, s string) {
	if s == "" {
		return
	}
	b.WriteString(`<span class="` + class + `">` + html.EscapeString(s) + `</span>`)
}

// line1 highlights one line; inBlock says a block comment is open.
func (l *lang) line1(b *strings.Builder, s string, inBlock bool) bool {
	i := 0
	if inBlock {
		j := strings.Index(s, l.blockClose)
		if j < 0 {
			span(b, "c", s)
			return true
		}
		span(b, "c", s[:j+len(l.blockClose)])
		i = j + len(l.blockClose)
	}
	plain := func(t string) { b.WriteString(html.EscapeString(t)) }
	for i < len(s) {
		rest := s[i:]
		if l.blockOpen != "" && strings.HasPrefix(rest, l.blockOpen) {
			j := strings.Index(rest[len(l.blockOpen):], l.blockClose)
			if j < 0 {
				span(b, "c", rest)
				return true
			}
			end := len(l.blockOpen) + j + len(l.blockClose)
			span(b, "c", rest[:end])
			i += end
			continue
		}
		lineComment := false
		for _, lc := range l.line {
			if strings.HasPrefix(rest, lc) && (lc != "#" || i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
				lineComment = true
			}
		}
		if lineComment {
			span(b, "c", rest)
			return false
		}
		c := s[i]
		if strings.IndexByte(l.quotes, c) >= 0 && !(l.markup && c == '\'' && !inTag(s, i)) {
			j := i + 1
			for j < len(s) && s[j] != c {
				if s[j] == '\\' {
					j++
				}
				j++
			}
			if j >= len(s) {
				j = len(s) - 1
			}
			span(b, "s", s[i:j+1])
			i = j + 1
			continue
		}
		if l.markup && c == '<' {
			j := i + 1
			for j < len(s) && (s[j] == '/' || s[j] == '?' || s[j] == '!' || isWord(rune(s[j])) || s[j] == ':' || s[j] == '-') {
				j++
			}
			span(b, "k", s[i:j])
			i = j
			continue
		}
		if c >= '0' && c <= '9' && (i == 0 || !isWord(rune(s[i-1]))) {
			j := i
			for j < len(s) && (isWord(rune(s[j])) || s[j] == '.') {
				j++
			}
			span(b, "n", s[i:j])
			i = j
			continue
		}
		if isWord(rune(c)) {
			j := i
			for j < len(s) && isWord(rune(s[j])) {
				j++
			}
			w := s[i:j]
			if l.keywords[w] {
				span(b, "k", w)
			} else {
				plain(w)
			}
			i = j
			continue
		}
		plain(string(c))
		i++
	}
	return false
}

func inTag(s string, i int) bool {
	return strings.LastIndexByte(s[:i], '<') > strings.LastIndexByte(s[:i], '>')
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || r >= 0x80 }
