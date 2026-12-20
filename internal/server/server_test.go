package server

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

type env struct {
	t     *testing.T
	srv   *Server
	ts    *httptest.Server
	token string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	store.Iterations = 1000
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New(filepath.Join(dir, "projects"), st, "Server", "server@example.invalid")
	s := New(v)
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	e := &env{t: t, srv: s, ts: ts}
	// Sign a device in the way projectvault does.
	var start struct{ Code, Secret string }
	e.call("POST", "/api/device/start", "", map[string]string{"name": "MacBook"}, &start, 200)
	var waiting map[string]string
	e.call("POST", "/api/device/poll", "", map[string]string{"secret": start.Secret}, &waiting, 202)
	if err := s.ApproveDevice(start.Code); err != nil {
		t.Fatal(err)
	}
	var got map[string]string
	e.call("POST", "/api/device/poll", "", map[string]string{"secret": start.Secret}, &got, 200)
	e.token = got["token"]
	e.call("POST", "/api/device/poll", "", map[string]string{"secret": start.Secret}, nil, 404) // only once
	return e
}

func (e *env) call(method, path, token string, in, out any, want int) {
	e.t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			e.t.Fatalf("%s: %v", b, err)
		}
	}
}

func (e *env) git(dir string, args ...string) (string, error) {
	r := gitx.Repo{Dir: dir}.With(append(gitx.Identity("Me", "me@example.invalid"),
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=Authorization: Bearer "+e.token)...)
	return r.Line(args...)
}

func TestAPIAuth(t *testing.T) {
	e := newEnv(t)
	e.call("GET", "/api/projects", "", nil, nil, 401)
	e.call("GET", "/api/projects", "pvt_wrong", nil, nil, 401)
	var who map[string]string
	e.call("GET", "/api/whoami", e.token, nil, &who, 200)
	if who["device"] != "MacBook" {
		t.Fatal(who)
	}
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "../x"}, nil, 400)
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "demo"}, nil, 201)
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "demo"}, nil, 409)
	e.call("GET", "/api/projects/nope", e.token, nil, nil, 404)
}

// Checkout over HTTP, return, and the push guard: main can't be pushed, handed
// back work can't be deleted or replaced.
func TestGitOverHTTP(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "demo"}, nil, 201)
	srvDir := filepath.Join(e.srv.V.Root, "demo")
	os.WriteFile(filepath.Join(srvDir, "a.txt"), []byte("a\n"), 0o644)
	if _, err := e.srv.V.SaveVersion("demo", "Start"); err != nil {
		t.Fatal(err)
	}
	var co struct {
		Checkout store.Checkout
		Ref      string
		GitURL   string `json:"git_url"`
	}
	e.call("POST", "/api/projects/demo/checkouts", e.token, map[string]string{"folder": "/tmp/x"}, &co, 201)

	local := filepath.Join(t.TempDir(), "demo")
	// Without the token git is refused.
	if _, err := (gitx.Repo{Dir: "/"}).Run(nil, "clone", "-q", e.ts.URL+co.GitURL, local+"-no"); err == nil {
		t.Fatal("clone without token worked")
	}
	if _, err := e.git("/", "clone", "-q", e.ts.URL+co.GitURL, local); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(local, "b.txt"), []byte("b\n"), 0o644)
	e.git(local, "add", "-A")
	e.git(local, "commit", "-q", "-m", "b")
	if _, err := e.git(local, "push", "-q", "origin", "HEAD:main"); err == nil {
		t.Fatal("push to main accepted")
	}
	if _, err := e.git(local, "push", "-q", "origin", "HEAD:refs/heads/other"); err == nil {
		t.Fatal("push to a branch accepted")
	}
	if _, err := e.git(local, "push", "-q", "origin", "HEAD:"+co.Ref); err != nil {
		t.Fatal(err)
	}
	if _, err := e.git(local, "push", "-q", "origin", ":"+co.Ref); err == nil {
		t.Fatal("delete accepted")
	}
	e.git(local, "commit", "-q", "--amend", "-m", "rewritten")
	if _, err := e.git(local, "push", "-q", "-f", "origin", "HEAD:"+co.Ref); err == nil {
		t.Fatal("forced replace accepted")
	}
	e.git(local, "reset", "-q", "--hard", "origin/main")
	e.git(local, "fetch", "-q", "origin", co.Ref)
	e.git(local, "reset", "-q", "--hard", "FETCH_HEAD")

	var info checkoutInfo
	e.call("GET", "/api/checkouts/"+co.Checkout.ID, e.token, nil, &info, 200)
	if info.State != "open" || info.ServerAhead != 0 {
		t.Fatalf("%+v", info)
	}
	var res vault.ReturnResult
	e.call("POST", "/api/checkouts/"+co.Checkout.ID+"/return", e.token, nil, &res, 200)
	if res.State != "returned" {
		t.Fatal(res)
	}
	if b, _ := os.ReadFile(filepath.Join(srvDir, "b.txt")); string(b) != "b\n" {
		t.Fatal("not on server")
	}
}

func TestUIAuthAndPages(t *testing.T) {
	e := newEnv(t)
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	get := func(p string, want int, has string) {
		t.Helper()
		resp, err := c.Get(e.ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want || !strings.Contains(string(b), has) {
			t.Fatalf("GET %s: %d %q…", p, resp.StatusCode, string(b)[:min(len(b), 300)])
		}
	}
	post := func(p string, form url.Values, origin string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("POST", e.ts.URL+p, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	get("/", 200, "Welcome to ProjectVault") // redirected to setup
	get("/setup", 200, `minlength="8"`)
	post("/setup", url.Values{"password": {"seven77"}, "again": {"seven77"}}, "") // 7: refused
	get("/", 200, "Welcome")
	post("/setup", url.Values{"password": {"eight888"}, "again": {"eight888"}}, "") // 8: taken
	get("/", 200, "No projects yet")
	// A form from another site is refused.
	if resp := post("/new", url.Values{"name": {"evil"}}, "http://elsewhere.example"); resp.StatusCode != 403 {
		t.Fatal("cross-site post", resp.StatusCode)
	}
	post("/new", url.Values{"name": {"demo"}}, e.ts.URL)
	srvDir := filepath.Join(e.srv.V.Root, "demo")
	os.WriteFile(filepath.Join(srvDir, "PLAN.md"), []byte("plan <b>\n"), 0o644)
	os.WriteFile(filepath.Join(srvDir, "main.go"), []byte("package main\n"), 0o644)
	get("/p/demo/changes", 200, "PLAN.md")
	post("/p/demo/changes", url.Values{"message": {"First"}}, "")
	get("/p/demo/history", 200, "First")
	get("/p/demo", 200, "main.go")
	get("/p/demo/files/main/PLAN.md", 200, "plan &lt;b&gt;")
	post("/p/demo/public/rules", url.Values{"rules": {"[public]\ngithub = \"\"\nnever = [\"PLAN.md\"]\n"}}, "")
	get("/p/demo/public", 200, "never public")
	get("/p/demo/checkouts", 200, "Not checked out anywhere")
	get("/p/demo/work", 200, "projectvault checkout demo")
	get("/settings", 200, "MacBook")
	// Comments: written on the project page, shown there and in the list.
	get("/p/demo", 200, `id="comments"`)
	get("/", 200, "Add a comment")
	post("/p/demo/comments", url.Values{"text": {"Needs a <b>new</b> case\nsecond line"}}, e.ts.URL)
	post("/p/demo/comments", url.Values{"text": {"   "}}, "") // empty: refused
	if resp := post("/p/demo/comments", url.Values{"text": {"evil"}}, "http://elsewhere.example"); resp.StatusCode != 403 {
		t.Fatal("cross-site comment", resp.StatusCode)
	}
	if cs := e.srv.Store.Comments("demo"); len(cs) != 1 {
		t.Fatalf("comments: %+v", cs)
	}
	get("/p/demo", 200, "Needs a &lt;b&gt;new&lt;/b&gt; case\nsecond line")
	get("/", 200, "Needs a &lt;b&gt;new&lt;/b&gt; case …")
	post("/p/demo/comments", url.Values{"text": {"Newer one"}}, "")
	get("/", 200, "+1 more")
	get("/p/demo/files/main/PLAN.md", 200, "plan") // not on file pages
	for _, c := range e.srv.Store.Comments("demo") {
		post("/p/demo/comments/"+c.ID+"/delete", nil, "")
	}
	if cs := e.srv.Store.Comments("demo"); len(cs) != 0 {
		t.Fatalf("after delete: %+v", cs)
	}
	get("/", 200, "Add a comment")
	if resp := post("/p/nope/comments", url.Values{"text": {"x"}}, ""); resp.StatusCode != 404 {
		t.Fatal("comment on a missing project", resp.StatusCode)
	}
	get("/p/nope", 404, "")
	pwIs := func(pw string) bool {
		ok := false
		e.srv.Store.View(func(st *store.State) { ok = store.CheckPassword(st.PasswordHash, pw) })
		return ok
	}
	post("/settings/password", url.Values{"old": {"eight888"}, "new": {"short77"}, "again": {"short77"}}, "")
	if !pwIs("eight888") {
		t.Fatal("a 7-character password was taken")
	}
	post("/settings/password", url.Values{"old": {"eight888"}, "new": {"newpass8"}, "again": {"newpass8"}}, "")
	if !pwIs("newpass8") {
		t.Fatal("an 8-character password wasn't taken")
	}
	// Signed out: pages send you to sign in.
	post("/signout", nil, "")
	get("/p/demo", 200, "Sign in")
}

// A push is taken up to MaxPush, streamed to SpoolDir rather than held in
// memory; a larger one is refused with a message that names the setting.
func TestPushLimitAndSpool(t *testing.T) {
	e := newEnv(t)
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "big"}, nil, 201)
	var co struct {
		Checkout store.Checkout
		Ref      string
		GitURL   string `json:"git_url"`
	}
	e.call("POST", "/api/projects/big/checkouts", e.token, map[string]string{"folder": "/tmp/x"}, &co, 201)
	local := filepath.Join(t.TempDir(), "big")
	if _, err := e.git("/", "clone", "-q", e.ts.URL+co.GitURL, local); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, 48<<20) // incompressible, so the pack is as big
	rand.Read(data)
	os.WriteFile(filepath.Join(local, "data.bin"), data, 0o644)
	e.git(local, "add", "-A")
	e.git(local, "commit", "-q", "-m", "data")

	oldMax, oldSpool := MaxPush, SpoolDir
	t.Cleanup(func() { MaxPush, SpoolDir = oldMax, oldSpool })
	SpoolDir = filepath.Join(t.TempDir(), "spool")

	MaxPush = 8 << 20
	out, err := e.git(local, "push", "origin", "HEAD:"+co.Ref)
	if err == nil {
		t.Fatal("push over the limit accepted")
	}
	if !strings.Contains(out+err.Error(), "413") && !strings.Contains(out+err.Error(), "too large") {
		t.Fatal("refused, but not as too large:", out, err)
	}

	MaxPush = 1 << 30
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := e.git(local, "push", "-q", "origin", "HEAD:"+co.Ref); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 16<<20 {
		t.Fatalf("taking a 48 MB push allocated %d MB", grew>>20)
	}
	if ents, _ := os.ReadDir(SpoolDir); len(ents) != 0 {
		t.Fatal("spool files left:", ents)
	}
	r := gitx.Repo{Dir: filepath.Join(e.srv.V.Root, "big")}
	if n, err := r.Line("cat-file", "-s", co.Ref+":data.bin"); err != nil || n != "50331648" {
		t.Fatal(n, err)
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"16G": 16 << 30, "8192M": 8 << 30, "500k": 500 << 10, "6GiB": 6 << 30, "1024": 1024, "2T": 2 << 40} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "G", "-1G", "lots", "0"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
