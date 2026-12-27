package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

// The daily job: each project's size, a check of its history, what GitHub
// says about its public repository. (Backups are the server's job: ArkNAS
// backs up ProjectVault's data folder.)
//
// A full `git fsck` reads every object, so running it on everything fills the
// memory with file cache and keeps the disks busy. It runs on a new project,
// then about every four weeks, on days spread over the projects; and every
// day while a project's last check found a problem. In between, a project
// whose branches or tags moved gets the light check, which follows the
// history and sees that nothing is missing, without reading the files in it.

const (
	dailyEvery = 24 * time.Hour
	fullEvery  = 28 * 24 * time.Hour
	lookEvery  = time.Hour // how often to look for projects that are due
)

// GitHubAPI is GitHub's API address (tests point it elsewhere).
var GitHubAPI = "https://api.github.com"

var running atomic.Bool

// Maintain checks the projects that are due, first after `first` and then
// every hour, until ctx ends. What was checked before a restart isn't checked
// again until it is due.
func (s *Server) Maintain(ctx context.Context, first time.Duration) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.runChecks(ctx, time.Now(), false)
		t.Reset(lookEvery)
	}
}

// Running says whether the job is running now.
func Running() bool { return running.Load() }

// RunChecks does the daily job for every project now, due or not (full checks
// still only where they are due); it does nothing if it is running already.
func (s *Server) RunChecks(ctx context.Context) { s.runChecks(ctx, time.Now(), true) }

func (s *Server) runChecks(ctx context.Context, now time.Time, all bool) {
	if !running.CompareAndSwap(false, true) {
		return
	}
	defer running.Store(false)
	names, err := s.V.Names()
	if err != nil {
		log.Printf("checks: %v", err)
		return
	}
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		if m := s.Store.MetaOf(n); all || now.Sub(m.SizeAt) >= dailyEvery {
			s.checkProject(ctx, n, now, false)
		}
	}
}

// CheckProject measures one project, checks its history in full and asks GitHub.
func (s *Server) CheckProject(ctx context.Context, name string) {
	s.checkProject(ctx, name, time.Now(), true)
}

func (s *Server) checkProject(ctx context.Context, name string, now time.Time, full bool) {
	r, err := s.V.Repo(name)
	if err != nil {
		return
	}
	now = now.UTC()
	size := dirSize(r.Dir)
	old := s.Store.MetaOf(name)
	refs, rerr := refsSum(r) // before the check: a push during it counts as new
	full = full || fullDue(name, old, now)
	health, fullAt, checked := old.Health, lastFull(old), old.CheckedRefs
	if full || rerr != nil || refs != old.CheckedRefs {
		args := []string{"fsck", "--no-dangling", "--no-progress"}
		if !full {
			args = append(args, "--connectivity-only")
		}
		cctx, cancel := context.WithTimeout(ctx, time.Hour)
		_, ferr := r.RunCtx(cctx, nil, args...)
		cancel()
		if ctx.Err() != nil {
			return // stopped half-way: that says nothing about the project
		}
		health = store.Check{At: now, OK: ferr == nil}
		if ferr != nil {
			health.Msg = firstLine(ferr.Error())
		} else {
			checked = refs
			if full {
				fullAt = now
			}
		}
	}
	gh := s.askGitHub(ctx, r)
	defer s.V.Lock(name)()
	if _, err := s.V.Repo(name); err != nil {
		return // deleted meanwhile
	}
	_ = s.Store.EditMeta(name, func(m *store.Meta) {
		m.Size, m.SizeAt = size, now
		m.Health, m.FullAt, m.CheckedRefs = health, fullAt, checked
		if gh != nil {
			m.GitHub = *gh
		}
	})
}

// lastFull is when a project last passed a full check. Before FullAt was
// kept, every check was a full one.
func lastFull(m store.Meta) time.Time {
	if m.FullAt.IsZero() && m.CheckedRefs == "" && m.Health.OK {
		return m.Health.At
	}
	return m.FullAt
}

// fullDue says whether a project needs a full check: it never passed one, its
// last check found a problem (the light check could miss it), or its day has
// come. Each project has its own day in the four weeks, set by its name, so
// they don't all fall together.
func fullDue(name string, m store.Meta, now time.Time) bool {
	last := lastFull(m)
	if last.IsZero() || !m.Health.OK {
		return true
	}
	h := fnv.New32a()
	h.Write([]byte(name))
	period := int64(fullEvery / time.Second)
	turn := func(t time.Time) int64 { return (t.Unix() + int64(h.Sum32())%period) / period }
	return turn(now) > turn(last)
}

// refsSum changes when any branch, tag or other ref of r does.
func refsSum(r gitx.Repo) (string, error) {
	out, err := r.Run(nil, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(out)), nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// githubRepo reads the GitHub address in a project's rules, as owner/name.
func githubRepo(r gitx.Repo) (url, ownerName string) {
	text, err := r.Run(nil, "show", "refs/heads/"+vault.Branch(r)+":"+publish.RulesFile)
	if err != nil {
		return "", ""
	}
	rules, err := publish.ParseRules(text)
	if err != nil || rules.Public.GitHub == "" {
		return "", ""
	}
	u := strings.TrimSuffix(strings.TrimSuffix(rules.Public.GitHub, "/"), ".git")
	i := strings.Index(u, "github.com/")
	if i < 0 {
		return u, ""
	}
	return u, u[i+len("github.com/"):]
}

// askGitHub asks GitHub whether the public repository is there and whether
// it is private. nil if the project has no GitHub address.
func (s *Server) askGitHub(ctx context.Context, r gitx.Repo) *store.GitHub {
	u, on := githubRepo(r)
	if u == "" {
		return nil
	}
	g := &store.GitHub{At: time.Now().UTC(), Repo: u}
	if on == "" || strings.Count(on, "/") != 1 {
		g.Err = "not a github.com address"
		return g
	}
	tok := ""
	s.Store.View(func(st *store.State) { tok = st.GitHubToken })
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(cctx, "GET", GitHubAPI+"/repos/"+on, nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.Err = "GitHub didn't answer"
		return g
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var v struct {
			Private bool `json:"private"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			g.Err = "odd answer from GitHub"
			return g
		}
		g.Found, g.Private = true, v.Private
	case http.StatusNotFound:
		if tok == "" {
			g.Err = "not found (or private: add a GitHub token to see it)"
		} else {
			g.Err = "not on GitHub, or the token can't see it"
		}
	default:
		g.Err = fmt.Sprintf("GitHub answered %d", resp.StatusCode)
	}
	return g
}
