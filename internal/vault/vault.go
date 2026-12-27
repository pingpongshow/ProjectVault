// Package vault keeps the projects: plain folders that are git repositories,
// and the checkouts of them on other computers.
package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/store"
)

// Vault is the folder of projects plus the state of their checkouts.
type Vault struct {
	Root  string // folder holding one folder per project
	Store *store.Store
	Name  string // identity for commits the server makes
	Email string

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Errors the API turns into answers.
var (
	ErrNotFound = errors.New("no such project")
	ErrExists   = errors.New("a project with that name exists")
	ErrBadName  = errors.New("names are letters, digits, '.', '_' and '-', up to 64, not ending in .git")
	ErrNoCheck  = errors.New("no such checkout")
	ErrReturned = errors.New("this checkout was returned already")
	ErrNothing  = errors.New("this checkout has handed nothing back yet")
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidName reports whether name can be a project.
func ValidName(name string) bool {
	return nameRE.MatchString(name) && !strings.HasSuffix(name, ".git") && !strings.Contains(name, "..")
}

// New makes a Vault.
func New(root string, st *store.Store, name, email string) *Vault {
	return &Vault{Root: root, Store: st, Name: name, Email: email, locks: map[string]*sync.Mutex{}}
}

// Lock takes the lock of one project and returns its release.
func (v *Vault) Lock(name string) func() {
	v.mu.Lock()
	l := v.locks[name]
	if l == nil {
		l = &sync.Mutex{}
		v.locks[name] = l
	}
	v.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Repo returns the repository of a project, checking that it exists.
func (v *Vault) Repo(name string) (gitx.Repo, error) {
	if !ValidName(name) {
		return gitx.Repo{}, ErrNotFound
	}
	dir := filepath.Join(v.Root, name)
	if fi, err := os.Stat(filepath.Join(dir, ".git")); err != nil || !fi.IsDir() {
		return gitx.Repo{}, ErrNotFound
	}
	return gitx.Repo{Dir: dir}, nil
}

func (v *Vault) committer(r gitx.Repo) gitx.Repo {
	return r.With(gitx.Identity(v.Name, v.Email)...)
}

// Names lists the projects.
func (v *Vault) Names() ([]string, error) {
	ents, err := os.ReadDir(v.Root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(v.Root, e.Name(), ".git")); err == nil && fi.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	return names, nil
}

// Create makes a new, empty project.
func (v *Vault) Create(name string) error {
	if !ValidName(name) {
		return ErrBadName
	}
	dir := filepath.Join(v.Root, name)
	if _, err := os.Stat(dir); err == nil {
		return ErrExists
	}
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return err
	}
	r := gitx.Repo{Dir: dir}
	if _, err := r.Run(nil, "init", "-q", "-b", "main"); err != nil {
		return err
	}
	return Prepare(r)
}

// ErrNotEmptyProject refuses to remove a project that holds anything.
var ErrNotEmptyProject = errors.New("only a project with nothing in it (no commits, files or checkouts) can be removed this way")

// RemoveEmpty removes a project that has nothing in it: no commits on any
// branch, no files in its folder and no checkouts. A failed import uses it to
// take back the empty project it made. Anything else is refused.
func (v *Vault) RemoveEmpty(name string) error {
	r, err := v.Repo(name)
	if err != nil {
		return err
	}
	defer v.Lock(name)()
	if h, _ := r.Head(); h != "" {
		return ErrNotEmptyProject
	}
	if refs, _ := r.Line("for-each-ref", "--format=%(refname)", "refs/heads/", "refs/tags/", "refs/projectvault/checkouts/"); refs != "" {
		return ErrNotEmptyProject
	}
	ents, err := os.ReadDir(r.Dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		if e.Name() != ".git" {
			return ErrNotEmptyProject
		}
	}
	if len(v.Checkouts(name)) > 0 {
		return ErrNotEmptyProject
	}
	return os.RemoveAll(r.Dir)
}

// Prepare sets the repository settings the app relies on.
func Prepare(r gitx.Repo) error {
	for _, kv := range [][2]string{
		{"core.fileMode", "false"},              // SMB loses exec bits; the index keeps them
		{"receive.denyCurrentBranch", "refuse"}, // main moves only through a return
		{"uploadpack.allowAnySHA1InWant", "true"},
		{"uploadpack.allowFilter", "true"}, // lean checkouts leave large files on the server
		{"core.autocrlf", "false"},         // files are kept byte for byte
	} {
		if err := r.SetConfig(kv[0], kv[1]); err != nil {
			return err
		}
	}
	hooks, err := r.Line("rev-parse", "--git-path", "hooks")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(hooks) {
		hooks = filepath.Join(r.Dir, hooks)
	}
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-receive"), []byte(preReceive), 0o755); err != nil {
		return err
	}
	return byteExact(r)
}

// serverAttributes keep the server's folder byte for byte: a project's own
// .gitattributes (text=auto, eol=...) must not rewrite line endings there,
// which made files look edited and gave commits nobody made. It goes in the
// repository's info/attributes, which wins over the project's files.
const serverAttributes = "# Written by ProjectVault: the server's copy is kept byte for byte.\n* -text -ident -working-tree-encoding\n"

// byteExact writes serverAttributes. The first time, files whose only
// difference from the history is line endings (written that way by git's
// conversion) are put back as the history has them.
func byteExact(r gitx.Repo) error {
	info, err := r.Line("rev-parse", "--git-path", "info")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(info) {
		info = filepath.Join(r.Dir, info)
	}
	f := filepath.Join(info, "attributes")
	if old, err := os.ReadFile(f); err == nil && string(old) == serverAttributes {
		return nil
	}
	if err := os.MkdirAll(info, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(f, []byte(serverAttributes), 0o644); err != nil {
		return err
	}
	if h, _ := r.Head(); h == "" {
		return nil
	}
	_, _ = r.Run(nil, "update-index", "-q", "--refresh")
	out, err := r.Run(nil, "diff", "--name-only", "-z", "HEAD")
	if err != nil {
		return nil // nothing to put back
	}
	for _, p := range strings.Split(string(out), "\x00") {
		if p == "" {
			continue
		}
		if _, err := r.Run(nil, "diff", "--quiet", "--ignore-cr-at-eol", "HEAD", "--", p); err == nil {
			_, _ = r.Run(nil, "checkout", "HEAD", "--", p)
		}
	}
	return nil
}

// preReceive guards pushes: work can only be added under refs/projectvault/,
// never deleted or replaced, so nothing handed back is ever lost.
const preReceive = `#!/bin/sh
# Written by ProjectVault. Pushes may only add work under refs/projectvault/;
# main moves through "projectvault return".
while read old new ref; do
  case "$ref" in
    refs/projectvault/checkouts/*|refs/projectvault/import/*) ;;
    *) echo "ProjectVault: pushing to $ref isn't allowed; use projectvault return" >&2; exit 1 ;;
  esac
  case "$new" in
    *[!0]*) ;;
    *) echo "ProjectVault: work that was handed back is never deleted" >&2; exit 1 ;;
  esac
  case "$old" in
    *[!0]*) git merge-base --is-ancestor "$old" "$new" || {
      echo "ProjectVault: work that was handed back is never replaced; commit on top of it" >&2; exit 1; } ;;
  esac
done
exit 0
`

// Branch returns the branch HEAD is on.
func Branch(r gitx.Repo) string {
	b, err := r.Line("symbolic-ref", "--short", "HEAD")
	if err != nil || b == "" {
		return "main"
	}
	return b
}

// saveEdits commits whatever changed in the server's working tree. The caller
// holds the project's lock. It returns the new commit, or "" if nothing changed.
func (v *Vault) saveEdits(r gitx.Repo, message string) (string, error) {
	changed, err := r.Changed()
	if err != nil || len(changed) == 0 {
		return "", err
	}
	c := v.committer(r)
	if _, err := c.Run(nil, "add", "-A"); err != nil {
		return "", err
	}
	if _, err := c.Run(nil, "commit", "-q", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return r.Head()
}

// SaveVersion commits the server's edits with a message from the owner.
func (v *Vault) SaveVersion(name, message string) (string, error) {
	r, err := v.Repo(name)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(message) == "" {
		message = "Edits on the server"
	}
	defer v.Lock(name)()
	return v.saveEdits(r, message)
}

// Checkout records a new checkout of a project for a device and returns it,
// with the other checkouts that are still open.
func (v *Vault) Checkout(name, deviceID, device, folder string) (*store.Checkout, []store.Checkout, error) {
	r, err := v.Repo(name)
	if err != nil {
		return nil, nil, err
	}
	defer v.Lock(name)()
	head, err := r.Head()
	if err != nil {
		return nil, nil, err
	}
	now := time.Now().UTC()
	co := &store.Checkout{
		ID: strings.ToLower(store.RandomID(6)), Project: name, DeviceID: deviceID, Device: device,
		Folder: folder, Base: head, Started: now, LastSeen: now, State: store.OpenState,
	}
	co.ID = strings.NewReplacer("-", "x", "_", "y").Replace(co.ID)
	var others []store.Checkout
	err = v.Store.Update(func(st *store.State) error {
		for _, c := range st.Checkouts {
			if c.Project == name && (c.State == store.OpenState || c.State == store.Conflict) {
				others = append(others, *c)
			}
		}
		st.Checkouts = append(st.Checkouts, co)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	cp := *co
	return &cp, others, nil
}

// CheckoutRef is where a checkout's handed-back commits are kept.
func CheckoutRef(id string) string { return "refs/projectvault/checkouts/" + id }

// ReturnResult says how a return went.
type ReturnResult struct {
	State     string   `json:"state"` // returned or conflict
	Head      string   `json:"head"`  // main after the return
	Merged    bool     `json:"merged"`
	Conflicts []string `json:"conflicts,omitempty"`
}

// Return takes in what a checkout pushed to its ref. A clean result moves main
// and the server's files; a conflict leaves main as it was and keeps the work.
func (v *Vault) Return(id string) (*ReturnResult, error) {
	var co store.Checkout
	found := false
	v.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil {
			co, found = *c, true
		}
	})
	if !found {
		return nil, ErrNoCheck
	}
	if co.State == store.Returned {
		return nil, ErrReturned
	}
	r, err := v.Repo(co.Project)
	if err != nil {
		return nil, err
	}
	defer v.Lock(co.Project)()
	incoming, err := r.Resolve(CheckoutRef(id))
	if err != nil {
		return nil, err
	}
	if incoming == "" {
		return nil, ErrNothing
	}
	res, err := v.integrate(r, incoming, co.Device)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	err = v.Store.Update(func(st *store.State) error {
		c := st.FindCheckout(id)
		if c == nil {
			return ErrNoCheck
		}
		c.Handed = incoming
		c.LastSeen = now
		if res.State == store.Conflict {
			c.State = store.Conflict
			c.Conflicts = res.Conflicts
		} else {
			c.State = store.Returned
			c.Conflicts = nil
			c.Merged = res.Head
			c.Closed = now
		}
		return nil
	})
	return res, err
}

func (v *Vault) integrate(r gitx.Repo, incoming, device string) (*ReturnResult, error) {
	head, err := r.Head()
	if err != nil {
		return nil, err
	}
	// Unsaved edits on the server stay as they are, except those in files
	// this return changes: they are saved first (only those files), so the
	// merge takes them in instead of losing them.
	if files := v.editsInTheWay(r, head, incoming); len(files) > 0 && head != "" {
		c := v.committer(r)
		args := append([]string{"add", "-A", "--"}, files...)
		if _, err := c.Run(nil, args...); err != nil {
			return nil, err
		}
		msg := "Edits on the server, saved to take in a return from " + device
		if _, err := c.Run(nil, append([]string{"commit", "-q", "--no-verify", "-m", msg, "--"}, files...)...); err != nil {
			return nil, err
		}
		if head, err = r.Head(); err != nil {
			return nil, err
		}
	}
	target := incoming
	merged := false
	if head != "" {
		in, err := r.IsAncestor(incoming, head)
		if err != nil {
			return nil, err
		}
		if in {
			return &ReturnResult{State: store.Returned, Head: head}, nil
		}
		ff, err := r.IsAncestor(head, incoming)
		if err != nil {
			return nil, err
		}
		if !ff {
			out, err := r.Run(nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", head, incoming)
			lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
			if err != nil {
				if gitx.ExitCode(err) != 1 {
					return nil, err
				}
				var files []string
				for _, l := range lines[1:] {
					if l != "" {
						files = append(files, l)
					}
				}
				sort.Strings(files)
				return &ReturnResult{State: store.Conflict, Head: head, Conflicts: files}, nil
			}
			tree := lines[0]
			msg := fmt.Sprintf("Return from %s", device)
			target, err = v.committer(r).Line("commit-tree", tree, "-p", head, "-p", incoming, "-m", msg)
			if err != nil {
				return nil, err
			}
			merged = true
		}
	}
	if _, err := r.Run(nil, "merge", "-q", "--ff-only", target); err != nil {
		if files := v.editsInTheWay(r, head, target); len(files) > 0 {
			return nil, &ServerEditsError{Files: files}
		}
		return nil, err
	}
	return &ReturnResult{State: store.Returned, Head: target, Merged: merged}, nil
}

// ServerEditsError refuses a return when an edit on the server landed in a
// file it changes while it was being taken in. The work stays on the server.
type ServerEditsError struct{ Files []string }

func (e *ServerEditsError) Error() string {
	return "the server has unsaved edits in files this return changes (" + strings.Join(e.Files, ", ") +
		"). Save them as a version on the project's Changes page, then run projectvault return again; your work is safe on the server"
}

// editsInTheWay lists the server's unsaved edits (untracked files included)
// that moving from head to target would touch.
func (v *Vault) editsInTheWay(r gitx.Repo, head, target string) []string {
	changed, _ := r.Changed()
	if len(changed) == 0 {
		return nil
	}
	var touched map[string]bool
	if head == "" {
		out, _ := r.Run(nil, "ls-tree", "-r", "-z", "--name-only", target)
		touched = splitSet(out)
	} else {
		out, _ := r.Run(nil, "diff", "--name-only", "-z", "--no-renames", head, target)
		touched = splitSet(out)
	}
	var in []string
	for _, c := range changed {
		c = strings.TrimSuffix(c, "/")
		for t := range touched {
			if t == c || strings.HasPrefix(t, c+"/") {
				in = append(in, c)
				break
			}
		}
	}
	sort.Strings(in)
	return in
}

func splitSet(b []byte) map[string]bool {
	m := map[string]bool{}
	for _, p := range strings.Split(string(b), "\x00") {
		if p != "" {
			m[p] = true
		}
	}
	return m
}

// KeepAsBranch puts what a checkout handed back on a branch of its own.
func (v *Vault) KeepAsBranch(id string) (string, error) {
	var co store.Checkout
	found := false
	v.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil {
			co, found = *c, true
		}
	})
	if !found {
		return "", ErrNoCheck
	}
	r, err := v.Repo(co.Project)
	if err != nil {
		return "", err
	}
	defer v.Lock(co.Project)()
	tip, err := r.Resolve(CheckoutRef(id))
	if err != nil {
		return "", err
	}
	if tip == "" {
		return "", fmt.Errorf("checkout %s has handed nothing back", id)
	}
	dev := strings.Trim(regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(co.Device, "-"), "-.")
	if dev == "" {
		dev = "device"
	}
	branch := fmt.Sprintf("returned/%s-%s", dev, time.Now().UTC().Format("2006-01-02"))
	for i := 2; ; i++ {
		if h, _ := r.Resolve("refs/heads/" + branch); h == "" {
			break
		}
		branch = fmt.Sprintf("returned/%s-%s-%d", dev, time.Now().UTC().Format("2006-01-02"), i)
	}
	if _, err := r.Run(nil, "branch", branch, tip); err != nil {
		return "", err
	}
	err = v.Store.Update(func(st *store.State) error {
		if c := st.FindCheckout(id); c != nil {
			c.Branch = branch
		}
		return nil
	})
	return branch, err
}

// End closes a checkout without taking its work in. Anything it handed back
// stays under its ref.
// End closes a checkout without a return. Work it handed back that isn't in
// the project yet is kept first, as a returned/ branch, so nothing is lost; the
// branch's name is returned ("" if there was nothing to keep).
func (v *Vault) End(id string) (string, error) {
	var co store.Checkout
	found := false
	v.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil {
			co, found = *c, true
		}
	})
	if !found {
		return "", ErrNoCheck
	}
	if co.State == store.Returned {
		return "", ErrReturned
	}
	branch := co.Branch
	if branch == "" {
		r, err := v.Repo(co.Project)
		if err != nil {
			return "", err
		}
		tip, err := r.Resolve(CheckoutRef(id))
		if err != nil {
			return "", err
		}
		if tip != "" {
			head, _ := r.Head()
			in := false
			if head != "" {
				in, _ = r.IsAncestor(tip, head)
			}
			if !in {
				if branch, err = v.KeepAsBranch(id); err != nil {
					return "", err
				}
			}
		}
	}
	return branch, v.end(id)
}

func (v *Vault) end(id string) error {
	return v.Store.Update(func(st *store.State) error {
		c := st.FindCheckout(id)
		if c == nil {
			return ErrNoCheck
		}
		if c.State == store.Returned {
			return ErrReturned
		}
		c.State = store.Ended
		c.Closed = time.Now().UTC()
		return nil
	})
}

// Checkouts lists the checkouts of a project, newest first; all if name is "".
func (v *Vault) Checkouts(name string) []store.Checkout {
	var out []store.Checkout
	v.Store.View(func(st *store.State) {
		for _, c := range st.Checkouts {
			if name == "" || c.Project == name {
				out = append(out, *c)
			}
		}
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Started.After(out[j].Started) })
	return out
}

// Touch notes that a checkout's device asked about it.
func (v *Vault) Touch(id string) {
	_ = v.Store.Update(func(st *store.State) error {
		if c := st.FindCheckout(id); c != nil {
			c.LastSeen = time.Now().UTC()
		}
		return nil
	})
}

// Status is the state of a project's server copy.
type Status struct {
	Name     string   `json:"name"`
	Branch   string   `json:"branch"`
	Head     string   `json:"head"`
	Changed  []string `json:"changed"` // uncommitted edits on the server
	LastTime int64    `json:"last_time,omitempty"`
	LastLine string   `json:"last_line,omitempty"`
}

// ProjectStatus returns a project's status.
func (v *Vault) ProjectStatus(name string) (*Status, error) {
	r, err := v.Repo(name)
	if err != nil {
		return nil, err
	}
	s := &Status{Name: name, Branch: Branch(r)}
	if s.Head, err = r.Head(); err != nil {
		return nil, err
	}
	if s.Changed, err = r.Changed(); err != nil {
		return nil, err
	}
	if s.Head != "" {
		line, _ := r.Line("log", "-1", "--format=%ct %s", s.Head)
		ts, subj, _ := strings.Cut(line, " ")
		fmt.Sscan(ts, &s.LastTime)
		s.LastLine = subj
	}
	return s, nil
}

// Since counts the commits on main that a checkout's base doesn't have.
func (v *Vault) Since(name, base string) (int, error) {
	r, err := v.Repo(name)
	if err != nil {
		return 0, err
	}
	head, err := r.Head()
	if err != nil || head == "" {
		return 0, err
	}
	rng := head
	if base != "" {
		rng = base + ".." + head
	}
	s, err := r.Line("rev-list", "--count", rng)
	if err != nil {
		return 0, err
	}
	var n int
	fmt.Sscan(s, &n)
	return n, nil
}

// CommitFile writes one file in a project and commits only that file.
func (v *Vault) CommitFile(name, path string, text []byte, message string) error {
	if path == "" || strings.Contains(path, "..") || filepath.IsAbs(path) {
		return fmt.Errorf("bad path %q", path)
	}
	defer v.Lock(name)()
	r, err := v.Repo(name) // under the lock: it may have been deleted meanwhile
	if err != nil {
		return err
	}
	full := filepath.Join(r.Dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o775); err != nil {
		return err
	}
	if err := os.WriteFile(full, text, 0o664); err != nil {
		return err
	}
	c := v.committer(r)
	if _, err := c.Run(nil, "add", "--", path); err != nil {
		return err
	}
	if out, _ := c.Line("diff", "--cached", "--name-only", "--", path); out == "" {
		return nil // no change
	}
	_, err = c.Run(nil, "commit", "-q", "--no-verify", "-m", message, "--", path)
	return err
}

// ImportRef is where an import pushes a ref before FinishImport takes it in:
// refs/heads/x goes to refs/projectvault/import/heads/x.
const ImportRef = "refs/projectvault/import/"

// ErrNotEmpty means a project already has history.
var ErrNotEmpty = errors.New("this project has history already; import only into a new, empty project")

// FinishImport makes what an import pushed the project's history: its branches
// and tags, with branch checked out in the server's folder. Only an empty
// project can take an import.
func (v *Vault) FinishImport(name, branch string) error {
	r, err := v.Repo(name)
	if err != nil {
		return err
	}
	defer v.Lock(name)()
	if head, err := r.Head(); err != nil {
		return err
	} else if head != "" {
		return ErrNotEmpty
	}
	if ch, _ := r.Changed(); len(ch) > 0 {
		return ErrNotEmpty
	}
	out, err := r.Line("for-each-ref", "--format=%(refname) %(objectname)", ImportRef)
	if err != nil {
		return err
	}
	if out == "" {
		return errors.New("nothing was pushed for the import")
	}
	var refs [][2]string
	for _, l := range strings.Split(out, "\n") {
		ref, sha, _ := strings.Cut(l, " ")
		refs = append(refs, [2]string{"refs/" + strings.TrimPrefix(ref, ImportRef), sha})
	}
	if branch == "" {
		branch = "main"
	}
	found := false
	for _, rs := range refs {
		if rs[0] == "refs/heads/"+branch {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("the import has no branch %q", branch)
	}
	for _, rs := range refs {
		if _, err := r.Run(nil, "update-ref", rs[0], rs[1]); err != nil {
			return err
		}
	}
	if _, err := r.Run(nil, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return err
	}
	if _, err := r.Run(nil, "reset", "-q", "--hard"); err != nil {
		return err
	}
	for _, rs := range refs {
		_, _ = r.Run(nil, "update-ref", "-d", ImportRef+strings.TrimPrefix(rs[0], "refs/"))
	}
	return nil
}
