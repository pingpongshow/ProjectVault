package client

import (
	"github.com/pingpongshow/projectvault/internal/publish"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Look finds this computer's checkouts only, and what waits in each folder.
func TestLookAndCheckouts(t *testing.T) {
	e := newEnv(t)
	e.project(t, "alpha")
	e.project(t, "beta")
	e.project(t, "gamma")
	mac, _ := e.computer(t, "MacBook")
	mini, _ := e.computer(t, "Mac mini")

	a := checkout(t, mac, "alpha")
	checkout(t, mac, "beta")
	checkout(t, mini, "gamma")

	write(t, a.Dir, "new.txt", "x\n")
	write(t, a.Dir, "a.txt", "changed\n")
	o, err := mac.Look()
	if err != nil {
		t.Fatal(err)
	}
	if o.Device != "MacBook" || len(o.Projects) != 3 || len(o.Mine) != 2 {
		t.Fatalf("%+v", o)
	}
	al := o.Mine[0]
	if al.Project != "alpha" || al.Unsaved != 2 || al.NotReturned != 0 || al.Missing {
		t.Fatalf("%+v", al)
	}
	if al.Label() != "2 unsaved" || o.Mine[1].Label() != "no changes" {
		t.Fatal(al.Label(), o.Mine[1].Label())
	}

	// A local commit counts as not returned until it is handed back.
	g := gitRun{dir: a.Dir}
	if _, err := g.run("add", "-A"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.run("commit", "-q", "-m", "local"); err != nil {
		t.Fatal(err)
	}
	o, _ = mac.Look()
	if m := o.Mine[0]; m.Unsaved != 0 || m.NotReturned != 1 || m.Label() != "1 not returned" {
		t.Fatalf("%+v %s", m, m.Label())
	}

	// A folder that was deleted by hand shows as missing.
	os.RemoveAll(o.Mine[1].Folder)
	o, _ = mac.Look()
	if !o.Mine[1].Missing || !strings.Contains(o.Mine[1].Label(), "missing") {
		t.Fatalf("%+v", o.Mine[1])
	}

	// The command works from any folder, and returns from the tray work by folder.
	mac.Dir = t.TempDir()
	if _, err := mac.Checkouts(); err != nil {
		t.Fatal(err)
	}
	res, err := mac.In(a.Dir).Return("", false)
	if err != nil || res.State != "returned" || !res.Removed {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(e.v.Root, "alpha", "new.txt")); err != nil {
		t.Fatal("work not on server")
	}
	o, _ = mac.Look()
	if len(o.Mine) != 1 || o.Mine[0].Project != "beta" {
		t.Fatalf("%+v", o.Mine)
	}
}

func TestEndMissingFolder(t *testing.T) {
	e := newEnv(t)
	e.project(t, "alpha")
	mac, out := e.computer(t, "MacBook")
	co := checkout(t, mac, "alpha")

	// Still here: refused.
	if _, err := mac.End("alpha"); ExitCode(err) != ExitRefused {
		t.Fatalf("folder present: %v", err)
	}
	// Some work reached the server (handed back), then the folder was deleted.
	write(t, co.Dir, "lost.txt", "keep me\n")
	g := gitRun{dir: co.Dir}
	g.run("add", "-A")
	g.run("commit", "-q", "-m", "work")
	tok, _ := mac.Tokens.Get(e.hs.URL)
	if _, err := (gitRun{dir: co.Dir, token: tok}).run("push", "-q", e.hs.URL+"/git/alpha", "HEAD:"+co.Ref); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(co.Dir)

	ended, err := mac.End("alpha")
	if err != nil || len(ended) != 1 || !strings.HasPrefix(ended[0].Branch, "returned/") {
		t.Fatalf("%+v %v", ended, err)
	}
	if !strings.Contains(out.String(), ended[0].Branch) {
		t.Fatal(out.String())
	}
	if got := git(t, filepath.Join(e.v.Root, "alpha"), "show", ended[0].Branch+":lost.txt"); got != "keep me" {
		t.Fatal("work not kept:", got)
	}
	if o, _ := mac.Look(); len(o.Mine) != 0 {
		t.Fatalf("still listed: %+v", o.Mine)
	}
	if _, err := mac.End("alpha"); err == nil {
		t.Fatal("nothing left to end, but no error")
	}
}

func TestLineUpAgainCommand(t *testing.T) {
	e := newEnv(t)
	srv := e.project(t, "alpha")
	gh := filepath.Join(t.TempDir(), "gh.git")
	git(t, srv, "init", "-q", "--bare", gh)
	// GitHub starts with the project's own history (as a project pushed by
	// hand before it came into ProjectVault).
	git(t, srv, "push", "-q", gh, "HEAD:refs/heads/main")
	write(t, srv, ".projectvault.toml", "[public]\ngithub = \""+gh+"\"\nnever = [\"PLAN.md\"]\n")
	if _, err := e.v.SaveVersion("alpha", "Rules"); err != nil {
		t.Fatal(err)
	}
	e.srv.Publish = func(p string, dry bool) (any, error) {
		r, err := e.v.Repo(p)
		if err != nil {
			return nil, err
		}
		return publish.Publish(r, p, publish.Options{Who: publish.Identity{Name: "pub", Email: "tester@example.invalid"}, Dry: dry})
	}
	mac, _ := e.computer(t, "MacBook")
	if _, err := mac.Publish("alpha", true); err != nil { // sets the base
		t.Fatal(err)
	}
	// Someone pushes to GitHub by hand, a commit that isn't in the project.
	other := filepath.Join(t.TempDir(), "o")
	git(t, "/", "clone", "-q", gh, other)
	write(t, other, "b.txt", "b\n")
	git(t, other, "add", "-A")
	git(t, other, "commit", "-q", "-m", "by hand")
	git(t, other, "push", "-q", "origin", "HEAD")
	if _, err := mac.LineUpAgain("alpha"); ExitCode(err) != ExitRefused {
		t.Fatalf("foreign commit: %v", err)
	}
	// Brought into the project, it lines up with nothing new to publish.
	git(t, srv, "pull", "-q", "--no-rebase", "--no-edit", gh, "HEAD")
	out, err := mac.LineUpAgain("alpha")
	if err != nil || out.NewCommits != 0 {
		t.Fatalf("%+v %v", out, err)
	}
}
