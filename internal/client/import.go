package client

import (
	"archive/zip"
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/pingpongshow/projectvault/internal/publish"
)

// ImportOptions are the choices for one import.
type ImportOptions struct {
	Name   string   // project name; default: the folder's or zip's name
	GitDir string   // a separate git folder with the project's history (--git-dir)
	Unsure string   // "private" or "leave": what to do with files that need a choice
	Never  []string // more never-public rules (gitignore patterns); untracked matches become private files
	GitHub string   // the public repository, when the history has no GitHub origin
	// GitHubSet says --github was given, even as "": then origin is not used.
	GitHubSet bool
	Dry       bool                       // report only
	Ask       func(question string) bool // asks a person; nil when nobody can answer
}

// ImportItem is one file or folder that git didn't track.
type ImportItem struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
	Why  string `json:"why"`
}

// ImportResult says what an import found and did.
type ImportResult struct {
	Name        string       `json:"name"`
	Source      string       `json:"source"`
	History     string       `json:"history"` // git folder, separate git folder, none
	Branch      string       `json:"branch"`
	Commits     int          `json:"commits"` // in the history before the import
	Branches    []string     `json:"branches"`
	Uncommitted int          `json:"uncommitted"` // changed or new files that were not committed
	Private     []ImportItem `json:"private"`     // ignored files that are added as private
	Left        []ImportItem `json:"left_out"`    // build output and the like, not imported
	Unsure      []ImportItem `json:"unsure"`      // need a choice
	Rules       []string     `json:"rules"`       // proposed never-public rules
	GitHub      string       `json:"github"`
	Imported    bool         `json:"imported"`
	Notes       []string     `json:"notes"`
	Histories   []string     `json:"histories"` // nested repositories' history, kept as private git bundles

	nested []string // git repositories inside what goes in, to store as plain files
}

// bundleName is the file beside a nested repository's files that keeps its
// history once it goes in as plain files.
const bundleName = ".git.bundle"

// Build output and other things that are never worth keeping. A folder or file
// matches if any part of its path is one of these names, or it ends like one.
var buildNames = map[string]bool{
	"node_modules": true, ".build": true, "build": true, "dist": true, "out": true, "target": true,
	"DerivedData": true, "__pycache__": true, ".venv": true, "venv": true, ".gradle": true,
	".next": true, ".nuxt": true, ".cache": true, ".parcel-cache": true, ".pytest_cache": true,
	".mypy_cache": true, ".tox": true, ".turbo": true, "Pods": true,
	".DS_Store": true, "Thumbs.db": true, ".swiftpm": true, "xcuserdata": true,
	"bin": true, "obj": true,
}

// Archives and disk images are not here: they may be the only copy of
// something, so they are kept (or asked about when large).
var buildSuffix = regexp.MustCompile(`(?i)\.(o|a|so|dylib|dll|exe|class|pyc|pyo|log|tmp|swp|app)$`)

// MaxPrivate is the size from which an ignored item needs a choice.
const MaxPrivate = 20 << 20

func isBuild(p string) bool {
	for _, part := range strings.Split(strings.TrimSuffix(p, "/"), "/") {
		if buildNames[part] {
			return true
		}
	}
	return buildSuffix.MatchString(strings.TrimSuffix(p, "/"))
}

// Import brings a project in from a folder or a .zip, with its history, as a
// new project on the server. The source is only read: all work is on a copy.
func (c *Client) Import(source string, o ImportOptions) (*ImportResult, error) {
	src, err := c.abs(source)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(src)
	if err != nil {
		return nil, err
	}
	res := &ImportResult{Source: src, Private: []ImportItem{}, Left: []ImportItem{}, Unsure: []ImportItem{},
		Rules: []string{}, Notes: []string{}, Branches: []string{}, Histories: []string{}}

	tmp, err := os.MkdirTemp("", "projectvault-import-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	work := filepath.Join(tmp, "project")
	name := o.Name
	switch {
	case fi.IsDir():
		if name == "" {
			name = filepath.Base(src)
		}
		c.say("Copying %s …", tilde(src))
		if err := copyTree(src, work); err != nil {
			return nil, fmt.Errorf("copying: %w", err)
		}
	case strings.EqualFold(filepath.Ext(src), ".zip"):
		if name == "" {
			name = strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))
		}
		c.say("Unpacking %s …", tilde(src))
		top, err := unzip(src, filepath.Join(tmp, "zip"))
		if err != nil {
			return nil, fmt.Errorf("unpacking: %w", err)
		}
		if err := os.Rename(top, work); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("import a folder or a .zip file")
	}
	name = strings.Map(func(r rune) rune {
		if r == ' ' {
			return '-'
		}
		return r
	}, name)
	res.Name = name
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`).MatchString(name) || strings.HasSuffix(name, ".git") {
		return res, fmt.Errorf("%q can't be a project name; give one with --name", name)
	}

	g := gitRun{dir: work}
	// Find the history.
	dotGit := filepath.Join(work, ".git")
	st, statErr := os.Lstat(dotGit)
	switch {
	case statErr == nil && st.IsDir():
		res.History = "git folder"
		if o.GitDir != "" {
			res.Notes = append(res.Notes, "The project has its own .git; --git-dir only matters for lining up with GitHub, which publishing does by itself.")
		}
	case statErr == nil: // a .git file: "gitdir: <path>"
		b, err := os.ReadFile(dotGit)
		if err != nil {
			return res, err
		}
		gd := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir:"))
		if !filepath.IsAbs(gd) {
			if !fi.IsDir() {
				return res, errors.New("the zip has a .git file that points outside it: give the history with --git-dir")
			}
			gd = filepath.Join(src, gd)
		}
		if _, err := os.Stat(filepath.Join(gd, "commondir")); err == nil {
			return res, fmt.Errorf("%s is a git worktree; import the main folder instead", tilde(src))
		}
		if err := os.Remove(dotGit); err != nil {
			return res, err
		}
		if err := c.adoptGitDir(g, gd, dotGit); err != nil {
			return res, err
		}
		res.History = "separate git folder " + tilde(gd)
	case o.GitDir != "":
		gd, err := c.abs(o.GitDir)
		if err != nil {
			return res, err
		}
		if err := c.adoptGitDir(g, gd, dotGit); err != nil {
			return res, err
		}
		res.History = "separate git folder " + tilde(gd)
	default:
		res.History = "none"
		if _, err := g.run("init", "-q", "-b", "main"); err != nil {
			return res, err
		}
	}
	if err := settle(g); err != nil {
		return res, err
	}
	// A shallow clone has only part of its history, and the server takes
	// whole histories only. The rest is fetched from origin into the copy.
	if sh, _ := g.line("rev-parse", "--is-shallow-repository"); sh == "true" {
		if o.Dry {
			res.Notes = append(res.Notes, "A shallow clone (only part of its history): the import fetches the rest from its origin first.")
		} else {
			c.say("It's a shallow clone; fetching the rest of its history from its origin …")
			if _, err := g.run("fetch", "-q", "--unshallow", "--tags", "origin"); err != nil {
				return res, refused(res, "%s is a shallow clone (only part of its history) and the rest couldn't be fetched from its origin: %v\n"+
					"Run git fetch --unshallow in a copy of it, or import a copy without its .git folder to bring in the files only. Nothing was sent to the server.", tilde(src), err)
			}
			res.Notes = append(res.Notes, "A shallow clone: the rest of its history was fetched from its origin (into the copy only).")
		}
	}
	head, _ := g.head()
	res.Branch = "main"
	if b, err := g.line("symbolic-ref", "--short", "HEAD"); err == nil && b != "" {
		res.Branch = b
	}
	if head != "" {
		res.Commits = g.count("HEAD")
		if out, err := g.line("for-each-ref", "--format=%(refname:short)", "refs/heads/"); err == nil {
			res.Branches = strings.Fields(out)
		}
		if u, err := g.line("remote", "get-url", "origin"); err == nil && !o.GitHubSet {
			if res.GitHub = githubURL(u); res.GitHub != "" {
				res.Notes = append(res.Notes, "GitHub address taken from its origin: "+res.GitHub+". If that isn't your repository, import with --github '' (none) or --github <yours>.")
			}
		}
	}

	if o.GitHubSet && o.GitHub == "" {
		res.GitHub = ""
	} else if o.GitHub != "" {
		if res.GitHub = githubURL(o.GitHub); res.GitHub == "" {
			return res, fmt.Errorf("%s isn't a GitHub repository address", o.GitHub)
		}
	}
	// Never-public patterns: files they match that git doesn't track become
	// ignored here (in the copy), so they go in as private files.
	if len(o.Never) > 0 {
		f, err := os.OpenFile(filepath.Join(work, ".git", "info", "exclude"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, err = f.WriteString("\n" + strings.Join(o.Never, "\n") + "\n")
			f.Close()
		}
		if err != nil {
			return res, err
		}
	}

	// What git didn't track.
	pc, err := g.status()
	if err != nil {
		return res, err
	}
	var exclude, untrackedDirs []string
	for _, p := range pc.changed {
		if strings.HasSuffix(p, "/") && hasGit(filepath.Join(work, p)) {
			res.Unsure = append(res.Unsure, ImportItem{Path: strings.TrimSuffix(p, "/"), Dir: true,
				Size: sizeOf(filepath.Join(work, p)), Why: "a git repository of its own"})
			exclude = append(exclude, "/"+p)
			continue
		}
		if strings.HasSuffix(p, "/") {
			untrackedDirs = append(untrackedDirs, strings.TrimSuffix(p, "/"))
		}
		res.Uncommitted++
	}
	if len(exclude) > 0 {
		// Keep "git add -A" away from them; they are handled below.
		f, err := os.OpenFile(filepath.Join(work, ".git", "info", "exclude"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, err = f.WriteString("\n" + strings.Join(exclude, "\n") + "\n")
			f.Close()
		}
		if err != nil {
			return res, err
		}
	}
	ign, err := g.run("ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return res, err
	}
	for _, p := range strings.Split(string(ign), "\x00") {
		if p == "" {
			continue
		}
		if slices.Contains(exclude, "/"+p) {
			continue // a nested repository, already listed
		}
		it := ImportItem{Path: strings.TrimSuffix(p, "/"), Dir: strings.HasSuffix(p, "/")}
		it.Size = sizeOf(filepath.Join(work, it.Path))
		switch {
		case isBuild(p):
			it.Why = "build output"
			res.Left = append(res.Left, it)
		case hasGit(filepath.Join(work, it.Path)):
			it.Why = "a git repository of its own"
			res.Unsure = append(res.Unsure, it)
		case it.Size > MaxPrivate:
			it.Why = fmt.Sprintf("large (%d MB)", it.Size>>20)
			res.Unsure = append(res.Unsure, it)
		default:
			it.Why = "ignored by git: kept as a private file"
			res.Private = append(res.Private, it)
		}
	}
	// Choices for the unsure ones.
	var keep []ImportItem
	for _, it := range res.Unsure {
		choice := o.Unsure
		if choice == "" && o.Ask != nil && !o.Dry {
			if o.Ask(fmt.Sprintf("Keep %s (%s) as a private file?", it.Path, it.Why)) {
				choice = "private"
			} else {
				choice = "leave"
			}
		}
		switch choice {
		case "private":
			res.Private = append(res.Private, it)
		case "leave":
			res.Left = append(res.Left, it)
		default:
			keep = append(keep, it)
		}
	}
	res.Unsure = nonNilItems(keep)
	sort.Slice(res.Private, func(i, j int) bool { return res.Private[i].Path < res.Private[j].Path })
	for _, n := range o.Never {
		if !slices.Contains(res.Rules, n) {
			res.Rules = append(res.Rules, n)
		}
	}
	covered := publish.NewMatcher(res.Rules)
	for _, it := range res.Private {
		r, q := "/"+it.Path, it.Path
		if it.Dir {
			r, q = r+"/", q+"/" // a trailing slash marks it a folder for the matcher
		}
		if !covered.Private(q) {
			res.Rules = append(res.Rules, r)
		}
	}
	// Git repositories at any depth inside a folder that goes in (kept as
	// private files, or new and not yet committed) would go in as empty
	// pointers. They go in as plain files, their history as a private bundle.
	var roots []string
	for _, it := range res.Private {
		if it.Dir {
			roots = append(roots, it.Path)
		}
	}
	roots = append(roots, untrackedDirs...)
	for _, r := range roots {
		for _, n := range nestedGit(work, r) {
			if slices.Contains(res.nested, n) {
				continue
			}
			res.nested = append(res.nested, n)
			b := n + "/" + bundleName
			res.Histories = append(res.Histories, b)
			res.Notes = append(res.Notes, n+": a git repository of its own; its files go in as plain files, its history as "+b+" (private).")
		}
	}
	covered = publish.NewMatcher(res.Rules)
	for _, b := range res.Histories {
		if !covered.Private(b) {
			res.Rules = append(res.Rules, "/"+b)
		}
	}

	if o.Dry {
		c.printImport(res)
		return res, nil
	}
	if len(res.Unsure) > 0 {
		c.printImport(res)
		return res, refused(res, "%d item(s) need a choice: answer with --unsure private or --unsure leave", len(res.Unsure))
	}

	// Commit what wasn't committed, then the private files.
	if err := c.importCommits(g, res); err != nil {
		return res, err
	}

	// Hand it to the server.
	server, tok, err := c.auth("")
	if err != nil {
		return res, err
	}
	var p Project
	created := false
	err = c.do(server, tok, "POST", "/api/projects", map[string]string{"name": name}, nil)
	if err == nil {
		created = true
	} else {
		var ae *apiError
		if !errors.As(err, &ae) || ae.Code != "exists" {
			return res, err
		}
		if err := c.do(server, tok, "GET", "/api/projects/"+url.PathEscape(name), nil, &p); err != nil {
			return res, err
		}
		if p.Head != "" {
			return res, refused(res, "%s already exists on the server with history; choose another name with --name", name)
		}
	}
	// If the import fails from here on, the empty project it made goes
	// again, so a second try can use the name.
	undo := func(err error) error {
		if created {
			if derr := c.do(server, tok, "DELETE", "/api/projects/"+url.PathEscape(name)+"?empty=1", nil, nil); derr == nil {
				return fmt.Errorf("%w\n(The empty project %s made for this import was removed again; nothing else changed.)", err, name)
			}
		}
		return err
	}
	tg := gitRun{dir: work, token: tok}
	c.say("Sending %s to the server …", name)
	if _, err := tg.run("push", "-q", server+"/git/"+url.PathEscape(name),
		"refs/heads/*:refs/projectvault/import/heads/*", "refs/tags/*:refs/projectvault/import/tags/*"); err != nil {
		return res, undo(err)
	}
	if err := c.do(server, tok, "POST", "/api/projects/"+url.PathEscape(name)+"/import", map[string]string{"branch": res.Branch}, &p); err != nil {
		return res, undo(err)
	}
	res.Imported = true
	c.printImport(res)
	c.say("Imported %s. The original at %s wasn't changed.", name, tilde(src))
	if res.GitHub != "" {
		c.say("Its GitHub address is in the rules; check them on the project's Public page before the first publish.")
	}
	return res, nil
}

func nonNilItems(s []ImportItem) []ImportItem {
	if s == nil {
		return []ImportItem{}
	}
	return s
}

// adoptGitDir copies a separate git folder into the work copy as its .git.
func (c *Client) adoptGitDir(g gitRun, from, to string) error {
	if fi, err := os.Stat(filepath.Join(from, "HEAD")); err != nil || fi.IsDir() {
		return fmt.Errorf("%s isn't a git folder", tilde(from))
	}
	if err := copyTree(from, to); err != nil {
		return err
	}
	// Edit the copy's config file directly: it may still name the original
	// working folder as its worktree.
	cfg := filepath.Join(to, "config")
	_, _ = g.run("config", "--file", cfg, "--unset-all", "core.worktree")
	_, err := g.run("config", "--file", cfg, "core.bare", "false")
	return err
}

// settle makes a copied history usable: it drops lock files the original may
// have held while it was copied, and checks that every ref's history is whole
// (a commit made during the copy can leave a ref without its objects).
func settle(g gitRun) error {
	gd := filepath.Join(g.dir, ".git")
	_ = filepath.WalkDir(gd, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".lock") {
			os.Remove(p)
		}
		return nil
	})
	if _, err := g.run("fsck", "--connectivity-only", "--no-dangling", "--no-progress"); err != nil {
		return fmt.Errorf("the copied history isn't whole (it may have changed while it was copied); try again: %w", err)
	}
	return nil
}

// importCommits records uncommitted work and the private files.
func (c *Client) importCommits(g gitRun, res *ImportResult) error {
	ident := func() error {
		if _, err := g.run("var", "GIT_AUTHOR_IDENT"); err != nil {
			return errors.New("git doesn't know who you are: set git config --global user.name and user.email")
		}
		return nil
	}
	// Nested repositories (in the copy only) give their history to a bundle
	// and lose their .git, so their files go in as files and not as a link to
	// another repository. Deepest first, so each bundles its own history.
	nested := slices.Clone(res.nested)
	sort.Slice(nested, func(i, j int) bool { return len(nested[i]) > len(nested[j]) })
	var kept []string
	for _, n := range nested {
		dir := filepath.Join(g.dir, filepath.FromSlash(n))
		ng := gitRun{dir: dir}
		b := n + "/" + bundleName
		// Only its own history: a broken .git file would make git find the
		// project's repository above it instead.
		top, terr := ng.line("rev-parse", "--show-toplevel")
		if rt, err := filepath.EvalSymlinks(top); err == nil {
			top = rt
		}
		if rd, err := filepath.EvalSymlinks(dir); err == nil && (terr != nil || top != rd) {
			terr = errors.New("not its own repository")
		}
		if terr != nil {
			res.Notes = append(res.Notes, n+": its history couldn't be read (its files are kept).")
		} else if _, err := ng.run("bundle", "create", "-q", bundleName, "--all"); err != nil {
			os.Remove(filepath.Join(dir, bundleName))
			res.Notes = append(res.Notes, n+": no history to keep (its files are kept).")
		} else {
			kept = append(kept, b)
		}
		if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
			return err
		}
	}
	sort.Strings(kept)
	res.Histories = nonNil(kept)
	// Their own .gitattributes (text=auto, eol=lf) would now apply to their
	// files and rewrite line endings; they go in byte for byte instead.
	if len(nested) > 0 {
		var b strings.Builder
		for _, n := range nested {
			fmt.Fprintf(&b, "/%s/** -text -ident -working-tree-encoding\n", n)
		}
		f, err := os.OpenFile(filepath.Join(g.dir, ".git", "info", "attributes"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, err = f.WriteString(b.String())
			f.Close()
		}
		if err != nil {
			return err
		}
	}
	if res.Uncommitted > 0 {
		if err := ident(); err != nil {
			return err
		}
		if _, err := g.run("add", "-A"); err != nil {
			return err
		}
		msg := "Work not yet committed"
		if res.Commits == 0 {
			msg = "Imported"
		}
		if _, err := g.run("commit", "-q", "--no-verify", "-m", msg); err != nil {
			return err
		}
	}
	rules := rulesText(res)
	if err := os.WriteFile(filepath.Join(g.dir, ".projectvault.toml"), []byte(rules), 0o644); err != nil {
		return err
	}
	args := []string{"add", "-f", "--", ".projectvault.toml"}
	for _, it := range res.Private {
		args = append(args, it.Path)
	}
	args = append(args, res.Histories...)
	if _, err := g.run(args...); err != nil {
		return err
	}
	if err := ident(); err != nil {
		return err
	}
	_, err := g.run("commit", "-q", "--no-verify", "-m", "Private files into history")
	return err
}

func rulesText(res *ImportResult) string {
	var b strings.Builder
	b.WriteString("# ProjectVault: public rules. This file is never public.\n[public]\n")
	fmt.Fprintf(&b, "github = %q\n", res.GitHub)
	fmt.Fprintf(&b, "branch = %q\n", res.Branch)
	b.WriteString("never = [\n")
	for _, r := range res.Rules {
		fmt.Fprintf(&b, "  %q,\n", r)
	}
	b.WriteString("]\n")
	return b.String()
}

var githubRE = regexp.MustCompile(`github\.com[:/]+([^/]+)/([^/]+?)(\.git)?/?$`)

// githubURL turns a remote address into https://github.com/owner/repo.
func githubURL(u string) string {
	m := githubRE.FindStringSubmatch(strings.TrimSpace(u))
	if m == nil {
		return ""
	}
	return "https://github.com/" + m[1] + "/" + m[2]
}

// nestedGit lists the git repositories in work/root, root itself included,
// at any depth, as paths relative to work.
func nestedGit(work, root string) []string {
	var out []string
	_ = filepath.WalkDir(filepath.Join(work, filepath.FromSlash(root)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if d.Name() == ".git" {
			return filepath.SkipDir
		}
		if hasGit(p) {
			if rel, err := filepath.Rel(work, p); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return out
}

func hasGit(p string) bool {
	_, err := os.Lstat(filepath.Join(p, ".git"))
	return err == nil
}

func sizeOf(p string) int64 {
	var n int64
	_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

func (c *Client) printImport(res *ImportResult) {
	if c.JSON || c.Out == nil {
		return
	}
	c.say("Project %s from %s", res.Name, tilde(res.Source))
	c.say("  history: %s, branch %s, %d commit(s)", res.History, res.Branch, res.Commits)
	if res.Uncommitted > 0 {
		c.say("  %d changed or new file(s) not committed: kept as \"Work not yet committed\"", res.Uncommitted)
	}
	show := func(title string, items []ImportItem) {
		if len(items) == 0 {
			return
		}
		c.say("  %s:", title)
		for _, it := range items {
			p := it.Path
			if it.Dir {
				p += "/"
			}
			c.say("    %s  (%s)", p, it.Why)
		}
	}
	show("private files, added and never public", res.Private)
	show("left out", res.Left)
	show("need a choice", res.Unsure)
	if res.GitHub != "" {
		c.say("  GitHub: %s", res.GitHub)
	}
	for _, n := range res.Notes {
		c.say("  %s", n)
	}
}

// ---- copying, read-only on the source

// copyTree copies a folder, keeping modes and links. On macOS it uses cp -c,
// which clones files on APFS.
func copyTree(from, to string) error {
	if runtime.GOOS == "darwin" {
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		cmd := exec.Command("/bin/cp", "-c", "-pR", from, to)
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else if _, statErr := os.Stat(to); statErr == nil {
			return fmt.Errorf("cp: %v %s", err, strings.TrimSpace(string(out)))
		}
	}
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		fi, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, dst)
		case d.IsDir():
			return os.MkdirAll(dst, fi.Mode().Perm()|0o700)
		case !fi.Mode().IsRegular():
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, fi.Mode().Perm()|0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// unzip unpacks a zip into dir and returns the project's folder: the zip's
// one top folder if it has exactly one, else dir. __MACOSX is skipped.
func unzip(zipPath, dir string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", err
	}
	defer zr.Close()
	tops := map[string]bool{}
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if strings.HasPrefix(f.Name, "__MACOSX/") || f.Name == "__MACOSX" {
			continue
		}
		dst := filepath.Join(dir, name)
		if !strings.HasPrefix(dst, filepath.Clean(dir)+string(os.PathSeparator)) {
			return "", fmt.Errorf("%s points outside the zip", f.Name)
		}
		top, _, _ := strings.Cut(strings.TrimPrefix(f.Name, "/"), "/")
		tops[top] = true
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return "", err
			}
			continue
		case mode&fs.ModeSymlink != 0:
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			target, _ := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return "", err
			}
			if err := os.Symlink(string(target), dst); err != nil {
				return "", err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()|0o600)
		if err != nil {
			rc.Close()
			return "", err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return "", err
		}
	}
	if len(tops) == 1 {
		for t := range tops {
			if fi, err := os.Stat(filepath.Join(dir, t)); err == nil && fi.IsDir() {
				return filepath.Join(dir, t), nil
			}
		}
	}
	return dir, nil
}

// AskOnTerminal asks yes/no questions when a person is at the terminal.
func AskOnTerminal(in io.Reader, out io.Writer) func(string) bool {
	rd := bufio.NewReader(in)
	return func(q string) bool {
		fmt.Fprintf(out, "%s [y/N] ", q)
		line, _ := rd.ReadString('\n')
		line = strings.ToLower(strings.TrimSpace(line))
		return line == "y" || line == "yes"
	}
}

// ImportEach imports every folder and .zip inside dir, one after the other.
// One that fails doesn't stop the rest; the worst outcome is returned.
func (c *Client) ImportEach(dir string, o ImportOptions) ([]*ImportResult, error) {
	d, err := c.abs(dir)
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(d)
	if err != nil {
		return nil, err
	}
	results := []*ImportResult{}
	var worst error
	failed := 0
	for _, e := range ents {
		n := e.Name()
		if strings.HasPrefix(n, ".") || (!e.IsDir() && !strings.EqualFold(filepath.Ext(n), ".zip")) {
			continue
		}
		res, err := c.Import(filepath.Join(d, n), o)
		if res != nil {
			results = append(results, res)
		}
		if err != nil {
			failed++
			c.say("%s: %v", n, err)
			if worst == nil || ExitCode(err) == ExitRefused {
				worst = err
			}
		}
		c.say("")
	}
	if worst != nil {
		var ce *Error
		code := ExitError
		if errors.As(worst, &ce) {
			code = ce.Code
		}
		return results, &Error{Code: code, Msg: fmt.Sprintf("%d of %d not imported", failed, len(results)), Result: results}
	}
	return results, nil
}
