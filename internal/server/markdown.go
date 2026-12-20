package server

import (
	"bytes"
	"html/template"
	"net/url"
	"path"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// Markdown is shown rendered: GitHub's flavour, raw HTML left out (goldmark
// drops it unless told otherwise), relative links and images pointed at the
// project's files.

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

// relinker rewrites relative links in a file at dir of project at rev.
type relinker struct{ project, rev, dir string }

func (rl relinker) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			v.Destination = rl.fix(v.Destination, "files")
		case *ast.Image:
			v.Destination = rl.fix(v.Destination, "img")
		}
		return ast.WalkContinue, nil
	})
}

func (rl relinker) fix(dest []byte, kind string) []byte {
	d := string(dest)
	if d == "" || strings.HasPrefix(d, "#") || strings.HasPrefix(d, "/") || strings.Contains(d, "://") || strings.HasPrefix(d, "mailto:") {
		return dest
	}
	frag := ""
	if i := strings.IndexAny(d, "#?"); i >= 0 {
		d, frag = d[:i], d[i:]
	}
	if u, err := url.PathUnescape(d); err == nil {
		d = u
	}
	p := path.Clean(path.Join(rl.dir, d))
	if strings.HasPrefix(p, "..") {
		return dest
	}
	var segs []string
	for _, s := range strings.Split(p, "/") {
		segs = append(segs, url.PathEscape(s))
	}
	return []byte("/p/" + url.PathEscape(rl.project) + "/" + kind + "/" + url.PathEscape(rl.rev) + "/" + strings.Join(segs, "/") + frag)
}

// renderMarkdown renders a Markdown file of project at rev.
func renderMarkdown(project, rev, file string, src []byte) template.HTML {
	var buf bytes.Buffer
	ctx := parser.NewContext()
	doc := md.Parser().Parse(text.NewReader(src), parser.WithContext(ctx))
	relinker{project, rev, path.Dir(file)}.Transform(doc.(*ast.Document), text.NewReader(src), ctx)
	if err := md.Renderer().Render(&buf, src, doc); err != nil {
		return template.HTML("<pre>" + template.HTMLEscapeString(string(src)) + "</pre>")
	}
	return template.HTML(buf.String())
}

func isMarkdown(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return true
	}
	return false
}

var imageTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".bmp": "image/bmp", ".ico": "image/x-icon", ".svg": "image/svg+xml",
}

func imageType(name string) string { return imageTypes[strings.ToLower(path.Ext(name))] }
