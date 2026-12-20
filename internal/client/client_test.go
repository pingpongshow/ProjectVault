package client

import (
	"bytes"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/server"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

func TestMain(m *testing.M) {
	// Keep the user's own git settings out of the tests; git here runs with
	// an identity from the environment and an empty global config.
	tmp, err := os.MkdirTemp("", "projectvault-test-")
	if err != nil {
		panic(err)
	}
	global := filepath.Join(tmp, "gitconfig")
	_ = os.WriteFile(global, []byte("[init]\n\tdefaultBranch = main\n"), 0o600)
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   global,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "Tester", "GIT_AUTHOR_EMAIL": "tester@example.invalid",
		"GIT_COMMITTER_NAME": "Tester", "GIT_COMMITTER_EMAIL": "tester@example.invalid",
		"PROJECTVAULT_CONFIG_DIR": filepath.Join(tmp, "unused-config"),
	} {
		os.Setenv(k, v)
	}
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

type env struct {
	srv *server.Server
	hs  *httptest.Server
	v   *vault.Vault
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New(filepath.Join(dir, "projects"), st, "Server", "server@example.invalid")
	srv := server.New(v)
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return &env{srv: srv, hs: hs, v: v}
}

// project makes a project on the server with a few files.
func (e *env) project(t *testing.T, name string) string {
	t.Helper()
	if err := e.v.Create(name); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(e.v.Root, name)
	write(t, dir, "a.txt", "one\ntwo\nthree\n")
	write(t, dir, ".gitignore", "*.log\n")
	if _, err := e.v.SaveVersion(name, "Start"); err != nil {
		t.Fatal(err)
	}
	return dir
}

// computer signs a new "computer" in, approving its code as the owner would.
func (e *env) computer(t *testing.T, device string) (*Client, *bytes.Buffer) {
	t.Helper()
	cfgDir := filepath.Join(t.TempDir(), "config")
	var out bytes.Buffer
	c := &Client{
		ConfigDir: cfgDir,
		Config:    Config{Folder: filepath.Join(t.TempDir(), "ProjectVault")},
		Tokens:    FileTokens{Path: filepath.Join(cfgDir, "token")},
		Out:       &out,
		Dir:       t.TempDir(),
		PollEvery: 20 * time.Millisecond,
		PollFor:   10 * time.Second,
	}
	done := make(chan error, 1)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			code := ""
			e.srv.Store.View(func(st *store.State) {
				for _, p := range st.Pending {
					if p.Name == device && p.Token == "" {
						code = p.Code
					}
				}
			})
			if code != "" {
				done <- e.srv.ApproveDevice(code)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		done <- errors.New("no pending sign-in showed up")
	}()
	res, err := c.Login(e.hs.URL, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res.Device != device {
		t.Fatalf("signed in as %q", res.Device)
	}
	return c, &out
}

func write(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// checkout checks name out and points the client at the folder.
func checkout(t *testing.T, c *Client, name string) *CheckoutResult {
	t.Helper()
	res, err := c.Checkout(name, "")
	if err != nil {
		t.Fatal(err)
	}
	c.Dir = res.Dir
	return res
}

func serverRepo(e *env, name string) gitx.Repo { return gitx.Repo{Dir: filepath.Join(e.v.Root, name)} }

func checkoutState(e *env, id string) string {
	var s string
	e.srv.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil {
			s = c.State
		}
	})
	return s
}

func TestLogin(t *testing.T) {
	e := newEnv(t)
	c, out := e.computer(t, "MacBook")
	if !strings.Contains(out.String(), "Approve code ") || !strings.Contains(out.String(), e.hs.URL+"/settings#devices") {
		t.Fatalf("output: %q", out.String())
	}
	tok, err := c.Tokens.Get(e.hs.URL)
	if err != nil || !strings.HasPrefix(tok, "pvt_") {
		t.Fatalf("token %v", err)
	}
	if strings.Contains(out.String(), tok) {
		t.Fatal("token printed")
	}
	fi, err := os.Stat(filepath.Join(c.ConfigDir, "token"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal("token file", fi.Mode(), err)
	}
	cfg, err := LoadConfig(c.ConfigDir)
	if err != nil || cfg.Server != e.hs.URL || cfg.Device != "MacBook" {
		t.Fatalf("%+v %v", cfg, err)
	}
	b, _ := os.ReadFile(filepath.Join(c.ConfigDir, "config.toml"))
	if strings.Contains(string(b), tok) {
		t.Fatal("token in config")
	}
}

func TestCheckoutAndReturn(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, out := e.computer(t, "MacBook")
	ps, err := c.List()
	if err != nil || len(ps) != 1 || ps[0].Name != "demo" {
		t.Fatal(ps, err)
	}
	res := checkout(t, c, "demo")
	if !strings.Contains(out.String(), "Checked out demo to ") {
		t.Fatal(out.String())
	}
	if read(t, res.Dir, "a.txt") != "one\ntwo\nthree\n" {
		t.Fatal("not cloned")
	}
	meta := read(t, filepath.Join(res.Dir, ".git"), "projectvault.json")
	if !strings.Contains(meta, res.Checkout) || !strings.Contains(meta, e.hs.URL) {
		t.Fatal(meta)
	}
	gitCfg := read(t, filepath.Join(res.Dir, ".git"), "config")
	tok, _ := c.Tokens.Get(e.hs.URL)
	if strings.Contains(gitCfg, tok) || strings.Contains(meta, tok) {
		t.Fatal("token stored in the checkout")
	}
	// A second checkout into the same (now full) folder is refused.
	if _, err := c.Checkout("demo", res.Dir); err == nil {
		t.Fatal("checked out into a non-empty folder")
	}
	if _, err := c.Checkout("nope", ""); err == nil {
		t.Fatal("checked out a missing project")
	}

	write(t, res.Dir, "a.txt", "one\nTWO\nthree\n")
	write(t, res.Dir, "new/b.txt", "bee\n")
	write(t, res.Dir, "debug.log", "ignored\n")
	r, err := c.Return("", false)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "returned" || r.Merged || !r.Committed || !r.Removed {
		t.Fatalf("%+v", r)
	}
	if exists(res.Dir) {
		t.Fatal("folder not removed")
	}
	if read(t, srvDir, "a.txt") != "one\nTWO\nthree\n" || read(t, srvDir, "new/b.txt") != "bee\n" {
		t.Fatal("server files not updated")
	}
	if exists(filepath.Join(srvDir, "debug.log")) {
		t.Fatal("ignored file handed back")
	}
	if got := checkoutState(e, res.Checkout); got != "returned" {
		t.Fatal(got)
	}
	subj, _ := serverRepo(e, "demo").Line("log", "-1", "--format=%s %an")
	if subj != "Work from MacBook Tester" {
		t.Fatal(subj)
	}
}

func TestReturnKeep(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	write(t, res.Dir, "k.txt", "kept\n")
	r, err := c.Return("Add k", true)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "returned" || r.Removed || r.Kept == "" {
		t.Fatalf("%+v", r)
	}
	if read(t, res.Dir, "k.txt") != "kept\n" || read(t, srvDir, "k.txt") != "kept\n" {
		t.Fatal("work missing")
	}
	if subj, _ := serverRepo(e, "demo").Line("log", "-1", "--format=%s"); subj != "Add k" {
		t.Fatal(subj)
	}
	// The checkout is closed now; returning again says so.
	if _, err := c.Return("", false); err == nil || ExitCode(err) != ExitError {
		t.Fatal("second return:", err)
	}
}

func TestConflictSyncResolve(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	mb, _ := e.computer(t, "MacBook")
	mini, miniOut := e.computer(t, "Mac mini")
	r1 := checkout(t, mb, "demo")
	r2 := checkout(t, mini, "demo")
	if len(r2.Others) != 1 || r2.Others[0].Device != "MacBook" {
		t.Fatal("others", r2.Others)
	}
	if !strings.Contains(miniOut.String(), "Also out on: MacBook (since ") {
		t.Fatal(miniOut.String())
	}

	write(t, r1.Dir, "a.txt", "one\nTWO-mb\nthree\n")
	if _, err := mb.Return("", false); err != nil {
		t.Fatal(err)
	}

	write(t, r2.Dir, "a.txt", "one\nTWO-mini\nthree\n")
	write(t, r2.Dir, "c.txt", "mini only\n")
	_, err := mini.Return("", false)
	if ExitCode(err) != ExitRefused {
		t.Fatal("want refused, got", err)
	}
	var ce *Error
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "Your work is safe on the server (checkout "+r2.Checkout+")") {
		t.Fatal(err)
	}
	rr := ce.Result.(*ReturnResult)
	if rr.State != "conflict" || !slices.Equal(rr.Conflicts, []string{"a.txt"}) || rr.Removed {
		t.Fatalf("%+v", rr)
	}
	if !exists(filepath.Join(r2.Dir, "c.txt")) {
		t.Fatal("folder not kept")
	}
	if s, _ := serverRepo(e, "demo").Line("show", "refs/projectvault/checkouts/"+r2.Checkout+":c.txt"); s != "mini only" {
		t.Fatal("work not on the server ref:", s)
	}
	if read(t, srvDir, "a.txt") != "one\nTWO-mb\nthree\n" {
		t.Fatal("server changed on conflict")
	}

	st, err := mini.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "conflict" || !slices.Equal(st.Conflicts, []string{"a.txt"}) || st.ServerAhead != 1 || st.Next != "projectvault sync, fix, projectvault return" {
		t.Fatalf("%+v", st)
	}

	_, err = mini.Sync()
	if ExitCode(err) != ExitRefused {
		t.Fatal("sync: want refused, got", err)
	}
	sr := err.(*Error).Result.(*SyncResult)
	if sr.Result != "conflict" || !slices.Equal(sr.Conflicts, []string{"a.txt"}) {
		t.Fatalf("%+v", sr)
	}
	// A second sync mid-merge is refused too.
	if _, err := mini.Sync(); ExitCode(err) != ExitRefused {
		t.Fatal("second sync:", err)
	}
	st, _ = mini.Status()
	if !st.Merging || !slices.Equal(st.Unmerged, []string{"a.txt"}) || !slices.Equal(st.Markers, []string{"a.txt"}) {
		t.Fatalf("%+v", st)
	}

	// Markers left in: refused, nothing pushed.
	_, err = mini.Return("", false)
	if ExitCode(err) != ExitRefused || !strings.Contains(err.Error(), "a.txt") {
		t.Fatal("return with markers:", err)
	}
	// Even after git add, markers still refuse.
	if _, err := (gitRun{dir: r2.Dir}).run("add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := mini.Return("", false); ExitCode(err) != ExitRefused {
		t.Fatal("return with staged markers:", err)
	}

	write(t, r2.Dir, "a.txt", "one\nTWO-both\nthree\n")
	r, err := mini.Return("", false)
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "returned" || !r.Removed {
		t.Fatalf("%+v", r)
	}
	if read(t, srvDir, "a.txt") != "one\nTWO-both\nthree\n" || read(t, srvDir, "c.txt") != "mini only\n" {
		t.Fatal("resolution not on the server")
	}
	// The merge commit made by sync carries the user's own identity.
	who, _ := serverRepo(e, "demo").Line("log", "--merges", "-1", "--format=%an", "HEAD")
	if who != "Tester" {
		t.Fatal("merge by", who)
	}
}

// Markers committed by hand are still caught when the server reported a clash.
func TestReturnRefusesCommittedMarkers(t *testing.T) {
	e := newEnv(t)
	e.project(t, "demo")
	mb, _ := e.computer(t, "MacBook")
	mini, _ := e.computer(t, "Mac mini")
	r1 := checkout(t, mb, "demo")
	r2 := checkout(t, mini, "demo")
	write(t, r1.Dir, "a.txt", "one\nX\nthree\n")
	if _, err := mb.Return("", false); err != nil {
		t.Fatal(err)
	}
	write(t, r2.Dir, "a.txt", "one\nY\nthree\n")
	if _, err := mini.Return("", false); ExitCode(err) != ExitRefused {
		t.Fatal(err)
	}
	if _, err := mini.Sync(); ExitCode(err) != ExitRefused {
		t.Fatal(err)
	}
	g := gitRun{dir: r2.Dir}
	if _, err := g.run("commit", "-q", "-am", "oops"); err != nil {
		t.Fatal(err)
	}
	if _, err := mini.Return("", false); ExitCode(err) != ExitRefused {
		t.Fatal("committed markers accepted:", err)
	}
}

func TestStatusShowsServerEdits(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, out := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")

	write(t, srvDir, "server-note.md", "from the share\n")
	write(t, res.Dir, "local.txt", "x\n")
	out.Reset()
	st, err := c.Status()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.ServerEdits, []string{"server-note.md"}) || !slices.Equal(st.Uncommitted, []string{"local.txt"}) ||
		st.NotHandedBack != 0 || st.State != "open" {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(out.String(), "Edited on the server, not saved yet: server-note.md") {
		t.Fatal(out.String())
	}
	g := gitRun{dir: res.Dir}
	if _, err := g.run("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.run("commit", "-q", "-m", "local"); err != nil {
		t.Fatal(err)
	}
	st, _ = c.Status()
	if st.NotHandedBack != 1 || len(st.Uncommitted) != 0 {
		t.Fatalf("%+v", st)
	}
	// Returning takes in the local work; the server's unsaved edit in another
	// file stays there, unsaved (nothing commits it by itself).
	r, err := c.Return("", false)
	if err != nil || r.State != "returned" || r.Merged || !r.Removed {
		t.Fatalf("%+v %v", r, err)
	}
	if read(t, srvDir, "local.txt") != "x\n" || read(t, srvDir, "server-note.md") != "from the share\n" {
		t.Fatal("lost something")
	}
	if ch, _ := serverRepo(e, "demo").Changed(); !slices.Equal(ch, []string{"server-note.md"}) {
		t.Fatal("server edits:", ch)
	}
}

func TestSyncTakesServerChanges(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	mb, _ := e.computer(t, "MacBook")
	mini, _ := e.computer(t, "Mac mini")
	r1 := checkout(t, mb, "demo")
	r2 := checkout(t, mini, "demo")
	write(t, r1.Dir, "mb.txt", "mb\n")
	if _, err := mb.Return("", false); err != nil {
		t.Fatal(err)
	}
	write(t, r2.Dir, "mini.txt", "mini\n") // uncommitted: sync commits it first
	s, err := mini.Sync()
	if err != nil || s.Result != "merged" || s.Took != 1 || !s.SavedLocal {
		t.Fatalf("%+v %v", s, err)
	}
	if read(t, r2.Dir, "mb.txt") != "mb\n" {
		t.Fatal("not synced")
	}
	if s, err := mini.Sync(); err != nil || s.Result != "up-to-date" {
		t.Fatalf("%+v %v", s, err)
	}
	if st, _ := mini.Status(); st.ServerAhead != 0 {
		t.Fatalf("%+v", st)
	}
	if r, err := mini.Return("", false); err != nil || r.State != "returned" {
		t.Fatal(r, err)
	}
	if read(t, srvDir, "mini.txt") != "mini\n" {
		t.Fatal("not returned")
	}
}

// If the checks after a return fail, the folder stays.
func TestFailedVerificationKeepsFolder(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, dir string)
	}{
		{"server lacks HEAD", func(t *testing.T, dir string) {
			write(t, dir, "late.txt", "late\n")
			g := gitRun{dir: dir}
			if _, err := g.run("add", "-A"); err != nil {
				t.Fatal(err)
			}
			if _, err := g.run("commit", "-q", "-m", "late"); err != nil {
				t.Fatal(err)
			}
		}},
		{"leftover file", func(t *testing.T, dir string) {
			write(t, dir, "late.txt", "late\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.project(t, "demo")
			c, _ := e.computer(t, "MacBook")
			res := checkout(t, c, "demo")
			write(t, res.Dir, "w.txt", "work\n")
			c.beforeVerify = func(dir string) { tc.do(t, dir) }
			r, err := c.Return("", false)
			if err != nil {
				t.Fatal(err)
			}
			if r.State != "returned" || r.Removed || r.Kept == "" {
				t.Fatalf("%+v", r)
			}
			if read(t, res.Dir, "late.txt") != "late\n" {
				t.Fatal("folder not kept")
			}
		})
	}
}

func TestEmptyProject(t *testing.T) {
	e := newEnv(t)
	if err := e.v.Create("fresh"); err != nil {
		t.Fatal(err)
	}
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "fresh")
	if s, err := c.Sync(); err != nil || s.Result != "nothing-on-server" {
		t.Fatalf("%+v %v", s, err)
	}
	write(t, res.Dir, "first.txt", "hi\n")
	r, err := c.Return("", false)
	if err != nil || r.State != "returned" || !r.Removed {
		t.Fatalf("%+v %v", r, err)
	}
	if read(t, filepath.Join(e.v.Root, "fresh"), "first.txt") != "hi\n" {
		t.Fatal("not on the server")
	}
}

type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }
func (r refusal) Refused() bool { return true }

func TestPublishOpenConfig(t *testing.T) {
	e := newEnv(t)
	e.project(t, "demo")
	c, out := e.computer(t, "MacBook")
	e.srv.Publish = func(project string, dry bool) (any, error) {
		res := PublishResult{GitHub: "https://github.invalid/x/" + project, Branch: "main", NewCommits: 2}
		if !dry {
			res.Findings = []Finding{{Path: "a.go", Line: 12, Kind: "access token", Key: "abc123:access token"}}
			return res, refusal{"the check found 1 thing"}
		}
		return res, nil
	}
	p, err := c.Publish("demo", true)
	if err != nil || p.NewCommits != 2 || !p.DryRun {
		t.Fatal(p, err)
	}
	out.Reset()
	_, err = c.Publish("demo", false)
	if ExitCode(err) != ExitRefused {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "a.go:12 access token") || !strings.Contains(out.String(), ".projectvault-allow: abc123:access token") {
		t.Fatal(out.String())
	}
	// Inside a checkout the name is optional.
	res := checkout(t, c, "demo")
	_ = res
	if p, err := c.Publish("", true); err != nil || p.Project != "demo" {
		t.Fatal(p, err)
	}
	var opened string
	c.Open = func(u string) error { opened = u; return nil }
	if _, err := c.OpenPage(""); err != nil || opened != e.hs.URL+"/p/demo" {
		t.Fatal(opened, err)
	}

	v := "~/Work/PV"
	if _, err := c.ConfigCmd("folder", &v); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	cfg, _ := LoadConfig(c.ConfigDir)
	if cfg.Folder != filepath.Join(home, "Work/PV") || cfg.Server != e.hs.URL {
		t.Fatalf("%+v", cfg)
	}
	bad := "ftp://x"
	if _, err := c.ConfigCmd("server", &bad); err == nil {
		t.Fatal("bad server accepted")
	}
	if _, err := c.ConfigCmd("colour", nil); err == nil {
		t.Fatal("unknown key accepted")
	}
	m, err := c.ConfigCmd("", nil)
	if err != nil || m["device"] != "MacBook" {
		t.Fatal(m, err)
	}
}

func TestFileTokens(t *testing.T) {
	f := FileTokens{Path: filepath.Join(t.TempDir(), "d", "token")}
	if tok, err := f.Get("http://a"); err != nil || tok != "" {
		t.Fatal(tok, err)
	}
	for i, s := range []string{"http://a", "http://b", "http://a"} {
		if err := f.Set(s, fmt.Sprintf("pvt_%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	a, _ := f.Get("http://a")
	b, _ := f.Get("http://b")
	if a != "pvt_2" || b != "pvt_1" {
		t.Fatal(a, b)
	}
	fi, _ := os.Stat(f.Path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode())
	}
}

// return --empty hands the work back, deletes everything inside the folder,
// hidden files included, and keeps the folder; checkout then fills it again,
// also from inside it with ".".
func TestReturnEmptyThenCheckoutAgain(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, out := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	write(t, res.Dir, "new.txt", "new\n")
	write(t, res.Dir, ".hidden/x", "hidden\n")
	write(t, res.Dir, "debug.log", "ignored\n")
	r, err := c.ReturnWith("Add new", ReturnOptions{Empty: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.State != "returned" || !r.Emptied || r.Removed || r.Kept != "" {
		t.Fatalf("%+v", r)
	}
	if fi, err := os.Stat(res.Dir); err != nil || !fi.IsDir() {
		t.Fatal("folder gone:", err)
	}
	if ents, _ := os.ReadDir(res.Dir); len(ents) != 0 {
		t.Fatal("folder not empty:", ents)
	}
	if read(t, srvDir, "new.txt") != "new\n" || read(t, srvDir, ".hidden/x") != "hidden\n" {
		t.Fatal("server missing the work")
	}
	if !strings.Contains(out.String(), "Emptied") {
		t.Fatal(out.String())
	}

	// Finder may have left a .DS_Store; checkout "." from inside fills it.
	write(t, res.Dir, ".DS_Store", "finder\n")
	c.Dir = res.Dir
	again, err := c.Checkout("demo", ".")
	if err != nil {
		t.Fatal(err)
	}
	if again.Dir != res.Dir || again.Checkout == res.Checkout {
		t.Fatalf("%+v", again)
	}
	if read(t, res.Dir, "new.txt") != "new\n" || read(t, res.Dir, "a.txt") != "one\ntwo\nthree\n" {
		t.Fatal("not filled in place")
	}
	if st, err := c.Status(); err != nil || st.Checkout != again.Checkout {
		t.Fatal(st, err)
	}

	// And the whole cycle again, with checkout's default folder.
	if _, err := c.ReturnWith("", ReturnOptions{Empty: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Checkout("demo", ""); err == nil {
		// The default folder is <checkout folder>/demo, which is res.Dir.
		if !exists(filepath.Join(res.Dir, "a.txt")) {
			t.Fatal("default checkout didn't fill the folder")
		}
	} else {
		t.Fatal(err)
	}
}

func TestCheckoutRefusesNonEmptyFolder(t *testing.T) {
	e := newEnv(t)
	e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	dir := filepath.Join(t.TempDir(), "here")
	write(t, dir, ".DS_Store", "x")
	write(t, dir, "mine.txt", "mine\n")
	if _, err := c.Checkout("demo", dir); err == nil || !strings.Contains(err.Error(), "isn't empty") {
		t.Fatal(err)
	}
	if read(t, dir, "mine.txt") != "mine\n" || !exists(filepath.Join(dir, ".DS_Store")) {
		t.Fatal("touched the folder")
	}
}

func TestReturnEmptyRefusals(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")

	if _, err := c.ReturnWith("", ReturnOptions{Keep: true, Empty: true}); err == nil {
		t.Fatal("--keep with --empty")
	}

	// A git repository of its own inside the checkout: its files would be
	// lost, so nothing is handed back and nothing is deleted.
	nested := filepath.Join(res.Dir, "vendor", "lib")
	write(t, nested, "lib.go", "package lib\n")
	gitIn(t, nested, "init", "-q")
	gitIn(t, nested, "add", "-A")
	gitIn(t, nested, "commit", "-q", "-m", "lib")
	write(t, res.Dir, "a.txt", "changed\n")
	_, err := c.ReturnWith("", ReturnOptions{Empty: true})
	if ExitCode(err) != ExitRefused || !strings.Contains(err.Error(), "vendor/lib") {
		t.Fatal(err)
	}
	if read(t, res.Dir, "a.txt") != "changed\n" || !exists(filepath.Join(nested, "lib.go")) {
		t.Fatal("files touched")
	}
	if read(t, srvDir, "a.txt") != "one\ntwo\nthree\n" {
		t.Fatal("handed back anyway")
	}
	if got := checkoutState(e, res.Checkout); got != "open" {
		t.Fatal(got)
	}
	// Without it, the same return goes through.
	os.RemoveAll(filepath.Join(res.Dir, "vendor"))
	if r, err := c.ReturnWith("", ReturnOptions{Empty: true}); err != nil || !r.Emptied {
		t.Fatal(r, err)
	}
	if read(t, srvDir, "a.txt") != "changed\n" {
		t.Fatal("not handed back")
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := (gitRun{dir: dir}).run(args...); err != nil {
		t.Fatal(err)
	}
}

// A plain return keeps the folder when a git repository of its own inside it
// went to the server only as a pointer.
func TestReturnKeepsFolderWithNestedRepo(t *testing.T) {
	e := newEnv(t)
	e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	nested := filepath.Join(res.Dir, "lib")
	write(t, nested, "lib.go", "package lib\n")
	gitIn(t, nested, "init", "-q")
	gitIn(t, nested, "add", "-A")
	gitIn(t, nested, "commit", "-q", "-m", "lib")
	r, err := c.Return("", false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Removed || !strings.Contains(r.Kept, "lib") || !exists(filepath.Join(nested, "lib.go")) {
		t.Fatalf("%+v", r)
	}
}

// Files git ignores would go with the folder: return --empty (and plain
// return) hands them back as private files, with never-public rules; build
// output goes with the folder.
func TestReturnEmptyKeepsIgnoredFiles(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	write(t, res.Dir, ".gitignore", "*.log\nsecret.md\nnotes/\n.env\nnode_modules/\n")
	write(t, res.Dir, "secret.md", "private\n")
	write(t, res.Dir, "notes/a.md", "note\n")
	write(t, res.Dir, ".env", "TOKEN=x\n")
	write(t, res.Dir, "debug.log", "build\n")
	write(t, res.Dir, "node_modules/x/i.js", "junk\n")
	r, err := c.ReturnWith("", ReturnOptions{Empty: true})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Emptied || strings.Join(r.Private, ",") != ".env,notes,secret.md" {
		t.Fatalf("%+v", r)
	}
	if read(t, srvDir, "secret.md") != "private\n" || read(t, srvDir, "notes/a.md") != "note\n" || read(t, srvDir, ".env") != "TOKEN=x\n" {
		t.Fatal("ignored files not on the server")
	}
	if exists(filepath.Join(srvDir, "debug.log")) || exists(filepath.Join(srvDir, "node_modules")) {
		t.Fatal("build output handed back")
	}
	// .env is never public by default; the others got rules.
	rules := read(t, srvDir, ".projectvault.toml")
	if !strings.Contains(rules, `"/secret.md"`) || !strings.Contains(rules, `"/notes/"`) || strings.Contains(rules, ".env") {
		t.Fatal(rules)
	}
}

func TestReturnKeepsIgnoredFilesWithRules(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	write(t, srvDir, ".projectvault.toml", "# rules\n[public]\ngithub = \"\"\nnever = [\n  \"/PLAN.md\", # the plan\n]\n")
	write(t, srvDir, ".gitignore", "*.log\nPLAN.md\nmine.txt\n")
	if _, err := e.v.SaveVersion("demo", "Rules"); err != nil {
		t.Fatal(err)
	}
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	write(t, res.Dir, "PLAN.md", "plan\n")
	write(t, res.Dir, "mine.txt", "mine\n")
	r, err := c.Return("", false)
	if err != nil || !r.Removed {
		t.Fatal(r, err)
	}
	if read(t, srvDir, "PLAN.md") != "plan\n" || read(t, srvDir, "mine.txt") != "mine\n" {
		t.Fatal("not handed back")
	}
	want := "# rules\n[public]\ngithub = \"\"\nnever = [\n  \"/PLAN.md\", # the plan\n  \"/mine.txt\",\n]\n"
	if got := read(t, srvDir, ".projectvault.toml"); got != want {
		t.Fatalf("%q", got)
	}
}

func TestReturnRefusesIgnoredFilesItCantHandBack(t *testing.T) {
	e := newEnv(t)
	srvDir := e.project(t, "demo")
	c, _ := e.computer(t, "MacBook")
	res := checkout(t, c, "demo")
	write(t, res.Dir, ".gitignore", "*.log\ndata/\nrepos/\n")
	write(t, res.Dir, "data/big.bin", "")
	if err := os.Truncate(filepath.Join(res.Dir, "data/big.bin"), MaxPrivate+1); err != nil {
		t.Fatal(err)
	}
	for _, empty := range []bool{true, false} {
		_, err := c.ReturnWith("", ReturnOptions{Empty: empty})
		if ExitCode(err) != ExitRefused || !strings.Contains(err.Error(), "data") {
			t.Fatal(err)
		}
	}
	os.RemoveAll(filepath.Join(res.Dir, "data"))
	nested := filepath.Join(res.Dir, "repos", "lib")
	write(t, nested, "lib.go", "package lib\n")
	gitIn(t, nested, "init", "-q")
	if _, err := c.ReturnWith("", ReturnOptions{Empty: true}); ExitCode(err) != ExitRefused || !strings.Contains(err.Error(), "repos") {
		t.Fatal(err)
	}
	// Nothing was handed back or deleted.
	if exists(filepath.Join(srvDir, ".gitignore")) && strings.Contains(read(t, srvDir, ".gitignore"), "data/") {
		t.Fatal("handed back anyway")
	}
	if !exists(filepath.Join(nested, "lib.go")) || checkoutState(e, res.Checkout) != "open" {
		t.Fatal("changed")
	}
	// --keep hands back what git tracks and leaves the rest in place.
	r, err := c.ReturnWith("", ReturnOptions{Keep: true})
	if err != nil || len(r.Private) != 0 || !exists(filepath.Join(nested, "lib.go")) {
		t.Fatal(r, err)
	}
}

func TestAddNever(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "# ProjectVault: public rules. This file is never public.\n[public]\nnever = [\n  \"/x\",\n]\n"},
		{"[public]\nbranch = \"main\"\n", "[public]\nnever = [\n  \"/x\",\n]\nbranch = \"main\"\n"},
		{"[public]\nnever = []\n", "[public]\nnever = [\n  \"/x\",\n]\n"},
		{"[public]\nnever = [\"/a]b\", \"/c\"]\n", "[public]\nnever = [\"/a]b\", \"/c\",\n  \"/x\",\n]\n"},
	} {
		got, err := addNever(tc.in, []string{"/x"})
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v", tc.in, got, err)
		}
	}
}

// return, status and sync can name the checkout instead of running in it.
func TestByName(t *testing.T) {
	e := newEnv(t)
	e.project(t, "demo")
	c, _ := e.computer(t, "mac")
	res, err := c.Checkout("demo", "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, res.Dir, "a.txt", "named\n")
	elsewhere := c.In(t.TempDir())
	if _, err := elsewhere.ByName("nope"); err == nil || !strings.Contains(err.Error(), "isn't checked out") {
		t.Fatal(err)
	}
	cc, err := elsewhere.ByName("demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cc.ReturnWith("by name", ReturnOptions{}); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(e.v.Root, "demo"), "a.txt") != "named\n" || exists(res.Dir) {
		t.Fatal("not returned by name")
	}
}

// checkout --lean leaves large files on the server; work on the rest is
// returned as usual and the large files stay as they are.
func TestLeanCheckout(t *testing.T) {
	e := newEnv(t)
	srv := e.project(t, "demo")
	big := strings.Repeat("x", 3000)
	write(t, srv, "data/big file#1.bin", big)
	if _, err := e.v.SaveVersion("demo", "big"); err != nil {
		t.Fatal(err)
	}
	old := LeanSize
	LeanSize = 1000
	defer func() { LeanSize = old }()
	c, out := e.computer(t, "mac")
	res, err := c.CheckoutWith("demo", "", CheckoutOptions{Lean: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Lean) != 1 || exists(filepath.Join(res.Dir, "data", "big file#1.bin")) || !exists(filepath.Join(res.Dir, "a.txt")) {
		t.Fatalf("%+v\n%s", res, out)
	}
	write(t, res.Dir, "a.txt", "lean\n")
	c.Dir = res.Dir
	if _, err := c.ReturnWith("lean work", ReturnOptions{}); err != nil {
		t.Fatal(err)
	}
	if read(t, srv, "a.txt") != "lean\n" || read(t, srv, "data/big file#1.bin") != big {
		t.Fatal("lean return lost something")
	}
}
