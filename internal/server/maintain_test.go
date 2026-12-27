package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pingpongshow/projectvault/internal/store"
)

// checksEnv is a server with one project, "demo", with one commit.
func checksEnv(t *testing.T) (*env, func(args ...string) string) {
	e := newEnv(t)
	e.call("POST", "/api/projects", e.token, map[string]string{"name": "demo"}, nil, 201)
	r, err := e.srv.V.Repo("demo")
	if err != nil {
		t.Fatal(err)
	}
	r = r.With("GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	git := func(args ...string) string {
		t.Helper()
		out, err := r.Line(args...)
		if err != nil {
			t.Fatal(args, err)
		}
		return out
	}
	os.WriteFile(filepath.Join(r.Dir, "a.txt"), []byte("one\n"), 0o644)
	git("add", "a.txt")
	git("commit", "-qm", "one")
	return e, git
}

// objectFile is where an object is stored, made writable.
func objectFile(t *testing.T, git func(...string) string, dir, spec string) string {
	id := git("rev-parse", spec)
	p := git("rev-parse", "--git-path", "objects/"+id[:2]+"/"+id[2:])
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestChecksOnlyWhatIsDue(t *testing.T) {
	e, git := checksEnv(t)
	ctx := context.Background()
	meta := func() store.Meta { return e.srv.Store.MetaOf("demo") }
	t0 := time.Now().UTC().Truncate(time.Second)

	// New: a full check.
	e.srv.runChecks(ctx, t0, false)
	if m := meta(); !m.Health.OK || !m.FullAt.Equal(t0) || m.CheckedRefs == "" || m.Size == 0 {
		t.Fatalf("first: %+v", m)
	}
	// A restart soon after: nothing is done again.
	e.srv.runChecks(ctx, t0.Add(3*time.Hour), false)
	if m := meta(); !m.SizeAt.Equal(t0) || !m.Health.At.Equal(t0) {
		t.Fatalf("after a restart: %+v", m)
	}

	// Put the full check's day out of the way for the next few days.
	next := t0
	for next = t0; !fullDue("demo", meta(), next); next = next.Add(time.Hour) {
	}
	day := next.Add(time.Hour)
	e.srv.runChecks(ctx, day, false)
	if m := meta(); !m.FullAt.Equal(day) {
		t.Fatalf("the project's day came, no full check: %+v", m)
	}
	// Unchanged the next day: measured, not checked.
	e.srv.runChecks(ctx, day.Add(24*time.Hour), false)
	if m := meta(); !m.SizeAt.Equal(day.Add(24*time.Hour)) || !m.Health.At.Equal(day) {
		t.Fatalf("unchanged: %+v", m)
	}
	// Changed: the light check, which doesn't count as a full one.
	git("commit", "-q", "--allow-empty", "-m", "two")
	e.srv.runChecks(ctx, day.Add(48*time.Hour), false)
	if m := meta(); !m.Health.OK || !m.Health.At.Equal(day.Add(48*time.Hour)) || !m.FullAt.Equal(day) {
		t.Fatalf("changed: %+v", m)
	}
	// "Check now" is always a full one.
	e.srv.CheckProject(ctx, "demo")
	if m := meta(); m.FullAt.Equal(day) {
		t.Fatalf("check now: %+v", m)
	}
}

func TestChecksFindDamage(t *testing.T) {
	e, git := checksEnv(t)
	ctx := context.Background()
	r, _ := e.srv.V.Repo("demo")
	ok := func() bool { return e.srv.Store.MetaOf("demo").Health.OK }
	now := time.Now()
	e.srv.checkProject(ctx, "demo", now, true)
	if !ok() {
		t.Fatal("whole project failed")
	}

	// A file's stored content goes bad: the full check sees it, and the
	// following days stay full, so a light check can't call it whole.
	p := objectFile(t, git, r.Dir, "HEAD:a.txt")
	good, _ := os.ReadFile(p)
	os.WriteFile(p, []byte("garbage"), 0o644)
	e.srv.checkProject(ctx, "demo", now, true)
	if ok() {
		t.Fatal("the full check missed damage")
	}
	git("commit", "-q", "--allow-empty", "-m", "two")
	e.srv.runChecks(ctx, now.Add(25*time.Hour), false)
	if ok() {
		t.Fatal("damage was forgotten the next day")
	}
	// Mended: whole again.
	os.WriteFile(p, good, 0o644)
	e.srv.runChecks(ctx, now.Add(50*time.Hour), false)
	if !ok() {
		t.Fatal("mended, still failing")
	}

	// A missing object: the light check sees it.
	git("commit", "-q", "--allow-empty", "-m", "three")
	_ = e.srv.Store.EditMeta("demo", func(m *store.Meta) { m.FullAt = now.Add(51 * time.Hour) })
	os.Remove(p)
	e.srv.checkProject(ctx, "demo", now.Add(51*time.Hour), false)
	if m := e.srv.Store.MetaOf("demo"); m.Health.OK {
		t.Fatalf("the light check missed a missing object: %+v", m)
	}
}

// Stopping a check half-way (a restart, a closed page) isn't a problem found.
func TestStoppedCheckIsNotAProblem(t *testing.T) {
	e, _ := checksEnv(t)
	e.srv.CheckProject(context.Background(), "demo")
	before := e.srv.Store.MetaOf("demo")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.srv.CheckProject(ctx, "demo")
	if m := e.srv.Store.MetaOf("demo"); m != before {
		t.Fatalf("%+v", m)
	}
}

func TestFullChecksSpreadOut(t *testing.T) {
	// 87 projects all checked in the same minute by an older version.
	t0 := time.Date(2026, 12, 27, 3, 10, 0, 0, time.UTC)
	old := store.Meta{SizeAt: t0, Health: store.Check{At: t0, OK: true}}
	perDay := map[int]int{}
	for i := range 87 {
		name := fmt.Sprintf("project-%d", i)
		if fullDue(name, old, t0.Add(time.Hour)) && fullDue(name, old, t0) {
			t.Fatal("due at once after an update")
		}
		due := -1
		for d := 1; d <= 28; d++ {
			if fullDue(name, old, t0.Add(time.Duration(d)*24*time.Hour)) {
				due = d
				break
			}
		}
		if due < 0 {
			t.Fatalf("%s: no full check in 28 days", name)
		}
		perDay[due]++
	}
	for d, n := range perDay {
		if n > 12 {
			t.Fatalf("%d full checks on day %d", n, d)
		}
	}
}
