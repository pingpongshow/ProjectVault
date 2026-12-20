package server

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

//go:embed templates/*.html static/*
var uiFiles embed.FS

var pages = map[string]*template.Template{}

// MinPassword is the shortest owner password taken.
const MinPassword = 8

var tooShort = fmt.Sprintf("Use at least %d characters, the same twice.", MinPassword)

var funcs = template.FuncMap{
	"minpw": func() int { return MinPassword },
	"short": func(s string) string {
		if len(s) > 10 {
			return s[:10]
		}
		return s
	},
	"ago": ago,
	// clip gives a comment's first line, cut to n characters, for the list.
	"clip": func(n int, s string) string {
		s, _, more := strings.Cut(strings.TrimSpace(s), "\n")
		r := []rune(strings.TrimSpace(s))
		if len(r) > n {
			return string(r[:n-1]) + "…"
		}
		if more {
			return string(r) + " …"
		}
		return string(r)
	},
	"stamp": func(t time.Time) string { return t.Local().Format("2 Jan 2006, 15:04") },
	"unix":  func(t int64) string { return ago(time.Unix(t, 0)) },
	"join":  strings.Join,
	"esc":   url.PathEscape,
	"crumbs": func(p string) [][2]string {
		var out [][2]string
		if p == "" {
			return out
		}
		parts := strings.Split(p, "/")
		for i := range parts {
			out = append(out, [2]string{parts[i], strings.Join(parts[:i+1], "/")})
		}
		return out
	},
}

func init() {
	layout := template.Must(template.New("layout.html").Funcs(funcs).ParseFS(uiFiles, "templates/layout.html"))
	ents, _ := fs.Glob(uiFiles, "templates/*.html")
	for _, e := range ents {
		name := path.Base(e)
		if name == "layout.html" {
			continue
		}
		pages[strings.TrimSuffix(name, ".html")] = template.Must(template.Must(layout.Clone()).ParseFS(uiFiles, e))
	}
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	case d < 14*24*time.Hour:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
	return t.Local().Format("2 Jan 2006")
}

// page is what every template gets.
type page struct {
	Title   string
	Bare    bool // signed out: no navigation
	Project string
	Tab     string
	Flash   string
	Error   string
	Data    any
}

func (s *Server) render(w http.ResponseWriter, name string, p page) {
	t := pages[name]
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", p); err != nil {
		log.Printf("template %s: %v", name, err)
		http.Error(w, "page failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
	_, _ = w.Write(buf.Bytes())
}

// ---- sessions

const cookieName = "pv_session"

func (s *Server) signedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return false
	}
	ok := false
	s.Store.View(func(st *store.State) {
		exp, found := st.Sessions[store.HashToken(c.Value)]
		ok = found && time.Now().Before(exp)
	})
	return ok
}

func (s *Server) hasPassword() bool {
	has := false
	s.Store.View(func(st *store.State) { has = st.PasswordHash != "" })
	return has
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request) error {
	id := store.RandomID(32)
	err := s.Store.Update(func(st *store.State) error {
		now := time.Now()
		for k, exp := range st.Sessions {
			if now.After(exp) {
				delete(st.Sessions, k)
			}
		}
		st.Sessions[store.HashToken(id)] = now.Add(30 * 24 * time.Hour)
		return nil
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: 30 * 24 * 3600})
	return nil
}

// sameOrigin refuses form posts from other sites.
func sameOrigin(r *http.Request) bool {
	for _, h := range []string{"Origin", "Referer"} {
		v := r.Header.Get(h)
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		return err == nil && u.Host == r.Host
	}
	return true // SameSite=Strict already keeps other sites' cookies out
}

// owner wraps UI handlers that need the owner signed in.
func (s *Server) owner(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.hasPassword() {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		if !s.signedIn(r) {
			http.Redirect(w, r, "/signin?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, "refused: form from another site", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func back(w http.ResponseWriter, r *http.Request, to, flash string) {
	if flash != "" {
		sep := "?"
		if strings.Contains(to, "?") {
			sep = "&"
		}
		to += sep + "flash=" + url.QueryEscape(flash)
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) uiRoutes() {
	m := s.mux
	static, _ := fs.Sub(uiFiles, "static")
	m.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	m.HandleFunc("GET /setup", s.setupPage)
	m.HandleFunc("POST /setup", s.setupPost)
	m.HandleFunc("GET /signin", s.signinPage)
	m.HandleFunc("POST /signin", s.signinPost)
	m.HandleFunc("POST /signout", s.owner(s.signout))
	m.HandleFunc("GET /{$}", s.owner(s.projectsPage))
	m.HandleFunc("POST /new", s.owner(s.newProject))
	m.HandleFunc("GET /settings", s.owner(s.settingsPage))
	m.HandleFunc("POST /settings/{what}", s.owner(s.settingsPost))
	m.HandleFunc("GET /p/{name}", s.owner(s.filesPage))
	m.HandleFunc("GET /p/{name}/files/{rev}/{path...}", s.owner(s.filesPage))
	m.HandleFunc("GET /p/{name}/raw/{rev}/{path...}", s.owner(s.rawFile))
	m.HandleFunc("POST /p/{name}/comments", s.owner(s.addComment))
	m.HandleFunc("POST /p/{name}/comments/{id}/delete", s.owner(s.deleteComment))
	m.HandleFunc("GET /p/{name}/history", s.owner(s.historyPage))
	m.HandleFunc("GET /p/{name}/commit/{rev}", s.owner(s.commitPage))
	m.HandleFunc("GET /p/{name}/changes", s.owner(s.changesPage))
	m.HandleFunc("POST /p/{name}/changes", s.owner(s.saveVersion))
	m.HandleFunc("GET /p/{name}/checkouts", s.owner(s.checkoutsPage))
	m.HandleFunc("POST /p/{name}/checkouts/{id}/{what}", s.owner(s.checkoutPost))
	m.HandleFunc("GET /p/{name}/public", s.owner(s.publicPage))
	m.HandleFunc("POST /p/{name}/public/{what}", s.owner(s.publicPost))
	m.HandleFunc("GET /p/{name}/work", s.owner(s.workPage))
}

// ---- setup and sign-in

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	if s.hasPassword() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, "setup", page{Title: "Set a password", Bare: true})
}

func (s *Server) setupPost(w http.ResponseWriter, r *http.Request) {
	if s.hasPassword() || !sameOrigin(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	pw, pw2 := r.FormValue("password"), r.FormValue("again")
	if len(pw) < MinPassword || pw != pw2 {
		s.render(w, "setup", page{Title: "Set a password", Bare: true, Error: tooShort})
		return
	}
	h, err := store.HashPassword(pw)
	if err == nil {
		err = s.Store.Update(func(st *store.State) error {
			if st.PasswordHash != "" {
				return fmt.Errorf("a password is set already")
			}
			st.PasswordHash = h
			return nil
		})
	}
	if err == nil {
		err = s.startSession(w, r)
	}
	if err != nil {
		s.render(w, "setup", page{Title: "Set a password", Bare: true, Error: err.Error()})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) signinPage(w http.ResponseWriter, r *http.Request) {
	if !s.hasPassword() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	s.render(w, "signin", page{Title: "Sign in", Bare: true, Data: r.URL.Query().Get("next")})
}

func (s *Server) signinPost(w http.ResponseWriter, r *http.Request) {
	next := r.FormValue("next")
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") {
		next = "/"
	}
	if s.tooMany(r) {
		s.render(w, "signin", page{Title: "Sign in", Bare: true, Error: "Too many tries. Wait a minute.", Data: next})
		return
	}
	var hash string
	s.Store.View(func(st *store.State) { hash = st.PasswordHash })
	if !sameOrigin(r) || !store.CheckPassword(hash, r.FormValue("password")) {
		s.failed(r)
		s.render(w, "signin", page{Title: "Sign in", Bare: true, Error: "Wrong password.", Data: next})
		return
	}
	if err := s.startSession(w, r); err != nil {
		s.render(w, "signin", page{Title: "Sign in", Bare: true, Error: err.Error(), Data: next})
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) signout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		_ = s.Store.Update(func(st *store.State) error {
			delete(st.Sessions, store.HashToken(c.Value))
			return nil
		})
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/signin", http.StatusSeeOther)
}

// ---- projects

type projectRow struct {
	Name      string
	Last      int64
	LastLine  string
	Changed   int
	Checkouts []store.Checkout
	Conflicts int
	Latest    *store.Comment // the owner's newest comment, if any
	More      int            // how many older comments there are
}

func (s *Server) projectsPage(w http.ResponseWriter, r *http.Request) {
	names, err := s.V.Names()
	var rows []projectRow
	for _, n := range names {
		st, err := s.V.ProjectStatus(n)
		if err != nil {
			continue
		}
		row := projectRow{Name: n, Last: st.LastTime, LastLine: st.LastLine, Changed: len(st.Changed), Checkouts: s.openCheckouts(n)}
		if cs := s.Store.Comments(n); len(cs) > 0 {
			row.Latest, row.More = &cs[0], len(cs)-1
		}
		for _, c := range row.Checkouts {
			if c.State == store.Conflict {
				row.Conflicts++
			}
		}
		rows = append(rows, row)
	}
	p := page{Title: "Projects", Data: rows, Flash: r.URL.Query().Get("flash")}
	if err != nil {
		p.Error = err.Error()
	}
	s.render(w, "projects", p)
}

func (s *Server) newProject(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.FormValue("name"))
	if err := s.V.Create(name); err != nil {
		back(w, r, "/", err.Error())
		return
	}
	http.Redirect(w, r, "/p/"+url.PathEscape(name)+"/work", http.StatusSeeOther)
}

// ---- comments: the owner's notes about a project, kept in the state file

func (s *Server) addComment(w http.ResponseWriter, r *http.Request) {
	_, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	to := "/p/" + url.PathEscape(name) + "#comments"
	if _, err := s.Store.AddComment(name, r.FormValue("text")); err != nil {
		back(w, r, "/p/"+url.PathEscape(name), err.Error())
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) deleteComment(w http.ResponseWriter, r *http.Request) {
	_, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeleteComment(name, r.PathValue("id")); err != nil {
		back(w, r, "/p/"+url.PathEscape(name), err.Error())
		return
	}
	http.Redirect(w, r, "/p/"+url.PathEscape(name)+"#comments", http.StatusSeeOther)
}

// ---- files

type entry struct {
	Name, Path, Kind string // Kind: tree, blob, commit
	Size             int64
	Private          bool
}

type filesData struct {
	Rev, Path string
	// Top is the project's top folder, where its comments are shown.
	Top      bool
	Comments []store.Comment
	Head     bool
	Entries  []entry
	File     *fileView
	Empty    bool
}

type fileView struct {
	Size    int64
	Text    string
	Binary  bool
	TooBig  bool
	Private bool
}

func (s *Server) repoOr404(w http.ResponseWriter, r *http.Request) (gitx.Repo, string, bool) {
	name := r.PathValue("name")
	repo, err := s.V.Repo(name)
	if err != nil {
		http.NotFound(w, r)
		return repo, name, false
	}
	return repo, name, true
}

func validRev(rev string) bool {
	return rev != "" && !strings.HasPrefix(rev, "-") && !strings.ContainsAny(rev, " :\x00\\")
}

func (s *Server) filesPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	rev, p := r.PathValue("rev"), strings.Trim(r.PathValue("path"), "/")
	if rev == "" {
		rev = vault.Branch(repo)
	}
	data := filesData{Rev: rev, Path: p, Head: rev == vault.Branch(repo), Top: p == ""}
	if data.Top {
		data.Comments = s.Store.Comments(name)
	}
	pg := page{Title: name, Project: name, Tab: "files", Data: &data, Flash: r.URL.Query().Get("flash")}
	if !validRev(rev) || strings.Contains(p, "..") {
		http.NotFound(w, r)
		return
	}
	commit, _ := repo.Resolve(rev)
	if commit == "" {
		data.Empty = true
		s.render(w, "files", pg)
		return
	}
	m, _ := publish.MatcherAt(repo, commit)
	isPrivate := func(p string) bool { return m != nil && m.Private(p) }
	obj := commit + ":" + p
	typ, err := repo.Line("cat-file", "-t", obj)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if typ == "blob" {
		size, _ := repo.Line("cat-file", "-s", obj)
		fv := &fileView{Private: isPrivate(p)}
		fv.Size, _ = strconv.ParseInt(size, 10, 64)
		if fv.Size > 1<<20 {
			fv.TooBig = true
		} else {
			b, _ := repo.Run(nil, "cat-file", "blob", obj)
			if bytes.IndexByte(b[:min(len(b), 8000)], 0) >= 0 {
				fv.Binary = true
			} else {
				fv.Text = string(b)
			}
		}
		data.File = fv
		s.render(w, "files", pg)
		return
	}
	out, err := repo.Run(nil, "ls-tree", "-z", "-l", obj)
	if err != nil {
		pg.Error = err.Error()
	}
	for _, ln := range bytes.Split(out, []byte{0}) {
		meta, nm, ok := bytes.Cut(ln, []byte{'\t'})
		if !ok {
			continue
		}
		f := strings.Fields(string(meta))
		full := string(nm)
		if p != "" {
			full = p + "/" + full
		}
		e := entry{Name: string(nm), Path: full, Kind: f[1], Private: isPrivate(full)}
		if e.Kind == "tree" {
			e.Private = isPrivate(full + "/") // a folder rule such as "planning/"
		}
		e.Size, _ = strconv.ParseInt(f[3], 10, 64)
		data.Entries = append(data.Entries, e)
	}
	sort.SliceStable(data.Entries, func(i, j int) bool {
		return (data.Entries[i].Kind == "tree") && (data.Entries[j].Kind != "tree")
	})
	s.render(w, "files", pg)
}

func (s *Server) rawFile(w http.ResponseWriter, r *http.Request) {
	repo, _, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	rev, p := r.PathValue("rev"), r.PathValue("path")
	if !validRev(rev) || strings.Contains(p, "..") {
		http.NotFound(w, r)
		return
	}
	b, err := repo.Run(nil, "cat-file", "blob", rev+":"+p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename="+strconv.Quote(path.Base(p)))
	_, _ = w.Write(b)
}

// ---- history and commits

type logEntry struct {
	Sha, Author, Subject string
	Time                 int64
	Merge                bool
}

type historyData struct {
	Entries []logEntry
	First   bool
	Next    int
	Ref     string
	Refs    []string
}

func readLog(repo gitx.Repo, args ...string) []logEntry {
	out, _ := repo.Run(nil, append([]string{"log", "--format=%H%x00%an%x00%ct%x00%s%x00%P%x1e"}, args...)...)
	var list []logEntry
	for _, rec := range strings.Split(string(out), "\x1e") {
		f := strings.Split(strings.TrimLeft(rec, "\n"), "\x00")
		if len(f) < 5 {
			continue
		}
		t, _ := strconv.ParseInt(f[2], 10, 64)
		list = append(list, logEntry{Sha: f[0], Author: f[1], Time: t, Subject: f[3], Merge: strings.Contains(f[4], " ")})
	}
	return list
}

func (s *Server) historyPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	skip, _ := strconv.Atoi(q.Get("skip"))
	ref := q.Get("ref")
	if ref == "" || !validRev(ref) {
		ref = vault.Branch(repo)
	}
	d := historyData{First: q.Get("all") == "", Ref: ref}
	if h, _ := repo.Resolve(ref); h != "" {
		args := []string{"-n", "100", "--skip=" + strconv.Itoa(skip)}
		if d.First {
			args = append(args, "--first-parent")
		}
		d.Entries = readLog(repo, append(args, h)...)
	}
	if len(d.Entries) == 100 {
		d.Next = skip + 100
	}
	refs, _ := repo.Line("for-each-ref", "--format=%(refname:short)", "refs/heads/")
	d.Refs = strings.Fields(refs)
	s.render(w, "history", page{Title: name + " · History", Project: name, Tab: "history", Data: d})
}

type diffLine struct {
	Class, Text string
}

type commitData struct {
	Sha, Author, Email, Message, Parents string
	Time                                 int64
	Lines                                []diffLine
	Cut                                  bool
}

func diffLines(b []byte) ([]diffLine, bool) {
	const limit = 1 << 20
	cut := false
	if len(b) > limit {
		b, cut = b[:limit], true
	}
	var out []diffLine
	for _, l := range strings.Split(string(b), "\n") {
		c := ""
		switch {
		case strings.HasPrefix(l, "diff --git"):
			c = "file"
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"), strings.HasPrefix(l, "index "):
			c = "meta"
		case strings.HasPrefix(l, "@@"):
			c = "hunk"
		case strings.HasPrefix(l, "+"):
			c = "add"
		case strings.HasPrefix(l, "-"):
			c = "del"
		}
		out = append(out, diffLine{c, l})
	}
	return out, cut
}

func (s *Server) commitPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	rev := r.PathValue("rev")
	if !validRev(rev) {
		http.NotFound(w, r)
		return
	}
	head, err := repo.Line("log", "-1", "--format=%H%x00%an%x00%ae%x00%ct%x00%P%x00%B", rev)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f := strings.SplitN(head, "\x00", 6)
	d := commitData{Sha: f[0], Author: f[1], Email: f[2], Parents: f[4], Message: f[5]}
	d.Time, _ = strconv.ParseInt(f[3], 10, 64)
	diff, _ := repo.Run(nil, "show", "--format=", "--no-color", "-M", "--first-parent", "--stat", "--patch", d.Sha)
	d.Lines, d.Cut = diffLines(diff)
	s.render(w, "commit", page{Title: name + " · " + d.Sha[:10], Project: name, Tab: "history", Data: d})
}

// ---- changes on the server

type changesData struct {
	Changed []string
	Lines   []diffLine
	Cut     bool
	Others  []store.Checkout
}

func (s *Server) changesPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	st, err := s.V.ProjectStatus(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	d := changesData{Changed: st.Changed, Others: s.openCheckouts(name)}
	if st.Head != "" {
		diff, _ := repo.Run(nil, "diff", "--no-color", "HEAD")
		d.Lines, d.Cut = diffLines(diff)
	}
	s.render(w, "changes", page{Title: name + " · Changes", Project: name, Tab: "changes", Data: d, Flash: r.URL.Query().Get("flash")})
}

func (s *Server) saveVersion(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	sha, err := s.V.SaveVersion(name, strings.TrimSpace(r.FormValue("message")))
	switch {
	case err != nil:
		back(w, r, "/p/"+url.PathEscape(name)+"/changes", "Not saved: "+err.Error())
	case sha == "":
		back(w, r, "/p/"+url.PathEscape(name)+"/changes", "Nothing to save.")
	default:
		back(w, r, "/p/"+url.PathEscape(name)+"/history", "")
	}
}

// ---- checkouts

type checkoutRow struct {
	store.Checkout
	Lines []diffLine
}

type checkoutsData struct {
	Open, Past []checkoutRow
}

func (s *Server) checkoutsPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	var d checkoutsData
	head, _ := repo.Head()
	for _, c := range s.V.Checkouts(name) {
		row := checkoutRow{Checkout: c}
		if c.State == store.Conflict && head != "" && len(c.Conflicts) > 0 {
			args := append([]string{"diff", "--no-color", head, vault.CheckoutRef(c.ID), "--"}, c.Conflicts...)
			diff, _ := repo.Run(nil, args...)
			row.Lines, _ = diffLines(diff)
		}
		if c.State == store.OpenState || c.State == store.Conflict {
			d.Open = append(d.Open, row)
		} else {
			d.Past = append(d.Past, row)
		}
	}
	s.render(w, "checkouts", page{Title: name + " · Checkouts", Project: name, Tab: "checkouts", Data: d, Flash: r.URL.Query().Get("flash")})
}

func (s *Server) checkoutPost(w http.ResponseWriter, r *http.Request) {
	name, id := r.PathValue("name"), r.PathValue("id")
	to := "/p/" + url.PathEscape(name) + "/checkouts"
	var co *store.Checkout
	s.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil && c.Project == name {
			cp := *c
			co = &cp
		}
	})
	if co == nil {
		http.NotFound(w, r)
		return
	}
	switch r.PathValue("what") {
	case "branch":
		b, err := s.V.KeepAsBranch(id)
		if err != nil {
			back(w, r, to, err.Error())
			return
		}
		back(w, r, to, "Kept as branch "+b+".")
	case "end":
		branch, err := s.V.End(id)
		if err != nil {
			back(w, r, to, err.Error())
			return
		}
		if branch != "" {
			back(w, r, to, "Ended. Its work is kept as branch "+branch+".")
			return
		}
		back(w, r, to, "Ended. It had nothing to hand back that isn't here already.")
	default:
		http.NotFound(w, r)
	}
}

// ---- public

type publicData struct {
	Rules    string
	GitHub   string
	Files    []entry
	Base     string
	Pushed   string
	Result   *publish.Result
	Message  string
	Differs  bool
	DiffStat string
	HasToken bool
	BaseSet  bool // "Line up again" is offered
}

// PublishOptions gives the options of a publish; set by main.
var PublishOptions func(dry bool) publish.Options

func (s *Server) publicPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	d := s.publicData(repo, r.URL.Query().Get("check") != "")
	s.render(w, "public", page{Title: name + " · Public", Project: name, Tab: "public", Data: d, Flash: r.URL.Query().Get("flash")})
}

func (s *Server) publicData(repo gitx.Repo, check bool) *publicData {
	d := &publicData{}
	branch := vault.Branch(repo)
	text, err := repo.Run(nil, "show", "refs/heads/"+branch+":"+publish.RulesFile)
	if err == nil {
		d.Rules = string(text)
	} else {
		d.Rules = "[public]\ngithub = \"\"   # https://github.com/pingpongshow/NAME\nbranch = \"main\"\nnever = [\"PLAN.md\", \"planning/\", \"private/\", \"notes/\"]\n"
	}
	if rules, err := publish.ParseRules([]byte(d.Rules)); err == nil {
		d.GitHub = rules.Public.GitHub
	}
	s.Store.View(func(st *store.State) { d.HasToken = st.GitHubToken != "" })
	head, _ := repo.Head()
	if head != "" {
		m, _ := publish.MatcherAt(repo, head)
		out, _ := repo.Run(nil, "ls-tree", "-r", "-z", "--name-only", head)
		for _, p := range strings.Split(string(out), "\x00") {
			if p != "" {
				d.Files = append(d.Files, entry{Path: p, Private: m != nil && m.Private(p)})
			}
		}
	}
	base, set := publish.ReadBase(repo)
	d.BaseSet = set
	switch {
	case !set:
		d.Base = "Not decided yet: the first publish looks at GitHub."
	case base.Public == "":
		d.Base = "New on GitHub: the public history starts with this project's first commit."
	case base.Private == base.Public:
		d.Base = "Continues GitHub's history from " + base.Public[:10] + "."
	default:
		d.Base = "Lined up: GitHub's " + base.Public[:10] + " is brought in line with this project at " + base.Private[:10] + "."
	}
	d.Pushed = repo.Config("projectvault.pushed")
	if check && PublishOptions != nil {
		res, err := publish.Publish(repo, path.Base(repo.Dir), PublishOptions(true))
		d.Result = res
		if err != nil {
			d.Message = err.Error()
			if strings.Contains(err.Error(), "differs from this one") {
				d.Differs = true
				if head != "" {
					if tree, err := publish.FilteredTree(repo, head); err == nil {
						gh := "refs/projectvault/github/main"
						if res != nil && res.Branch != "" {
							gh = "refs/projectvault/github/" + res.Branch
						}
						d.DiffStat, _ = repo.Line("diff", "--stat", gh, tree)
					}
				}
			}
		} else if res != nil && res.Note == "" {
			d.Message = fmt.Sprintf("Ready: %d new public commit(s), nothing private found.", res.NewCommits)
			if ch, _ := repo.Changed(); len(ch) > 0 {
				d.Message += fmt.Sprintf(" The %d unsaved edit(s) on the server aren't included: save them under Changes first to publish them.", len(ch))
			}
		} else if res != nil {
			d.Message = res.Note
		}
	}
	return d
}

func (s *Server) publicPost(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	to := "/p/" + url.PathEscape(name) + "/public"
	switch r.PathValue("what") {
	case "rules":
		text := strings.ReplaceAll(r.FormValue("rules"), "\r\n", "\n")
		if _, err := publish.ParseRules([]byte(text)); err != nil {
			back(w, r, to, "Not saved: "+err.Error())
			return
		}
		if err := s.V.CommitFile(name, publish.RulesFile, []byte(text), "Public rules changed"); err != nil {
			back(w, r, to, "Not saved: "+err.Error())
			return
		}
		back(w, r, to+"?check=1", "Rules saved.")
	case "allow":
		key := strings.TrimSpace(r.FormValue("key"))
		if key == "" || strings.ContainsAny(key, "\n\r") {
			back(w, r, to, "")
			return
		}
		old, _ := repo.Run(nil, "show", "refs/heads/"+vault.Branch(repo)+":"+publish.AllowFile)
		text := string(old)
		if text == "" {
			text = "# Check findings allowed on the Public page: <blob or commit>:<kind>\n"
		}
		text += key + "\n"
		if err := s.V.CommitFile(name, publish.AllowFile, []byte(text), "Allowed a check finding"); err != nil {
			back(w, r, to, err.Error())
			return
		}
		back(w, r, to+"?check=1", "Allowed.")
	case "lineup":
		tok := ""
		s.Store.View(func(st *store.State) { tok = st.GitHubToken })
		release := s.V.Lock(name)
		kind, err := publish.LineUp(repo, name, tok, true)
		release()
		if err != nil {
			back(w, r, to, err.Error())
			return
		}
		back(w, r, to+"?check=1", "Lined up ("+kind+").")
	case "lineup-again":
		tok := ""
		s.Store.View(func(st *store.State) { tok = st.GitHubToken })
		release := s.V.Lock(name)
		kind, err := publish.LineUpAgain(repo, name, tok)
		release()
		if err != nil {
			back(w, r, to, err.Error())
			return
		}
		back(w, r, to+"?check=1", "Lined up again ("+kind+"): the next publish brings GitHub in line with the project as it is now.")
	case "publish":
		if s.Publish == nil {
			back(w, r, to, "Publishing is not set up.")
			return
		}
		res, err := s.Publish(name, false)
		if err != nil {
			back(w, r, to+"?check=1", err.Error())
			return
		}
		msg := "Nothing new to publish."
		if pr, ok := res.(*publish.Result); ok && pr.Pushed {
			msg = fmt.Sprintf("Published %d commit(s) to GitHub.", pr.NewCommits)
		}
		back(w, r, to, msg)
	default:
		http.NotFound(w, r)
	}
}

// ---- work

type workData struct {
	Share, Server, Clone string
	Branch               string
}

// ShareURL is where the projects are on the network share, if set.
var ShareURL string

func (s *Server) workPage(w http.ResponseWriter, r *http.Request) {
	repo, name, ok := s.repoOr404(w, r)
	if !ok {
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	srv := scheme + "://" + r.Host
	d := workData{Server: srv, Clone: srv + "/git/" + name, Branch: vault.Branch(repo)}
	if ShareURL != "" {
		d.Share = strings.TrimRight(ShareURL, "/") + "/" + name
	}
	s.render(w, "work", page{Title: name + " · Work on it", Project: name, Tab: "work", Data: d})
}

// ---- settings

type settingsData struct {
	Pending  []store.Pending
	Devices  []store.Device
	Words    string
	HasToken bool
}

func (s *Server) settingsPage(w http.ResponseWriter, r *http.Request) {
	var d settingsData
	s.Store.View(func(st *store.State) {
		for _, p := range st.Pending {
			if p.Token == "" && time.Since(p.Created) < 15*time.Minute {
				d.Pending = append(d.Pending, *p)
			}
		}
		for _, dv := range st.Devices {
			d.Devices = append(d.Devices, *dv)
		}
		d.Words = strings.Join(st.PrivateWords, "\n")
		d.HasToken = st.GitHubToken != ""
	})
	s.render(w, "settings", page{Title: "Settings", Data: d, Flash: r.URL.Query().Get("flash")})
}

func (s *Server) settingsPost(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("what") {
	case "approve":
		if err := s.ApproveDevice(r.FormValue("code")); err != nil {
			back(w, r, "/settings", err.Error())
			return
		}
		back(w, r, "/settings", "Approved. The device is signed in.")
	case "refuse":
		code := r.FormValue("code")
		_ = s.Store.Update(func(st *store.State) error {
			keep := st.Pending[:0]
			for _, p := range st.Pending {
				if p.Code != code {
					keep = append(keep, p)
				}
			}
			st.Pending = keep
			return nil
		})
		back(w, r, "/settings", "Refused.")
	case "remove":
		id := r.FormValue("id")
		_ = s.Store.Update(func(st *store.State) error {
			keep := st.Devices[:0]
			for _, d := range st.Devices {
				if d.ID != id {
					keep = append(keep, d)
				}
			}
			st.Devices = keep
			return nil
		})
		back(w, r, "/settings", "Removed. Its token no longer works.")
	case "words":
		var words []string
		for _, l := range strings.Split(r.FormValue("words"), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				words = append(words, l)
			}
		}
		_ = s.Store.Update(func(st *store.State) error { st.PrivateWords = words; return nil })
		back(w, r, "/settings", "Private words saved.")
	case "github":
		tok := strings.TrimSpace(r.FormValue("token"))
		_ = s.Store.Update(func(st *store.State) error { st.GitHubToken = tok; return nil })
		if tok == "" {
			back(w, r, "/settings", "GitHub token removed.")
			return
		}
		back(w, r, "/settings", "GitHub token saved.")
	case "password":
		var hash string
		s.Store.View(func(st *store.State) { hash = st.PasswordHash })
		pw, pw2 := r.FormValue("new"), r.FormValue("again")
		if !store.CheckPassword(hash, r.FormValue("old")) {
			s.failed(r)
			back(w, r, "/settings", "The current password is wrong.")
			return
		}
		if len(pw) < MinPassword || pw != pw2 {
			back(w, r, "/settings", tooShort)
			return
		}
		h, err := store.HashPassword(pw)
		if err == nil {
			err = s.Store.Update(func(st *store.State) error {
				st.PasswordHash = h
				st.Sessions = map[string]time.Time{} // sign out everywhere
				return nil
			})
		}
		if err == nil {
			err = s.startSession(w, r)
		}
		if err != nil {
			back(w, r, "/settings", err.Error())
			return
		}
		back(w, r, "/settings", "Password changed. Other browsers are signed out.")
	default:
		http.NotFound(w, r)
	}
}
