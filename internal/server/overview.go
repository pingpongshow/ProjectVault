package server

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/store"
)

// ---- GitHub state of a project, from its history and the daily job

type ghState struct {
	URL         string
	Found       bool
	Private     bool
	Err         string
	CheckedAt   time.Time
	Published   bool      // something was ever pushed from here
	Unpublished int       // commits on the branch since the last push
	PublishedAt time.Time // last push (this server's record, or the public commit's time)
}

func (s *Server) githubState(r gitx.Repo, m store.Meta) ghState {
	g := ghState{Found: m.GitHub.Found, Private: m.GitHub.Private, Err: m.GitHub.Err, CheckedAt: m.GitHub.At}
	g.URL, _ = githubRepo(r)
	if g.URL == "" {
		return g
	}
	if m.GitHub.Repo != g.URL {
		g.Found, g.Private, g.Err, g.CheckedAt = false, false, "", time.Time{}
	}
	head, _ := r.Head()
	pushed := r.Config("projectvault.pushed")
	g.Published = pushed != ""
	g.PublishedAt = m.PublishedAt
	if g.PublishedAt.IsZero() && pushed != "" {
		if t, err := r.Line("log", "-1", "--format=%ct", pushed); err == nil {
			n, _ := strconv.ParseInt(t, 10, 64)
			g.PublishedAt = time.Unix(n, 0)
		}
	}
	if head == "" {
		return g
	}
	last := ""
	if all, err := r.Line("config", "--get-all", "projectvault.pushedPrivate"); err == nil && all != "" {
		ls := strings.Split(all, "\n")
		last = ls[len(ls)-1]
	}
	rng := []string{"rev-list", "--count", head}
	if last != "" {
		rng = append(rng, "^"+last)
	}
	if n, err := r.Line(rng...); err == nil {
		g.Unpublished, _ = strconv.Atoi(n)
	}
	return g
}

// ---- overview

type overviewData struct {
	Meta       store.Meta
	Status     string
	Statuses   []string
	Comments   []store.Comment
	Readme     template.HTML
	ReadmeName string
	ReadmeText string // a README that isn't Markdown
	Head       string
	Branch     string
	Commits    int
	Files      int
	Private    int
	Branches   int
	LastTime   int64
	LastLine   string
	Changed    int
	Checkouts  []store.Checkout
	GitHub     ghState
	Running    bool
}

func (s *Server) overviewPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	st, err := s.V.ProjectStatus(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	m := s.Store.MetaOf(name)
	d := overviewData{Meta: m, Status: m.StatusOf(), Statuses: store.Statuses, Comments: s.Store.Comments(name),
		Head: st.Head, Branch: st.Branch, LastTime: st.LastTime, LastLine: st.LastLine, Changed: len(st.Changed),
		Checkouts: s.openCheckouts(name), Running: Running()}
	d.GitHub = s.githubState(repo, m)
	if refs, _ := repo.Line("for-each-ref", "--format=x", "refs/heads/"); refs != "" {
		d.Branches = len(strings.Split(refs, "\n"))
	}
	if st.Head != "" {
		if n, err := repo.Line("rev-list", "--count", st.Head); err == nil {
			d.Commits, _ = strconv.Atoi(n)
		}
		mt, _ := publish.MatcherAt(repo, st.Head)
		out, _ := repo.Run(nil, "ls-tree", "-r", "-z", "--name-only", st.Head)
		for _, p := range strings.Split(string(out), "\x00") {
			if p == "" {
				continue
			}
			d.Files++
			if mt != nil && mt.Private(p) {
				d.Private++
			}
		}
		top, _ := repo.Line("ls-tree", "--name-only", st.Head)
		var readme string
		for _, f := range strings.Split(top, "\n") {
			lf := strings.ToLower(f)
			if lf == "readme.md" || lf == "readme.markdown" {
				readme = f
				break
			}
			if readme == "" && (lf == "readme" || lf == "readme.txt" || lf == "readme.rst") {
				readme = f
			}
		}
		if readme != "" {
			if b, err := repo.Run(nil, "cat-file", "blob", st.Head+":"+readme); err == nil && len(b) < 1<<20 {
				d.ReadmeName = readme
				if isMarkdown(readme) {
					d.Readme = renderMarkdown(name, st.Branch, readme, b)
				} else {
					d.ReadmeText = string(b)
				}
			}
		}
	}
	s.render(w, "overview", page{Title: name, Project: name, Tab: "overview", Data: d, Flash: r.URL.Query().Get("flash")})
}

func (s *Server) infoPost(w http.ResponseWriter, r *http.Request) {
	_, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	to := "/p/" + url.PathEscape(name)
	if err := s.Store.SetInfo(name, r.FormValue("description"), r.FormValue("status")); err != nil {
		back(w, r, to, "Not saved: "+err.Error())
		return
	}
	back(w, r, to, "Saved.")
}

func (s *Server) checkNow(w http.ResponseWriter, r *http.Request) {
	_, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	s.CheckProject(r.Context(), name)
	m := s.Store.MetaOf(name)
	msg := "Checked: the history is whole."
	if !m.Health.OK {
		msg = "Checked: problem found: " + m.Health.Msg
	}
	back(w, r, "/p/"+url.PathEscape(name), msg)
}

// ---- comments: edit and pin

func (s *Server) commentPost(w http.ResponseWriter, r *http.Request) {
	_, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	var err error
	switch r.PathValue("what") {
	case "edit":
		err = s.Store.EditComment(name, id, r.FormValue("text"))
	case "pin":
		err = s.Store.PinComment(name, id, true)
	case "unpin":
		err = s.Store.PinComment(name, id, false)
	case "delete":
		err = s.Store.DeleteComment(name, id)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		back(w, r, "/p/"+url.PathEscape(name), err.Error())
		return
	}
	http.Redirect(w, r, "/p/"+url.PathEscape(name)+"#comments", http.StatusSeeOther)
}

var urlRE = regexp.MustCompile(`https?://[^\s<>"']+[^\s<>"'.,;:!?)\]]`)

// linkify escapes text and makes web addresses in it links.
func linkify(s string) template.HTML {
	var b strings.Builder
	last := 0
	for _, m := range urlRE.FindAllStringIndex(s, -1) {
		b.WriteString(html.EscapeString(s[last:m[0]]))
		u := s[m[0]:m[1]]
		b.WriteString(`<a href="` + html.EscapeString(u) + `" rel="noopener noreferrer" target="_blank">` + html.EscapeString(u) + `</a>`)
		last = m[1]
	}
	b.WriteString(html.EscapeString(s[last:]))
	return template.HTML(b.String())
}

// ---- images, shown in pages

func (s *Server) imageFile(w http.ResponseWriter, r *http.Request) {
	repo, _, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	rev, p := r.PathValue("rev"), r.PathValue("path")
	ct := imageType(p)
	if !validRev(rev) || strings.Contains(p, "..") || ct == "" {
		http.NotFound(w, r)
		return
	}
	b, err := repo.Run(nil, "cat-file", "blob", rev+":"+p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	// An SVG opened on its own must not run anything.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=300")
	_, _ = w.Write(b)
}

// ---- search

type searchHit struct {
	Project string
	Kind    string // name, description, comment, file, text
	Path    string
	Line    int
	Text    string
}

type searchData struct {
	Q    string
	Hits []searchHit
	Cut  bool
}

func (s *Server) searchPage(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	d := searchData{Q: q}
	if len(q) >= 2 {
		d.Hits, d.Cut = s.search(r.Context(), q, 300)
	}
	s.render(w, "search", page{Title: "Search", Data: d})
}

func (s *Server) search(ctx context.Context, q string, limit int) ([]searchHit, bool) {
	names, _ := s.V.Names()
	lq := strings.ToLower(q)
	var hits []searchHit
	add := func(h searchHit) bool {
		if len(hits) >= limit {
			return false
		}
		hits = append(hits, h)
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for _, n := range names {
		if strings.Contains(strings.ToLower(n), lq) {
			add(searchHit{Project: n, Kind: "name"})
		}
		m := s.Store.MetaOf(n)
		if strings.Contains(strings.ToLower(m.Description), lq) {
			add(searchHit{Project: n, Kind: "description", Text: m.Description})
		}
		for _, c := range s.Store.Comments(n) {
			if strings.Contains(strings.ToLower(c.Text), lq) {
				add(searchHit{Project: n, Kind: "comment", Text: c.Text})
			}
		}
	}
	for _, n := range names {
		if ctx.Err() != nil || len(hits) >= limit {
			return hits, true
		}
		r, err := s.V.Repo(n)
		if err != nil {
			continue
		}
		head, _ := r.Head()
		if head == "" {
			continue
		}
		if out, err := r.RunCtx(ctx, nil, "ls-tree", "-r", "-z", "--name-only", head); err == nil {
			k := 0
			for _, p := range strings.Split(string(out), "\x00") {
				if p != "" && strings.Contains(strings.ToLower(path.Base(p)), lq) && k < 20 {
					k++
					add(searchHit{Project: n, Kind: "file", Path: p})
				}
			}
		}
		out, _ := r.RunCtx(ctx, nil, "grep", "-I", "-i", "-n", "-F", "-z", "--max-count=3", "-e", q, head, "--")
		k := 0
		for _, rec := range strings.Split(string(out), "\n") {
			// head:path\0line\0text
			f := strings.SplitN(rec, "\x00", 3)
			if len(f) < 3 || k >= 30 {
				continue
			}
			k++
			ln, _ := strconv.Atoi(f[1])
			t := strings.TrimSpace(f[2])
			if len(t) > 200 {
				t = t[:200] + "…"
			}
			add(searchHit{Project: n, Kind: "text", Path: strings.TrimPrefix(f[0], head+":"), Line: ln, Text: t})
		}
	}
	return hits, len(hits) >= limit
}

// ---- rules preview: what each rule matches, before it is saved

type rulePreview struct {
	Error   string     `json:"error,omitempty"`
	Total   int        `json:"total"`
	Private int        `json:"private"`
	Rules   []ruleHits `json:"rules"`
	Changes []string   `json:"changes"` // "+ path" newly private, "- path" newly public
}

type ruleHits struct {
	Rule    string   `json:"rule"`
	Negated bool     `json:"negated"`
	Valid   bool     `json:"valid"`
	Count   int      `json:"count"`
	Sample  []string `json:"sample"`
}

func (s *Server) rulesPreview(w http.ResponseWriter, r *http.Request) {
	repo, _, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	text := strings.ReplaceAll(r.FormValue("rules"), "\r\n", "\n")
	out := rulePreview{Rules: []ruleHits{}, Changes: []string{}}
	rules, err := publish.ParseRules([]byte(text))
	if err != nil {
		out.Error = err.Error()
		writeJSON(w, http.StatusOK, out)
		return
	}
	var paths []string
	head, _ := repo.Head()
	if head != "" {
		b, _ := repo.Run(nil, "ls-tree", "-r", "-z", "--name-only", head)
		for _, p := range strings.Split(string(b), "\x00") {
			if p != "" {
				paths = append(paths, p)
			}
		}
	}
	out.Total = len(paths)
	now := publish.NewMatcher(rules.Public.Never)
	var was *publish.Matcher
	if head != "" {
		was, _ = publish.MatcherAt(repo, head)
	}
	for _, p := range paths {
		pn := now.Private(p)
		if pn {
			out.Private++
		}
		if was != nil && len(out.Changes) < 200 {
			if pw := was.Private(p); pn && !pw {
				out.Changes = append(out.Changes, "+ "+p)
			} else if !pn && pw {
				out.Changes = append(out.Changes, "- "+p)
			}
		}
	}
	for _, rule := range rules.Public.Never {
		hits, neg, valid := publish.RuleHits(rule, paths)
		h := ruleHits{Rule: rule, Negated: neg, Valid: valid, Count: len(hits), Sample: hits}
		if len(h.Sample) > 8 {
			h.Sample = h.Sample[:8]
		}
		if h.Sample == nil {
			h.Sample = []string{}
		}
		out.Rules = append(out.Rules, h)
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- checks and backup, under Settings

func (s *Server) checksPost(w http.ResponseWriter, r *http.Request, what string) {
	switch what {
	case "backup":
		dir := strings.TrimSpace(r.FormValue("dir"))
		if dir != "" && !path.IsAbs(dir) {
			back(w, r, "/settings#checks", "The backup folder must be a full path inside the container, such as /backup.")
			return
		}
		_ = s.Store.Update(func(st *store.State) error { st.Backup.Dir = dir; return nil })
		if dir == "" {
			back(w, r, "/settings#checks", "Backups turned off.")
			return
		}
		back(w, r, "/settings#checks", "Backup folder saved. The copy is made with the daily checks, or now with Run now.")
	case "run":
		if Running() {
			back(w, r, "/settings#checks", "The checks are running already.")
			return
		}
		go s.RunChecks(context.Background())
		back(w, r, "/settings#checks", "Started. Sizes, checks, GitHub state and the backup update as each project is done; reload to see.")
	}
}

type healthRow struct {
	Name string
	Meta store.Meta
}

// ---- helpers for templates

func sizeShort(n int64) string {
	switch {
	case n <= 0:
		return ""
	case n < 1<<20:
		return fmt.Sprintf("%d KB", (n+1023)>>10)
	case n < 1<<30:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

