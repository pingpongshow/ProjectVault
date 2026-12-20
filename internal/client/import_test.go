package client

import (
	"archive/zip"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fingerprint lists every file under dir with its mode, size and content hash,
// to show that an import didn't change its source.
func fingerprint(t *testing.T, dir string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		line := fmt.Sprintf("%s %v %d %d", rel, fi.Mode(), fi.Size(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" %x", sha256.Sum256(b))
		}
		lines = append(lines, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// master makes a project folder as it might be on the Desktop: history, an
// uncommitted change, a new file, ignored private notes, build output.
func master(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "Gadget")
	write(t, dir, "main.go", "package main\n")
	write(t, dir, ".gitignore", "PLAN.md\nnotes/\nbuild/\n.DS_Store\n")
	git(t, dir, "init", "-q", "-b", "main")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "First")
	write(t, dir, "main.go", "package main\n\nfunc main() {}\n")
	git(t, dir, "commit", "-q", "-am", "Second")
	git(t, dir, "tag", "v1")
	git(t, dir, "branch", "idea")
	git(t, dir, "remote", "add", "origin", "https://github.com/someone/gadget.git")
	write(t, dir, "main.go", "package main\n\nfunc main() { println(1) }\n") // not committed
	write(t, dir, "new.txt", "new\n")                                        // not added
	write(t, dir, "PLAN.md", "private plan\n")
	write(t, dir, "notes/a.md", "note\n")
	write(t, dir, "build/out.bin", "junk\n")
	write(t, dir, ".DS_Store", "x")
	return dir
}

func TestImportFolder(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	src := master(t)
	before := fingerprint(t, src)

	res, err := c.Import(src, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if after := fingerprint(t, src); after != before {
		t.Fatalf("the source changed:\n%s\n---\n%s", before, after)
	}
	if res.Name != "Gadget" || res.Commits != 2 || res.Uncommitted != 2 || res.GitHub != "https://github.com/someone/gadget" {
		t.Fatalf("result: %+v", res)
	}
	srv := filepath.Join(e.v.Root, "Gadget")
	// History came across: the two commits, then the uncommitted work, then the private files.
	log := git(t, srv, "log", "--format=%s")
	if log != "Private files into history\nWork not yet committed\nSecond\nFirst" {
		t.Fatalf("log:\n%s", log)
	}
	if git(t, srv, "rev-parse", "v1") == "" || git(t, srv, "rev-parse", "--verify", "refs/heads/idea") == "" {
		t.Fatal("tag or branch missing")
	}
	if read(t, srv, "PLAN.md") != "private plan\n" || read(t, srv, "notes/a.md") != "note\n" || read(t, srv, "new.txt") != "new\n" {
		t.Fatal("files missing on the server")
	}
	if exists(filepath.Join(srv, "build")) || exists(filepath.Join(srv, ".DS_Store")) {
		t.Fatal("build output was imported")
	}
	rules := read(t, srv, ".projectvault.toml")
	for _, want := range []string{`"/PLAN.md"`, `"/notes/"`, `github = "https://github.com/someone/gadget"`, `branch = "main"`} {
		if !strings.Contains(rules, want) {
			t.Fatalf("rules lack %s:\n%s", want, rules)
		}
	}
	if out := git(t, srv, "for-each-ref", "refs/projectvault/"); out != "" {
		t.Fatalf("import refs left: %s", out)
	}
	// The project is usable: it can be checked out.
	checkout(t, c, "Gadget")

	// A second import under the same name is refused.
	if _, err := c.Import(src, ImportOptions{}); ExitCode(err) != ExitRefused {
		t.Fatalf("second import: %v", err)
	}
}

func TestImportDryRunAndUnsure(t *testing.T) {
	e := newEnv(t)
	c, out := e.computer(t, "mac")
	src := master(t)
	big := make([]byte, MaxPrivate+1)
	if err := os.WriteFile(filepath.Join(src, "PLAN.md"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	// A nested repository nobody ignored.
	write(t, filepath.Join(src, "tool"), "x.sh", "echo\n")
	git(t, filepath.Join(src, "tool"), "init", "-q")
	before := fingerprint(t, src)

	res, err := c.Import(src, ImportOptions{Dry: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unsure) != 2 || !strings.Contains(out.String(), "need a choice") {
		t.Fatalf("unsure: %+v\n%s", res.Unsure, out)
	}
	if exists(filepath.Join(e.v.Root, "Gadget")) {
		t.Fatal("a dry run made the project")
	}
	// Without a choice it's refused, and nothing is made.
	if _, err := c.Import(src, ImportOptions{}); ExitCode(err) != ExitRefused {
		t.Fatalf("no choice: %v", err)
	}
	if exists(filepath.Join(e.v.Root, "Gadget")) {
		t.Fatal("a refused import made the project")
	}
	// Asked: keep the tool, leave the big plan.
	ask := func(q string) bool { return strings.Contains(q, "tool") }
	res, err = c.Import(src, ImportOptions{Ask: ask})
	if err != nil {
		t.Fatal(err)
	}
	srv := filepath.Join(e.v.Root, "Gadget")
	if read(t, srv, "tool/x.sh") != "echo\n" || exists(filepath.Join(srv, "PLAN.md")) {
		t.Fatal("choices not followed")
	}
	if mode := git(t, srv, "ls-files", "-s", "tool/x.sh"); !strings.HasPrefix(mode, "100") {
		t.Fatalf("tool went in as %q", mode)
	}
	if fingerprint(t, src) != before {
		t.Fatal("the source changed")
	}
}

func TestImportSeparateGitDirAndZip(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")

	// History kept in a git folder outside the working folder.
	work := filepath.Join(t.TempDir(), "Thing")
	write(t, work, "a.txt", "a\n")
	gd := filepath.Join(t.TempDir(), "Thing-github.git")
	git(t, work, "--git-dir="+gd, "--work-tree=.", "init", "-q", "-b", "main")
	git(t, work, "--git-dir="+gd, "--work-tree=.", "add", "a.txt")
	git(t, work, "--git-dir="+gd, "--work-tree=.", "commit", "-q", "-m", "Kept apart")
	beforeWork, beforeGD := fingerprint(t, work), fingerprint(t, gd)
	if _, err := c.Import(work, ImportOptions{GitDir: gd}); err != nil {
		t.Fatal(err)
	}
	if fingerprint(t, work) != beforeWork || fingerprint(t, gd) != beforeGD {
		t.Fatal("the source changed")
	}
	srv := filepath.Join(e.v.Root, "Thing")
	if log := git(t, srv, "log", "--format=%s"); log != "Private files into history\nKept apart" {
		t.Fatalf("log:\n%s", log)
	}

	// A zip with one top folder and no history.
	zp := filepath.Join(t.TempDir(), "Old Tool.zip")
	f, err := os.Create(zp)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, text := range map[string]string{"OldTool/readme.txt": "hi\n", "OldTool/src/x.c": "int x;\n", "__MACOSX/._x": "junk"} {
		w, _ := zw.Create(name)
		w.Write([]byte(text))
	}
	zw.Close()
	f.Close()
	res, err := c.Import(zp, ImportOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Name != "Old-Tool" || res.History != "none" {
		t.Fatalf("result: %+v", res)
	}
	srv = filepath.Join(e.v.Root, "Old-Tool")
	if read(t, srv, "src/x.c") != "int x;\n" || exists(filepath.Join(srv, "__MACOSX")) {
		t.Fatal("zip contents wrong")
	}
	if log := git(t, srv, "log", "--format=%s"); log != "Private files into history\nImported" {
		t.Fatalf("log:\n%s", log)
	}

	// A zip entry that escapes is refused.
	bad := filepath.Join(t.TempDir(), "bad.zip")
	f, _ = os.Create(bad)
	zw = zip.NewWriter(f)
	w, _ := zw.Create("../evil.txt")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()
	if _, err := c.Import(bad, ImportOptions{}); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("bad zip: %v", err)
	}
}

func TestImportEach(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	dir := t.TempDir()
	write(t, filepath.Join(dir, "One"), "a.txt", "1\n")
	write(t, filepath.Join(dir, "Two"), "b.txt", "2\n")
	write(t, dir, "skip.txt", "not a project\n")
	res, err := c.ImportEach(dir, ImportOptions{})
	if err != nil || len(res) != 2 {
		t.Fatalf("each: %v %d", err, len(res))
	}
	for _, n := range []string{"One", "Two"} {
		if !exists(filepath.Join(e.v.Root, n, ".projectvault.toml")) {
			t.Fatalf("%s not imported", n)
		}
	}
}

func TestImportNeverAndLocks(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	src := master(t)
	write(t, src, "TESTED.md", "what was tried\n")   // not ignored, not tracked
	write(t, src, "test/hw/restarts-1.txt", "log\n") // the same
	write(t, src, ".git/index.lock", "")             // a commit under way in the original
	before := fingerprint(t, src)
	res, err := c.Import(src, ImportOptions{Never: []string{"/TESTED.md", "test/hw/restarts-*.txt"}, GitHub: "https://github.com/someone/other"})
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint(t, src) != before {
		t.Fatal("the source changed")
	}
	srv := filepath.Join(e.v.Root, "Gadget")
	rules := read(t, srv, ".projectvault.toml")
	for _, want := range []string{`"/TESTED.md"`, `"test/hw/restarts-*.txt"`, `"https://github.com/someone/other"`} {
		if !strings.Contains(rules, want) {
			t.Fatalf("rules lack %s:\n%s", want, rules)
		}
	}
	// They went in with the private files, not with the work not yet committed.
	if out := git(t, srv, "show", "--name-only", "--format=", "HEAD~1"); strings.Contains(out, "TESTED.md") || strings.Contains(out, "restarts") {
		t.Fatalf("committed as ordinary work: %s", out)
	}
	if read(t, srv, "TESTED.md") != "what was tried\n" || res.GitHub != "https://github.com/someone/other" {
		t.Fatal("TESTED.md missing")
	}
}

// A push over 1 MB is sent chunked; the server must take it.
func TestImportLargePush(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	src := filepath.Join(t.TempDir(), "Big")
	big := make([]byte, 3<<20)
	rand.Read(big)
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "blob.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Import(src, ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(e.v.Root, "Big", "blob.bin")); err != nil || fi.Size() != 3<<20 {
		t.Fatalf("blob: %v", err)
	}
}

func TestImportRulesNotRepeated(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	src := master(t)
	res, err := c.Import(src, ImportOptions{Dry: true, Never: []string{"/PLAN.md", "/notes/", "/PLAN.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Rules, " ") != "/PLAN.md /notes/" {
		t.Fatalf("rules: %q", res.Rules)
	}
}

// A private folder, or a new folder, that holds git repositories (at any
// depth) brings their files in as plain files and their history as a bundle.
func TestImportFolderHoldingRepos(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	src := master(t)
	repo := func(dir, file, text string) {
		write(t, dir, file, text)
		git(t, dir, "init", "-q", "-b", "main")
		git(t, dir, "add", "-A")
		git(t, dir, "commit", "-q", "-m", "in "+filepath.Base(dir))
	}
	repo(filepath.Join(src, "notes", "web"), "index.html", "<p>web</p>\n")      // in an ignored folder
	repo(filepath.Join(src, "notes", "deep", "er", "fw"), "fw.c", "int x;\n")   // deeper
	repo(filepath.Join(src, "extras", "lib"), "lib.py", "x = 1\n")              // asked about, kept private
	repo(filepath.Join(src, "extras", "lib", "sub"), "sub.txt", "inside lib\n") // a repo inside a repo
	before := fingerprint(t, src)

	res, err := c.Import(src, ImportOptions{Unsure: "private"})
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint(t, src) != before {
		t.Fatal("the source changed")
	}
	srv := filepath.Join(e.v.Root, "Gadget")
	for f, want := range map[string]string{
		"notes/web/index.html": "<p>web</p>\n", "notes/deep/er/fw/fw.c": "int x;\n",
		"extras/lib/lib.py": "x = 1\n", "extras/lib/sub/sub.txt": "inside lib\n",
	} {
		if read(t, srv, f) != want {
			t.Fatalf("%s missing on the server", f)
		}
	}
	if links := git(t, srv, "ls-files", "-s"); strings.Contains(links, "160000") {
		t.Fatalf("stored as pointers:\n%s", links)
	}
	want := []string{"extras/lib/.git.bundle", "extras/lib/sub/.git.bundle", "notes/deep/er/fw/.git.bundle", "notes/web/.git.bundle"}
	if strings.Join(res.Histories, ",") != strings.Join(want, ",") {
		t.Fatalf("histories: %v", res.Histories)
	}
	// Each bundle holds its own repository's history, and it is tracked.
	for _, b := range want {
		if git(t, srv, "ls-files", b) != b {
			t.Fatalf("%s not in history", b)
		}
		dst := filepath.Join(t.TempDir(), "x")
		git(t, filepath.Dir(dst), "clone", "-q", filepath.Join(srv, b), dst)
		if got := git(t, dst, "log", "--format=%s"); got != "in "+filepath.Base(filepath.Dir(filepath.Join(srv, b))) {
			t.Fatalf("%s: %q", b, got)
		}
	}
	// The bundles are inside private folders, so no rule of their own.
	rules := read(t, srv, ".projectvault.toml")
	if !strings.Contains(rules, `"/extras/lib/"`) || !strings.Contains(rules, `"/notes/"`) || strings.Contains(rules, "bundle") {
		t.Fatal(rules)
	}
}

// A shallow clone gets the rest of its history from origin; --github ”
// keeps origin's address out; a nested repository's files go in byte for
// byte even when its .gitattributes would rewrite line endings.
func TestImportShallowGitHubAndNestedCRLF(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	origin := filepath.Join(t.TempDir(), "origin")
	write(t, origin, "a.txt", "1\n")
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "-q", "-m", "one")
	for _, n := range []string{"2", "3"} {
		write(t, origin, "a.txt", n+"\n")
		git(t, origin, "commit", "-q", "-am", n)
	}
	src := filepath.Join(t.TempDir(), "Shallow")
	git(t, filepath.Dir(src), "clone", "-q", "--depth", "1", "file://"+origin, src)
	git(t, src, "remote", "set-url", "--push", "origin", "https://github.com/stranger/thing.git")
	nested := filepath.Join(src, "vendor", "w")
	write(t, nested, ".gitattributes", "* text=auto eol=lf\n")
	write(t, nested, "win.txt", "a\r\nb\r\n")
	git(t, nested, "init", "-q", "-b", "main")
	git(t, nested, "-c", "core.autocrlf=false", "add", "-A")
	git(t, nested, "commit", "-q", "-m", "w")
	before := fingerprint(t, src)

	res, err := c.Import(src, ImportOptions{Unsure: "private", GitHubSet: true})
	if err != nil {
		t.Fatal(err)
	}
	if fingerprint(t, src) != before {
		t.Fatal("the source changed")
	}
	srv := filepath.Join(e.v.Root, "Shallow")
	if n := git(t, srv, "rev-list", "--count", "HEAD"); n < "4" { // one, 2, 3 + import commits
		t.Fatal("history count", n)
	}
	if root := git(t, srv, "rev-list", "--max-parents=0", "HEAD"); git(t, srv, "log", "-1", "--format=%s", root) != "one" {
		t.Fatal("first commit missing")
	}
	if res.GitHub != "" || strings.Contains(read(t, srv, ".projectvault.toml"), "github.com") {
		t.Fatal("github taken from origin despite --github ''")
	}
	blob := git(t, srv, "cat-file", "-p", "HEAD:vendor/w/win.txt")
	if blob != "a\r\nb" {
		t.Fatalf("not byte for byte: %q", blob)
	}
}

func TestImportShallowWithoutOriginRefused(t *testing.T) {
	e := newEnv(t)
	c, _ := e.computer(t, "mac")
	origin := filepath.Join(t.TempDir(), "origin")
	write(t, origin, "a.txt", "1\n")
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "add", "-A")
	git(t, origin, "commit", "-q", "-m", "one")
	write(t, origin, "a.txt", "2\n")
	git(t, origin, "commit", "-q", "-am", "two")
	src := filepath.Join(t.TempDir(), "Gone")
	git(t, filepath.Dir(src), "clone", "-q", "--depth", "1", "file://"+origin, src)
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	_, err := c.Import(src, ImportOptions{})
	if err == nil || !strings.Contains(err.Error(), "shallow clone") {
		t.Fatal(err)
	}
	if _, err := e.v.Repo("Gone"); err == nil {
		t.Fatal("an empty project was left behind")
	}
}
