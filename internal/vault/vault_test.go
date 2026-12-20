package vault

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/store"
)

func newVault(t *testing.T) *Vault {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return New(filepath.Join(dir, "projects"), st, "Server", "server@example.invalid")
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

func must(t *testing.T, r gitx.Repo, args ...string) string {
	t.Helper()
	s, err := r.Line(args...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// clone makes a "computer" with a copy of the project, as projectvault would.
func clone(t *testing.T, v *Vault, name string) gitx.Repo {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if _, err := (gitx.Repo{Dir: "/"}).Run(nil, "clone", "-q", filepath.Join(v.Root, name), dir); err != nil {
		t.Fatal(err)
	}
	return gitx.Repo{Dir: dir}.With(gitx.Identity("Me", "me@example.invalid")...)
}

func commitAll(t *testing.T, r gitx.Repo, msg string) {
	t.Helper()
	must(t, r, "add", "-A")
	must(t, r, "commit", "-q", "-m", msg)
}

func hand(t *testing.T, r gitx.Repo, id string) {
	t.Helper()
	must(t, r, "push", "-q", "origin", "HEAD:"+CheckoutRef(id))
}

func setup(t *testing.T) (*Vault, string) {
	v := newVault(t)
	if err := v.Create("demo"); err != nil {
		t.Fatal(err)
	}
	srv := filepath.Join(v.Root, "demo")
	write(t, srv, "a.txt", "one\ntwo\nthree\n")
	write(t, srv, "PLAN.md", "private plan\n")
	if _, err := v.SaveVersion("demo", "Start"); err != nil {
		t.Fatal(err)
	}
	return v, srv
}

func TestNames(t *testing.T) {
	v := newVault(t)
	for _, bad := range []string{"", "../x", "a.git", ".hidden", "a/b"} {
		if v.Create(bad) == nil {
			t.Errorf("Create(%q) accepted", bad)
		}
	}
	if err := v.Create("B"); err != nil {
		t.Fatal(err)
	}
	if err := v.Create("a"); err != nil {
		t.Fatal(err)
	}
	if err := v.Create("a"); err != ErrExists {
		t.Fatalf("second create: %v", err)
	}
	names, _ := v.Names()
	if !slices.Equal(names, []string{"a", "B"}) {
		t.Fatal(names)
	}
}

func TestFastForwardReturn(t *testing.T) {
	v, srv := setup(t)
	co, others, err := v.Checkout("demo", "d1", "MacBook", "/x")
	if err != nil || len(others) != 0 {
		t.Fatal(err, others)
	}
	c := clone(t, v, "demo")
	write(t, c.Dir, "b.txt", "new\n")
	commitAll(t, c, "Add b")
	hand(t, c, co.ID)
	res, err := v.Return(co.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != store.Returned || res.Merged {
		t.Fatalf("%+v", res)
	}
	if read(t, srv, "b.txt") != "new\n" {
		t.Fatal("server files not updated")
	}
	if got := v.Checkouts("demo")[0].State; got != store.Returned {
		t.Fatal(got)
	}
	if _, err := v.Return(co.ID); err == nil {
		t.Fatal("second return accepted")
	}
}

// Server edits made while a project is out are saved first and merged with the
// returned work; nothing of either side is lost.
func TestReturnMergesServerEdits(t *testing.T) {
	v, srv := setup(t)
	co, _, _ := v.Checkout("demo", "d1", "MacBook", "")
	c := clone(t, v, "demo")
	write(t, c.Dir, "a.txt", "ONE\ntwo\nthree\n")
	commitAll(t, c, "Change first line")
	hand(t, c, co.ID)

	write(t, srv, "a.txt", "one\ntwo\nTHREE\n") // through the share, not committed
	write(t, srv, "notes.md", "server note\n")
	n, _ := v.Since("demo", co.Base)
	if n != 0 {
		t.Fatal("since before save", n)
	}

	res, err := v.Return(co.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != store.Returned || !res.Merged {
		t.Fatalf("%+v", res)
	}
	if got := read(t, srv, "a.txt"); got != "ONE\ntwo\nTHREE\n" {
		t.Fatalf("merged a.txt = %q", got)
	}
	if read(t, srv, "notes.md") != "server note\n" {
		t.Fatal("server note lost")
	}
	r, _ := v.Repo("demo")
	// Only the edit the return needed was saved; the other stays unsaved.
	if ch, _ := r.Changed(); len(ch) != 1 || ch[0] != "notes.md" {
		t.Fatal("server tree", ch)
	}
	if got := must(t, r, "log", "-1", "--format=%s", "HEAD^1"); !strings.HasPrefix(got, "Edits on the server, saved to take in a return") {
		t.Fatal("saved edit:", got)
	}
	parents := must(t, r, "log", "-1", "--format=%P")
	if len(parents) != 81 {
		t.Fatal("not a merge commit:", parents)
	}
}

func TestTwoCheckoutsAndConflict(t *testing.T) {
	v, srv := setup(t)
	co1, _, _ := v.Checkout("demo", "d1", "MacBook", "")
	co2, others, _ := v.Checkout("demo", "d2", "Mac mini", "")
	if len(others) != 1 || others[0].ID != co1.ID {
		t.Fatal("others", others)
	}
	c1 := clone(t, v, "demo")
	c2 := clone(t, v, "demo")
	write(t, c1.Dir, "a.txt", "one\nTWO-mb\nthree\n")
	commitAll(t, c1, "mb")
	write(t, c2.Dir, "a.txt", "one\nTWO-mini\nthree\n")
	write(t, c2.Dir, "c.txt", "mini only\n")
	commitAll(t, c2, "mini")

	hand(t, c1, co1.ID)
	if res, err := v.Return(co1.ID); err != nil || res.State != store.Returned {
		t.Fatal(res, err)
	}
	headAfter1 := must(t, gitx.Repo{Dir: srv}, "rev-parse", "HEAD")

	hand(t, c2, co2.ID)
	res, err := v.Return(co2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.State != store.Conflict || !slices.Equal(res.Conflicts, []string{"a.txt"}) {
		t.Fatalf("%+v", res)
	}
	if must(t, gitx.Repo{Dir: srv}, "rev-parse", "HEAD") != headAfter1 {
		t.Fatal("main moved on conflict")
	}
	if read(t, srv, "a.txt") != "one\nTWO-mb\nthree\n" {
		t.Fatal("server files changed on conflict")
	}
	// The work is on the server even though it was not taken in.
	r, _ := v.Repo("demo")
	if must(t, r, "show", CheckoutRef(co2.ID)+":c.txt") != "mini only" {
		t.Fatal("handed work not kept")
	}
	var state string
	v.Store.View(func(st *store.State) { state = st.FindCheckout(co2.ID).State })
	if state != store.Conflict {
		t.Fatal(state)
	}

	// Resolve as projectvault sync would, then return again.
	must(t, c2, "fetch", "-q", "origin", "main")
	if _, err := c2.Run(nil, "merge", "-q", "FETCH_HEAD"); err == nil {
		t.Fatal("expected local conflict")
	}
	write(t, c2.Dir, "a.txt", "one\nTWO-both\nthree\n")
	commitAll(t, c2, "Resolve")
	hand(t, c2, co2.ID)
	res, err = v.Return(co2.ID)
	if err != nil || res.State != store.Returned {
		t.Fatal(res, err)
	}
	if read(t, srv, "a.txt") != "one\nTWO-both\nthree\n" || read(t, srv, "c.txt") != "mini only\n" {
		t.Fatal("resolution not on server")
	}
}

func TestKeepAsBranchAndEnd(t *testing.T) {
	v, _ := setup(t)
	co, _, _ := v.Checkout("demo", "d1", "Mac mini", "")
	c := clone(t, v, "demo")
	write(t, c.Dir, "x.txt", "x\n")
	commitAll(t, c, "x")
	hand(t, c, co.ID)
	b, err := v.KeepAsBranch(co.ID)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := v.Repo("demo")
	if must(t, r, "show", b+":x.txt") != "x" {
		t.Fatal("branch lacks work")
	}
	b2, _ := v.KeepAsBranch(co.ID)
	if b2 == b {
		t.Fatal("branch name reused")
	}
	if _, err := v.End(co.ID); err != nil {
		t.Fatal(err)
	}
	if h, _ := r.Resolve(CheckoutRef(co.ID)); h == "" {
		t.Fatal("ended checkout lost its ref")
	}
}

func TestEmptyProjectReturn(t *testing.T) {
	v := newVault(t)
	if err := v.Create("empty"); err != nil {
		t.Fatal(err)
	}
	co, _, err := v.Checkout("empty", "d1", "MacBook", "")
	if err != nil || co.Base != "" {
		t.Fatal(err, co)
	}
	c := clone(t, v, "empty")
	write(t, c.Dir, "first.txt", "hi\n")
	commitAll(t, c, "First")
	must(t, c, "push", "-q", "origin", "HEAD:"+CheckoutRef(co.ID))
	res, err := v.Return(co.ID)
	if err != nil || res.State != store.Returned {
		t.Fatal(res, err)
	}
	if read(t, filepath.Join(v.Root, "empty"), "first.txt") != "hi\n" {
		t.Fatal("not on server")
	}
}

func TestFinishImportRefusesNonEmpty(t *testing.T) {
	v, srv := setup(t)
	r := clone(t, v, "demo")
	must(t, r, "push", "-q", "origin", "HEAD:"+ImportRef+"heads/main")
	if err := v.FinishImport("demo", "main"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("got %v", err)
	}
	// An empty project with unsaved files is refused too.
	if err := v.Create("fresh"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(v.Root, "fresh"), "x.txt", "x\n")
	if err := v.FinishImport("fresh", "main"); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("got %v", err)
	}
	_ = srv
}

func TestEndKeepsUnreturnedWork(t *testing.T) {
	v, _ := setup(t)
	co, _, _ := v.Checkout("demo", "d1", "Mac mini", "")
	c := clone(t, v, "demo")
	write(t, c.Dir, "y.txt", "y\n")
	commitAll(t, c, "y")
	hand(t, c, co.ID)
	b, err := v.End(co.ID)
	if err != nil || !strings.HasPrefix(b, "returned/") {
		t.Fatalf("%q %v", b, err)
	}
	r, _ := v.Repo("demo")
	if must(t, r, "show", b+":y.txt") != "y" {
		t.Fatal("work not kept")
	}
	// Nothing handed back: nothing to keep.
	co2, _, _ := v.Checkout("demo", "d1", "Mac mini", "")
	if b, err := v.End(co2.ID); err != nil || b != "" {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := v.End(co2.ID); err != nil {
		t.Fatal("ending twice:", err)
	}
}

// The server's copy keeps files byte for byte, whatever .gitattributes says,
// and nothing is committed until a version is saved.
func TestServerCopyByteExact(t *testing.T) {
	v, srv := setup(t)
	write(t, srv, ".gitattributes", "* text=auto eol=lf\n")
	write(t, srv, "win.txt", "one\r\ntwo\r\n")
	if _, err := v.SaveVersion("demo", "crlf file"); err != nil {
		t.Fatal(err)
	}
	r, _ := v.Repo("demo")
	if got := must(t, r, "cat-file", "blob", "HEAD:win.txt"); got != "one\r\ntwo\r" {
		t.Fatalf("blob = %q", got)
	}
	if ch, _ := r.Changed(); len(ch) != 0 {
		t.Fatal("phantom edits:", ch)
	}
	co, _, err := v.Checkout("demo", "d1", "MacBook", "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, srv, "share.txt", "unsaved\n")
	if _, _, err := v.Checkout("demo", "d2", "mini", ""); err != nil {
		t.Fatal(err)
	}
	if h, _ := r.Head(); h != co.Base {
		t.Fatal("a checkout committed the server's edits")
	}
}

func TestRemoveEmpty(t *testing.T) {
	v := newVault(t)
	if err := v.Create("blank"); err != nil {
		t.Fatal(err)
	}
	if err := v.RemoveEmpty("blank"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Repo("blank"); err == nil {
		t.Fatal("still there")
	}
	v2, srv2 := setup(t)
	if err := v2.RemoveEmpty("demo"); err != ErrNotEmptyProject {
		t.Fatal("removed a project with history:", err)
	}
	if err := v2.Create("files"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(srv2), "files"), "x.txt", "kept\n")
	if err := v2.RemoveEmpty("files"); err != ErrNotEmptyProject {
		t.Fatal("removed a project with files:", err)
	}
}
