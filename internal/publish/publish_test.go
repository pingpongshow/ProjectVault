package publish

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pingpongshow/projectvault/internal/gitx"
)

var who = Identity{"pingpongshow", "238887038+pingpongshow@users.noreply.github.com"}

func run(t *testing.T, r gitx.Repo, args ...string) string {
	t.Helper()
	s, err := r.Line(args...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repo(t *testing.T, dir string) gitx.Repo {
	r := gitx.Repo{Dir: dir}.With(gitx.Identity("Owner", "owner@example.invalid")...)
	os.MkdirAll(dir, 0o755)
	run(t, r, "init", "-q", "-b", "main")
	return r
}

func commit(t *testing.T, r gitx.Repo, msg string) string {
	t.Helper()
	run(t, r, "add", "-A")
	run(t, r, "commit", "-q", "-m", msg)
	return run(t, r, "rev-parse", "HEAD")
}

func bare(t *testing.T) string {
	d := filepath.Join(t.TempDir(), "github.git")
	run(t, gitx.Repo{Dir: "/"}, "init", "-q", "--bare", "-b", "main", d)
	return d
}

func files(t *testing.T, r gitx.Repo, rev string) string {
	return strings.ReplaceAll(run(t, r, "ls-tree", "-r", "--name-only", rev), "\n", " ")
}

func rulesFor(url string) string {
	return "[public]\ngithub = \"" + url + "\"\nnever = [\"PLAN.md\", \"planning/\", \"private/\"]\n"
}

func TestMatcher(t *testing.T) {
	m := NewMatcher([]string{"PLAN.md", "planning/", "/top.txt", "docs/**/secret*", "*.private.*", "!.env.example"})
	cases := map[string]bool{
		"PLAN.md": true, "sub/PLAN.md": true, "PLAN.mdx": false,
		"planning/a.md": true, "x/planning/b": true, "planning": false,
		"top.txt": true, "a/top.txt": false,
		"docs/a/b/secret1": true, "docs/secret": true, "secret": false,
		"a.private.go": true, ".env": true, ".env.local": true, ".env.example": false,
		"keys/server.key": true, RulesFile: true, "main.go": false,
	}
	for p, want := range cases {
		if got := m.Private(p); got != want {
			t.Errorf("Private(%q) = %v", p, got)
		}
	}
}

func TestMessage(t *testing.T) {
	in := "Fix map\n\nMore words.\n\nCo-Authored-By: Someone <a@b.c>\n🤖 Generated with [Claude Code](https://x)\n"
	if got := Message(in); got != "Fix map\n\nMore words.\n" {
		t.Fatalf("%q", got)
	}
}

// A new project: the public history holds every commit, without the private
// files, and is the same each time it is built.
func TestNewProjectDeterministic(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "main.go", "package main\n")
	put(t, r.Dir, "PLAN.md", "plan\n")
	commit(t, r, "First")
	put(t, r.Dir, "planning/x.md", "only private\n")
	commit(t, r, "Private only")
	put(t, r.Dir, "main.go", "package main\n\nfunc main() {}\n")
	commit(t, r, "Second\n\nCo-Authored-By: Bot <bot@example.invalid>")

	h1, err := Build(r, who, "main", Base{})
	if err != nil {
		t.Fatal(err)
	}
	if n := run(t, r, "rev-list", "--count", h1); n != "2" {
		t.Fatal("public commits:", n)
	}
	if f := files(t, r, h1); f != "main.go" {
		t.Fatal(f)
	}
	if a := run(t, r, "log", "--format=%an <%ae>|%cn <%ce>|%B", h1); strings.Contains(a, "Owner") || strings.Contains(a, "Co-Authored") {
		t.Fatal(a)
	}
	// Rebuild from nothing: same commits.
	gitDir := filepath.Join(r.Dir, ".git")
	os.Remove(filepath.Join(gitDir, "projectvault-public.map"))
	run(t, r, "update-ref", "-d", PublicRef("main"))
	h2, err := Build(r, who, "main", Base{})
	if err != nil || h2 != h1 {
		t.Fatal("not deterministic", h1, h2, err)
	}
	// And in a fresh clone of the private repo.
	c := gitx.Repo{Dir: filepath.Join(t.TempDir(), "c")}
	run(t, gitx.Repo{Dir: "/"}, "clone", "-q", r.Dir, c.Dir)
	h3, err := Build(c, who, "main", Base{})
	if err != nil || h3 != h1 {
		t.Fatal("clone differs", h1, h3, err)
	}

	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed || res.Base != "new" {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	if run(t, g, "rev-parse", "main") != h1 {
		t.Fatal("github tip")
	}
	// More work, published as a fast-forward.
	put(t, r.Dir, "b.go", "package main\n")
	put(t, r.Dir, "PLAN.md", "more plan\n")
	commit(t, r, "Third")
	res, err = Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed || res.NewCommits != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if ok, _ := g.IsAncestor(h1, run(t, g, "rev-parse", "main")); !ok {
		t.Fatal("not a fast-forward")
	}
	res, err = Publish(r, "p", Options{Who: who})
	if err != nil || res.Pushed || res.Note == "" {
		t.Fatalf("again: %+v %v", res, err)
	}
}

// A project whose history already is GitHub's (private files were only
// ignored): publishing continues GitHub's history with no seam.
func TestLineUpSameHistory(t *testing.T) {
	gh := bare(t)
	pub := repo(t, filepath.Join(t.TempDir(), "old"))
	put(t, pub.Dir, "main.go", "package main\n")
	put(t, pub.Dir, ".gitignore", "PLAN.md\nprivate/\n")
	commit(t, pub, "Old public work")
	run(t, pub, "push", "-q", gh, "main")
	oldTip := run(t, pub, "rev-parse", "HEAD")

	// Import: the same history plus the private files.
	put(t, pub.Dir, "PLAN.md", "plan\n")
	put(t, pub.Dir, "private/tool.sh", "echo hi\n")
	put(t, pub.Dir, ".gitignore", "")
	put(t, pub.Dir, RulesFile, rulesFor(gh))
	commit(t, pub, "Private files into history")

	res, err := Publish(pub, "p", Options{Who: who})
	if err != nil || res.Base != "same" {
		t.Fatalf("%+v %v", res, err)
	}
	// The import commit changes only .gitignore publicly.
	put(t, pub.Dir, "main.go", "package main\n// more\n")
	commit(t, pub, "Real change")
	res, err = Publish(pub, "p", Options{Who: who})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	tip := run(t, g, "rev-parse", "main")
	if ok, _ := g.IsAncestor(oldTip, tip); !ok {
		t.Fatal("GitHub history not continued")
	}
	if f := files(t, g, tip); strings.Contains(f, "PLAN") || strings.Contains(f, "private") || strings.Contains(f, RulesFile) {
		t.Fatal("private files public:", f)
	}
}

// Histories that differ (Marquee): refused until lined up, then one commit
// brings GitHub in line, as a fast-forward.
func TestLineUpDiverged(t *testing.T) {
	gh := bare(t)
	other := repo(t, filepath.Join(t.TempDir(), "gh"))
	put(t, other.Dir, "a.txt", "github version\n")
	commit(t, other, "GitHub side")
	run(t, other, "push", "-q", gh, "main")
	ghTip := run(t, other, "rev-parse", "HEAD")

	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, "a.txt", "local version\n")
	put(t, r.Dir, "PLAN.md", "plan\n")
	put(t, r.Dir, RulesFile, rulesFor(gh))
	commit(t, r, "Local side")

	_, err := Publish(r, "p", Options{Who: who})
	var ref *Refusal
	if !errors.As(err, &ref) {
		t.Fatal("expected refusal, got", err)
	}
	if kind, err := LineUp(r, "p", "", true); err != nil || kind != "lined-up" {
		t.Fatal(kind, err)
	}
	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	if run(t, g, "show", "main:a.txt") != "local version" {
		t.Fatal("not lined up")
	}
	if run(t, g, "rev-parse", "main~1") != ghTip {
		t.Fatal("not on top of GitHub's tip")
	}
	if run(t, g, "log", "-1", "--format=%s", "main") != LineUpMessage {
		t.Fatal("message")
	}
}

func TestGitHubMovedRefused(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "a.txt", "a\n")
	commit(t, r, "A")
	if _, err := Publish(r, "p", Options{Who: who}); err != nil {
		t.Fatal(err)
	}
	// Someone edits on github.com.
	w := gitx.Repo{Dir: filepath.Join(t.TempDir(), "w")}.With(gitx.Identity("Web", "web@example.invalid")...)
	run(t, gitx.Repo{Dir: "/"}, "clone", "-q", gh, w.Dir)
	put(t, w.Dir, "web.txt", "x\n")
	commit(t, w, "Web edit")
	run(t, w, "push", "-q", "origin", "main")
	before := run(t, gitx.Repo{Dir: gh}, "rev-parse", "main")

	put(t, r.Dir, "a.txt", "b\n")
	commit(t, r, "B")
	_, err := Publish(r, "p", Options{Who: who})
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "didn't come from here") {
		t.Fatal(err)
	}
	if run(t, gitx.Repo{Dir: gh}, "rev-parse", "main") != before {
		t.Fatal("GitHub changed")
	}
}

// Made-up private network addresses for the check's tests, put together at
// run time so this file itself holds none.
var (
	fakeLAN  = strings.Join([]string{"10", "0", "0", "5"}, ".")
	fakeHome = strings.Join([]string{"192", "168", "1", "20"}, ".")
)

func TestCheckFindingsAndAllow(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "conf.go", "package conf\n\nconst token = \"ghp_"+strings.Repeat("a", 36)+"\"\n")
	put(t, r.Dir, "readme.md", "Server at "+fakeLAN+", ask Alex Example.\nMail me@example.org or 1+x@users.noreply.github.com\n")
	put(t, r.Dir, "notes/todo.md", "x\n")
	commit(t, r, "Leaky")

	res, err := Publish(r, "p", Options{Who: who, Words: []string{"alex example"}, Dry: true})
	var ref *Refusal
	if !errors.As(err, &ref) {
		t.Fatal("expected refusal:", err)
	}
	kinds := map[string]string{}
	for _, f := range res.Findings {
		kinds[f.Path+" "+f.Kind] = f.Key
	}
	for _, want := range []string{"conf.go access token", "readme.md private network address", "readme.md private word", "notes/todo.md planning file"} {
		if _, ok := kinds[want]; !ok {
			t.Errorf("missing %q in %v", want, kinds)
		}
	}
	if _, ok := kinds["readme.md email address"]; ok {
		t.Error("example/noreply emails flagged")
	}
	if strings.Contains(run(t, gitx.Repo{Dir: gh}, "for-each-ref"), "main") {
		t.Fatal("pushed despite findings")
	}
	// Fix the token, allow the rest.
	put(t, r.Dir, "conf.go", "package conf\n")
	var allow []string
	for k, key := range kinds {
		if !strings.HasPrefix(k, "conf.go") {
			allow = append(allow, `"`+key+`"`)
		}
	}
	// The token is still in the first public commit's history, so history must
	// not carry it: drop that commit by starting the project over.
	r2 := repo(t, filepath.Join(t.TempDir(), "p2"))
	put(t, r2.Dir, RulesFile, rulesFor(gh)+"allow = ["+strings.Join(allow, ", ")+"]\n")
	put(t, r2.Dir, "conf.go", "package conf\n")
	put(t, r2.Dir, "readme.md", "Server at "+fakeLAN+", ask Alex Example.\nMail me@example.org or 1+x@users.noreply.github.com\n")
	put(t, r2.Dir, "notes/todo.md", "x\n")
	commit(t, r2, "Clean")
	res, err = Publish(r2, "p", Options{Who: who, Words: []string{"alex example"}})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestPlanningMarkerAndMessage(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "copied.md", "<!-- internal-planning-"+"do-not-publish -->\n")
	commit(t, r, "Talk to "+fakeHome+" about it")
	res, err := Publish(r, "p", Options{Who: who, Dry: true})
	if err == nil {
		t.Fatal("not refused")
	}
	got := map[string]bool{}
	for _, f := range res.Findings {
		got[f.Path+" "+f.Kind] = true
	}
	if !got["copied.md planning marker"] || !got["(message) private network address"] {
		t.Fatal(got)
	}
}

// A path made private after the import, in a commit not yet on GitHub,
// must not appear in any public commit.
func TestNewestRulesForUnpublished(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, "main.go", "package main\n")
	put(t, r.Dir, "notes.txt", "public notes\n")
	commit(t, r, "Public work")
	run(t, r, "push", "-q", gh, "main")

	put(t, r.Dir, "samples/voice.wav", "copyrighted\n")
	put(t, r.Dir, "main.go", "package main\n// changed\n")
	commit(t, r, "Work not yet committed")
	put(t, r.Dir, RulesFile, rulesFor(gh))
	commit(t, r, "Private files into history")
	if res, err := Publish(r, "p", Options{Who: who, Dry: true}); err != nil || res.Base != "same" {
		t.Fatalf("%+v %v", res, err)
	}
	// Only later is it made private.
	put(t, r.Dir, RulesFile, strings.Replace(rulesFor(gh), `"private/"]`, `"private/", "/samples/"]`, 1))
	commit(t, r, "Public rules changed")

	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	if out := run(t, g, "log", "--all", "--format=%h", "--", "samples"); out != "" {
		t.Fatalf("samples went public in %s", out)
	}

	// Once pushed, history stays: hiding notes.txt now removes it in a new
	// commit, and the push is still a fast-forward.
	pushed := run(t, g, "rev-parse", "main")
	put(t, r.Dir, RulesFile, strings.Replace(rulesFor(gh), `"private/"]`, `"private/", "/samples/", "/notes.txt"]`, 1))
	commit(t, r, "Notes private too")
	if res, err = Publish(r, "p", Options{Who: who}); err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	if ok, _ := g.IsAncestor(pushed, run(t, g, "rev-parse", "main")); !ok {
		t.Fatal("not a fast-forward")
	}
	if strings.Contains(files(t, g, "main"), "notes.txt") || !strings.Contains(files(t, g, pushed), "notes.txt") {
		t.Fatal("notes.txt: removed only from now on")
	}
	if out := run(t, g, "log", "--all", "--format=%h", "--", "samples"); out != "" {
		t.Fatalf("samples went public in %s", out)
	}
}

func TestLineUpAgain(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, "a.txt", "one\n")
	commit(t, r, "Public work")
	run(t, r, "push", "-q", gh, "main")
	ghTip := run(t, r, "rev-parse", "HEAD")
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "a.txt", "two\n")
	commit(t, r, "Import")
	if _, err := Publish(r, "p", Options{Who: who, Dry: true}); err != nil {
		t.Fatal(err)
	}
	put(t, r.Dir, "b.txt", "b\n")
	head := commit(t, r, "More")

	kind, err := LineUpAgain(r, "p", "")
	if err != nil || kind != "lined-up" {
		t.Fatal(kind, err)
	}
	if b, _ := ReadBase(r); b.Private != head || b.Public != ghTip {
		t.Fatalf("base %+v", b)
	}
	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed || res.NewCommits != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	if run(t, g, "log", "-1", "--format=%s", "main") != LineUpMessage || run(t, g, "show", "main:a.txt") != "two" {
		t.Fatal("not lined up")
	}
	// Again after a push: fine while GitHub is where we left it.
	if _, err := LineUpAgain(r, "p", ""); err != nil {
		t.Fatal(err)
	}
	// Not once GitHub has moved on its own.
	other := repo(t, filepath.Join(t.TempDir(), "o"))
	run(t, other, "pull", "-q", gh, "main")
	put(t, other.Dir, "c.txt", "c\n")
	commit(t, other, "Elsewhere")
	run(t, other, "push", "-q", gh, "HEAD:main")
	var ref *Refusal
	if _, err := LineUpAgain(r, "p", ""); !errors.As(err, &ref) {
		t.Fatal("expected refusal, got", err)
	}
	// Once that commit is in the project's own history, it lines up again,
	// with nothing new to publish.
	run(t, r, "pull", "-q", "--no-rebase", gh, "main")
	if _, err := LineUpAgain(r, "p", ""); err != nil {
		t.Fatal(err)
	}
	res, err = Publish(r, "p", Options{Who: who, Dry: true})
	if err != nil || res.NewCommits != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

// .env.example is public, and a .env already on GitHub
// is kept as GitHub has it, with a warning, never deleted by a default rule.
func TestExamplesAndDefaultRuleKeep(t *testing.T) {
	gh := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, "deploy/.env.example", "PORT=8080\n")
	put(t, r.Dir, "old/.env", "DEBUG=1\n")
	commit(t, r, "Public work")
	run(t, r, "push", "-q", gh, "main")
	put(t, r.Dir, RulesFile, rulesFor(gh))
	put(t, r.Dir, "old/.env", "DEBUG=1\nTOKEN=real-secret\n")
	put(t, r.Dir, "server/.env.sample", "HOST=localhost\n")
	commit(t, r, "Import")

	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: gh}
	f := files(t, g, "main")
	if !strings.Contains(f, "deploy/.env.example") || !strings.Contains(f, "server/.env.sample") {
		t.Fatal("examples dropped:", f)
	}
	if run(t, g, "show", "main:old/.env") != "DEBUG=1" {
		t.Fatal("GitHub's .env changed or deleted")
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "old/.env") {
		t.Fatalf("warnings %q", res.Warnings)
	}
	for _, fd := range res.Findings {
		t.Fatalf("finding %+v", fd)
	}
}

// Moving to a fresh, empty GitHub repository: a file made private after it was
// first committed must be in no commit there, even though the project was
// published (to another repository) before.
func TestLineUpAgainToEmptyRepo(t *testing.T) {
	old := bare(t)
	r := repo(t, filepath.Join(t.TempDir(), "p"))
	put(t, r.Dir, "main.go", "package main\n")
	put(t, r.Dir, "hw/board.txt", "old hardware\n")
	put(t, r.Dir, RulesFile, rulesFor(old))
	commit(t, r, "First")
	put(t, r.Dir, "main.go", "package main\n// two\n")
	commit(t, r, "Second")
	if res, err := Publish(r, "p", Options{Who: who}); err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}

	fresh := bare(t)
	put(t, r.Dir, RulesFile, strings.Replace(rulesFor(fresh), `"private/"]`, `"private/", "/hw/"]`, 1))
	commit(t, r, "New repository, hardware private")
	if kind, err := LineUpAgain(r, "p", ""); err != nil || kind != "new" {
		t.Fatal(kind, err)
	}
	res, err := Publish(r, "p", Options{Who: who})
	if err != nil || !res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	g := gitx.Repo{Dir: fresh}
	if out := run(t, g, "log", "--all", "--format=%h %s", "--", "hw"); out != "" {
		t.Fatalf("hw/ is in commits on the new repository:\n%s", out)
	}
	if !strings.Contains(files(t, g, "main"), "main.go") {
		t.Fatal("main.go missing")
	}
	// Publishing again changes nothing.
	if res, err := Publish(r, "p", Options{Who: who, Dry: true}); err != nil || res.NewCommits != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}
