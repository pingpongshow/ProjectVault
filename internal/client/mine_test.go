package client

import (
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
