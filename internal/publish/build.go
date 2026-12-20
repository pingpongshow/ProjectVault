package publish

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/pingpongshow/projectvault/internal/gitx"
)

// Identity of every public commit.
type Identity struct{ Name, Email string }

// Repository config keys where a project's publish state is kept. The base pair
// is part of the input of Build: change it and the public history changes.
const (
	cfgBasePrivate = "projectvault.basePrivate" // P0: private commit the public history lines up with
	cfgBasePublic  = "projectvault.basePublic"  // G0: public commit it continues from
	cfgBaseSet     = "projectvault.baseSet"     // "true" once the base was decided
	cfgPushed      = "projectvault.pushed"      // last public commit pushed to GitHub
	// The private heads of each push since the base, in order (a list). The
	// commits of one push are built with the rules at its head; commits not
	// yet pushed with the rules at the current head.
	cfgPushedPrivate = "projectvault.pushedPrivate"
)

// PublicRef is where the public history is kept in the project's repository.
func PublicRef(branch string) string { return "refs/projectvault/public/" + branch }

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// LineUpMessage is the message of the commit that brings GitHub's copy in line
// with the project when they differ at the start.
const LineUpMessage = "Brought in line with ProjectVault"

// Builder computes the public history of one repository.
type Builder struct {
	Repo   gitx.Repo
	Who    Identity
	rules  map[string]*Matcher // by blob of RulesFile ("" = none)
	trees  map[string]string   // private commit → filtered tree
	index  string
	defaul *Matcher

	at   map[string]*Matcher // commit → the rules it is built with; missing: its own (old projects)
	keep map[string]string   // path → "mode sha" on GitHub at the start
	kept map[string]bool     // paths kept from GitHub
}

func (b *Builder) git() gitx.Repo { return b.Repo }

// matcherAt returns the rules as they are in commit c. A commit before the rules
// file existed uses the first rules file of the history (dflt).
func (b *Builder) matcherAt(c string) (*Matcher, error) {
	blob, err := b.Repo.Line("rev-parse", "-q", "--verify", c+":"+RulesFile)
	if err != nil {
		if gitx.ExitCode(err) != 1 && gitx.ExitCode(err) != 128 {
			return nil, err
		}
		blob = ""
	}
	if blob == "" && b.defaul != nil {
		return b.defaul, nil
	}
	if m, ok := b.rules[blob]; ok {
		return m, nil
	}
	var text []byte
	if blob != "" {
		if text, err = b.Repo.Run(nil, "cat-file", "blob", blob); err != nil {
			return nil, err
		}
	}
	r, err := ParseRules(text)
	if err != nil {
		return nil, fmt.Errorf("%s in %.10s: %w", RulesFile, c, err)
	}
	m := NewMatcher(r.Public.Never)
	b.rules[blob] = m
	return m, nil
}

// Tree returns commit c's tree without the private paths.
func (b *Builder) Tree(c string) (string, error) {
	if t, ok := b.trees[c]; ok {
		return t, nil
	}
	m, err := b.matcherAt(c)
	if err != nil {
		return "", err
	}
	open := false
	if am, ok := b.at[c]; ok {
		m, open = am, true
	}
	out, err := b.Repo.Run(nil, "ls-tree", "-r", "-z", "--full-tree", c)
	if err != nil {
		return "", err
	}
	var info bytes.Buffer
	for _, ent := range bytes.Split(out, []byte{0}) {
		if len(ent) == 0 {
			continue
		}
		meta, path, ok := bytes.Cut(ent, []byte{'\t'})
		if !ok {
			continue
		}
		if m.Private(string(path)) {
			// Never delete from GitHub what a default rule alone would hide:
			// keep GitHub's own copy, and say so.
			if gh, ok := b.keep[string(path)]; ok && open && m.ByDefaultOnly(string(path)) {
				fmt.Fprintf(&info, "%s\t%s\x00", gh, path)
				b.kept[string(path)] = true
			}
			continue
		}
		f := strings.Fields(string(meta)) // mode type sha
		fmt.Fprintf(&info, "%s %s\t%s\x00", f[0], f[2], path)
	}
	_ = os.Remove(b.index)
	r := b.Repo.With("GIT_INDEX_FILE=" + b.index)
	if _, err := r.Run(nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	if _, err := r.Run(info.Bytes(), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	tree, err := r.Line("write-tree")
	if err != nil {
		return "", err
	}
	b.trees[c] = tree
	return tree, nil
}

var dropLine = regexp.MustCompile(`(?im)^[ \t]*(co-authored-by:.*|.*generated with \[?claude.*|.*generated with claude code.*)$\n?`)

// Message returns the public message for a private one: the same, without
// co-author and "generated with" lines.
func Message(msg string) string {
	msg = dropLine.ReplaceAllString(msg, "")
	msg = strings.TrimRight(msg, " \t\n") + "\n"
	if strings.TrimSpace(msg) == "" {
		return "Update\n"
	}
	return msg
}

// commit makes the public commit for private commit c, with tree and parent.
func (b *Builder) commit(c, tree, parent, msg string) (string, error) {
	dates, err := b.Repo.Line("log", "-1", "--format=%ad%n%cd", "--date=raw", c)
	if err != nil {
		return "", err
	}
	ad, cd, _ := strings.Cut(dates, "\n")
	if msg == "" {
		raw, err := b.Repo.Run(nil, "log", "-1", "--format=%B", c)
		if err != nil {
			return "", err
		}
		msg = Message(string(raw))
	}
	r := b.Repo.With(append(gitx.Identity(b.Who.Name, b.Who.Email),
		"GIT_AUTHOR_DATE="+ad, "GIT_COMMITTER_DATE="+cd)...)
	args := []string{"commit-tree", "--no-gpg-sign", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	out, err := r.Run([]byte(msg), append(args, "-F", "-")...)
	return strings.TrimSpace(string(out)), err
}

// Base is the pair the public history starts from.
type Base struct {
	Private string // P0; "" = the whole history
	Public  string // G0; "" = no public history yet
}

// ReadBase reads a project's base; ok is false if it was never decided.
func ReadBase(r gitx.Repo) (Base, bool) {
	return Base{Private: r.Config(cfgBasePrivate), Public: r.Config(cfgBasePublic)}, r.Config(cfgBaseSet) == "true"
}

// SetBase stores a project's base.
// Nothing has been pushed from a new base yet, so the push marks (the last
// public commit pushed and the push heads) are cleared: a stale mark would make
// Build treat the project as pushed before push heads were kept, and use each
// commit's own rules.
func SetBase(r gitx.Repo, b Base) error {
	for k, v := range map[string]string{cfgBasePrivate: b.Private, cfgBasePublic: b.Public, cfgBaseSet: "true",
		cfgPushed: "", cfgPushedPrivate: ""} {
		if v == "" {
			_, _ = r.Run(nil, "config", "--unset-all", k)
			continue
		}
		if err := r.SetConfig(k, v); err != nil {
			return err
		}
	}
	return nil
}

// Build computes the public history of branch from base and returns its tip
// ("" if nothing is public). The same inputs always give the same commits.
func Build(r gitx.Repo, who Identity, branch string, base Base) (string, error) {
	out, err := build(r, who, branch, base)
	return out.Public, err
}

// built is what build made.
type built struct {
	Public  string   // the public tip
	Private string   // the private head it was built from
	Kept    []string // paths kept as they are on GitHub
}

func build(r gitx.Repo, who Identity, branch string, base Base) (built, error) {
	var res built
	gitDir, err := r.Line("rev-parse", "--absolute-git-dir")
	if err != nil {
		return res, err
	}
	b := &Builder{Repo: r, Who: who, rules: map[string]*Matcher{}, trees: map[string]string{},
		index: filepath.Join(gitDir, "projectvault-public.index"),
		at:    map[string]*Matcher{}, keep: map[string]string{}, kept: map[string]bool{}}
	defer os.Remove(b.index)

	head, err := r.Resolve("refs/heads/" + branch)
	if err != nil || head == "" {
		res.Public = base.Public
		return res, err
	}
	res.Private = head
	rng := []string{"rev-list", "--first-parent", "--reverse", head}
	if base.Private != "" {
		rng = append(rng, "^"+base.Private)
	}
	list, err := r.Line(rng...)
	if err != nil {
		return res, err
	}
	commits := strings.Fields(list)

	// Commits from before the rules file existed use the first one there is.
	for _, c := range commits {
		if blob, err := r.Line("rev-parse", "-q", "--verify", c+":"+RulesFile); err == nil && blob != "" {
			if b.defaul, err = b.matcherAt(c); err != nil {
				return res, err
			}
			break
		}
	}

	// Each push since the base was built with the rules at its own head, and
	// what isn't pushed yet with the rules at the current head, so a path made
	// private later never shows up in a commit that isn't public yet. A project
	// pushed before this was known (pushed set, no push heads) keeps the old
	// way: each commit with its own rules.
	pushed := r.Config(cfgPushed)
	heads := []string{}
	if out, err := r.Line("config", "--get-all", cfgPushedPrivate); err == nil && out != "" {
		heads = strings.Fields(out)
	}
	mode := "segments"
	if pushed != "" && pushed != base.Public && len(heads) == 0 {
		mode = "per-commit"
	}
	if mode == "segments" {
		order := commits
		if base.Private != "" {
			order = append([]string{base.Private}, commits...)
		}
		i := 0
		for _, h := range append(heads, head) {
			m, err := b.matcherAt(h)
			if err != nil {
				return res, err
			}
			for i < len(order) {
				c := order[i]
				b.at[c] = m
				i++
				if c == h {
					break
				}
			}
		}
		if base.Public != "" {
			out, err := r.Run(nil, "ls-tree", "-r", "-z", "--full-tree", base.Public)
			if err != nil {
				return res, err
			}
			for _, ent := range bytes.Split(out, []byte{0}) {
				meta, path, ok := bytes.Cut(ent, []byte{'\t'})
				if !ok {
					continue
				}
				if f := strings.Fields(string(meta)); len(f) == 3 {
					b.keep[string(path)] = f[0] + " " + f[2]
				}
			}
		}
	}
	rulesBlob, _ := r.Line("rev-parse", "-q", "--verify", head+":"+RulesFile)

	prev := base.Public
	prevTree := emptyTree
	if prev != "" {
		if prevTree, err = r.Line("rev-parse", prev+"^{tree}"); err != nil {
			return res, fmt.Errorf("the public start %.10s isn't in this repository: %w", prev, err)
		}
	}
	cache, err := loadCache(gitDir, base, who, fmt.Sprintf("%s %s %s", mode, strings.Join(heads, ","), rulesBlob))
	if err != nil {
		return res, err
	}
	step := func(c, msg string) error {
		if p, ok := cache.m[c]; ok {
			if p != prev {
				if prevTree, err = r.Line("rev-parse", p+"^{tree}"); err != nil {
					return err
				}
				prev = p
			}
			return nil
		}
		tree, err := b.Tree(c)
		if err != nil {
			return err
		}
		if tree != prevTree {
			nc, err := b.commit(c, tree, prev, msg)
			if err != nil {
				return err
			}
			prev, prevTree = nc, tree
		}
		if prev != "" {
			cache.put(c, prev)
		}
		return nil
	}
	if base.Private != "" {
		// Bring the public side in line with the start, if they differ.
		if err := step(base.Private, LineUpMessage+"\n"); err != nil {
			return res, err
		}
	}
	for _, c := range commits {
		if err := step(c, ""); err != nil {
			return res, err
		}
	}
	if err := cache.save(); err != nil {
		return res, err
	}
	if prev != "" {
		if _, err := r.Run(nil, "update-ref", PublicRef(branch), prev); err != nil {
			return res, err
		}
	}
	res.Public = prev
	for p := range b.kept {
		res.Kept = append(res.Kept, p)
	}
	sort.Strings(res.Kept)
	return res, nil
}

// cache maps private commits to public ones, so a publish doesn't recompute the
// whole history. It is only a cache: deleting it gives the same result.
type cache struct {
	path string
	key  string
	m    map[string]string
	new  []string
}

func loadCache(gitDir string, base Base, who Identity, rules string) (*cache, error) {
	c := &cache{path: filepath.Join(gitDir, "projectvault-public.map"), m: map[string]string{},
		key: fmt.Sprintf("v2 %s %s %s <%s> %s", base.Private, base.Public, who.Name, who.Email, rules)}
	f, err := os.Open(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() || sc.Text() != c.key {
		return c, nil // another base or identity: start over
	}
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), " "); ok {
			c.m[k] = v
		}
	}
	return c, sc.Err()
}

func (c *cache) put(k, v string) {
	c.m[k] = v
	c.new = append(c.new, k+" "+v)
}

func (c *cache) save() error {
	if len(c.new) == 0 {
		return nil
	}
	var buf bytes.Buffer
	buf.WriteString(c.key + "\n")
	for k, v := range c.m {
		buf.WriteString(k + " " + v + "\n")
	}
	tmp := c.path + ".new"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}
