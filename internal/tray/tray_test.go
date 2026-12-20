package tray

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pingpongshow/projectvault/internal/client"
)

func labels(items []Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Label)
	}
	return out
}

func find(items []Item, prefix string) *Item {
	for i := range items {
		if strings.HasPrefix(items[i].Label, prefix) {
			return &items[i]
		}
	}
	return nil
}

func TestModel(t *testing.T) {
	o := &client.Overview{
		Server: "http://server:7700", Device: "MacBook",
		Mine: []client.Mine{
			{Project: "alpha", Checkout: "c1", Folder: "/w/alpha", State: "open", Unsaved: 3, NotReturned: 1},
			{Project: "beta", Checkout: "c2", Folder: "/w/beta", State: "conflict", Conflicts: []string{"x"}},
			{Project: "gone", Checkout: "c3", Folder: "/w/gone", State: "open", Missing: true},
		},
		Projects: []client.Project{{Name: "alpha"}, {Name: "beta"}, {Name: "gone"}, {Name: "zeta"}, {Name: "delta"}},
	}
	items := Model(o, nil, true, nil)
	a := find(items, "alpha")
	if a == nil || a.Label != "alpha — 3 unsaved · 1 not returned" {
		t.Fatal(labels(items))
	}
	if got := labels(a.Children); strings.Join(got, "|") != "Return|Return, keep empty folder|"+FolderWord()+"|Open in Claude|Open web page" {
		t.Fatal(got)
	}
	if e := a.Children[1].Action; e.Kind != DoEmpty || e.Folder != "/w/alpha" {
		t.Fatal(e)
	}
	if a.Children[0].Action.Kind != DoReturn || a.Children[0].Action.Folder != "/w/alpha" {
		t.Fatal(a.Children[0].Action)
	}
	if b := find(items, "beta"); b.Label != "beta — conflict" {
		t.Fatal(b.Label)
	}
	if g := find(items, "gone"); len(g.Children) != 3 || !g.Children[0].Disabled || g.Children[1].Action.Kind != DoEnd {
		t.Fatal(g.Children)
	}
	co := find(items, "Check out")
	if got := strings.Join(labels(co.Children), ","); got != "delta,zeta" {
		t.Fatal(got)
	}
	if l := find(items, "Start at login"); !l.Checkbox || !l.Checked {
		t.Fatal(l)
	}
	if Conflicts(o)["c2"] != "beta" || len(Conflicts(o)) != 1 {
		t.Fatal(Conflicts(o))
	}

	// Errors.
	items = Model(nil, errors.New("not signed in: run projectvault login <server-url>"), false, nil)
	if items[0].Label != "Not signed in: run projectvault login" || find(items, "Check out") != nil {
		t.Fatal(labels(items))
	}
	if find(items, "Open web page").Disabled != true {
		t.Fatal("home enabled without a server")
	}
	items = Model(nil, errors.New("dial tcp: refused"), false, nil)
	if items[0].Label != "Can't reach the server" {
		t.Fatal(labels(items))
	}
	items = Model(&client.Overview{Server: "s", Projects: []client.Project{{Name: "a"}}}, nil, false, nil)
	if items[0].Label != "Nothing checked out here" {
		t.Fatal(labels(items))
	}
}

func TestLoginFiles(t *testing.T) {
	home := t.TempDir()
	p := LoginPaths{Home: home, Exe: `/Applications/Project Vault/projectvault`}
	for _, goos := range []string{"darwin", "linux"} {
		if err := p.set(goos, true); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p.LoginFile(goos))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "Project Vault/projectvault") || !strings.Contains(string(b), "tray") {
			t.Fatal(string(b))
		}
		if err := p.set(goos, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p.LoginFile(goos)); err == nil {
			t.Fatal("not removed")
		}
		if err := p.set(goos, false); err != nil {
			t.Fatal("removing twice:", err)
		}
	}
	if f := p.LoginFile("darwin"); f != filepath.Join(home, "Library/LaunchAgents/com.pingpongshow.projectvault.tray.plist") {
		t.Fatal(f)
	}
	amp := LoginPaths{Home: home, Exe: "/a&b/<x>"}
	if s := amp.LoginText("darwin"); !strings.Contains(s, "/a&amp;b/&lt;x&gt;") {
		t.Fatal(s)
	}
}

func TestClaudeCommand(t *testing.T) {
	dir := `/w/it's "here"`
	mac, _ := ClaudeCommand("darwin", dir, func(string) bool { return false })
	if mac.Args[len(mac.Args)-1] != dir {
		t.Fatal("folder not passed as an argument:", mac.Args)
	}
	for _, a := range mac.Args[:len(mac.Args)-1] {
		if strings.Contains(a, "here") {
			t.Fatal("folder inside the script")
		}
	}
	win, _ := ClaudeCommand("windows", `C:\w\a b`, nil)
	if strings.Join(win.Args, " ") != `cmd /c start Claude /D C:\w\a b cmd /k claude` {
		t.Fatal(win.Args)
	}
	lin, _ := ClaudeCommand("linux", "/w/a", func(n string) bool { return n == "konsole" })
	if lin.Args[0] != "konsole" || lin.Args[2] != "/w/a" {
		t.Fatal(lin.Args)
	}
	if _, err := ClaudeCommand("linux", "/w/a", func(string) bool { return false }); err == nil {
		t.Fatal("no terminal accepted")
	}
}

func TestICO(t *testing.T) {
	png := []byte("\x89PNG fake")
	ico := ICO(png, 64)
	var hdr [3]uint16
	binary.Read(bytes.NewReader(ico), binary.LittleEndian, &hdr)
	if hdr != [3]uint16{0, 1, 1} || ico[6] != 64 || !bytes.Equal(ico[22:], png) {
		t.Fatalf("% x", ico[:22])
	}
	if binary.LittleEndian.Uint32(ico[18:22]) != 22 || binary.LittleEndian.Uint32(ico[14:18]) != uint32(len(png)) {
		t.Fatal("offsets")
	}
}

func TestInstallCLI(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "ProjectVault.app", "Contents", "MacOS", "projectvault")
	os.MkdirAll(filepath.Dir(exe), 0o755)
	os.WriteFile(exe, []byte("x"), 0o755)
	ro := filepath.Join(root, "ro")
	os.MkdirAll(ro, 0o555)
	taken := filepath.Join(root, "taken")
	os.MkdirAll(taken, 0o755)
	os.WriteFile(filepath.Join(taken, "projectvault"), []byte("other"), 0o755)
	local := filepath.Join(root, "home", ".local", "bin") // missing: made
	dirs := []string{ro, taken, local}
	exe, _ = filepath.EvalSymlinks(exe)

	if c := LookCLI(exe, dirs); c.Linked != "" {
		t.Fatalf("linked before: %+v", c)
	}
	p, err := InstallCLI(exe, dirs)
	if err != nil || p != filepath.Join(local, "projectvault") {
		t.Fatalf("install: %q %v", p, err)
	}
	if b, _ := os.ReadFile(filepath.Join(taken, "projectvault")); string(b) != "other" {
		t.Fatal("replaced another program")
	}
	if c := LookCLI(exe, dirs); c.Linked != p {
		t.Fatalf("look: %+v", c)
	}
	items := Model(&client.Overview{Server: "s"}, nil, false, &CLI{Exe: exe})
	found := false
	for _, it := range items {
		if it.Label == "Install command-line tool" && it.Action.Kind == DoCLI {
			found = true
		}
	}
	if !found {
		t.Fatal("no install item")
	}
}

func TestMissingFolderOffersEnd(t *testing.T) {
	o := &client.Overview{Server: "s", Mine: []client.Mine{{Project: "marquee", Checkout: "c1", Folder: "/gone", Missing: true}}}
	items := Model(o, nil, false, nil)
	var co *Item
	for i := range items {
		if strings.HasPrefix(items[i].Label, "marquee") {
			co = &items[i]
		}
	}
	if co == nil {
		t.Fatal("no checkout item")
	}
	found := false
	for _, c := range co.Children {
		if c.Action != nil && c.Action.Kind == DoEnd && c.Action.Project == "marquee" {
			found = true
		}
		if c.Action != nil && (c.Action.Kind == DoReturn || c.Action.Kind == DoEmpty || c.Action.Kind == DoFolder) {
			t.Fatal("offers", c.Label, "for a missing folder")
		}
	}
	if !found {
		t.Fatal("no End item")
	}
}
