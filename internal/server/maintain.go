package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pingpongshow/projectvault/internal/gitx"
	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

// The daily job: each project's size, an integrity check of its history,
// what GitHub says about its public repository; then the backup copy.

// GitHubAPI is GitHub's API address (tests point it elsewhere).
var GitHubAPI = "https://api.github.com"

var running atomic.Bool

// Maintain runs the daily job now and then every day, until ctx ends.
func (s *Server) Maintain(ctx context.Context, first time.Duration) {
	t := time.NewTimer(first)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.RunChecks(ctx)
		t.Reset(24 * time.Hour)
	}
}

// Running says whether the job is running now.
func Running() bool { return running.Load() }

// RunChecks runs the job once; it does nothing if it is running already.
func (s *Server) RunChecks(ctx context.Context) {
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
		s.CheckProject(ctx, n)
	}
	s.Backup(ctx, names)
}

// CheckProject measures one project, checks its history and asks GitHub.
func (s *Server) CheckProject(ctx context.Context, name string) {
	r, err := s.V.Repo(name)
	if err != nil {
		return
	}
	size := dirSize(r.Dir)
	cctx, cancel := context.WithTimeout(ctx, time.Hour)
	_, ferr := r.RunCtx(cctx, nil, "fsck", "--no-dangling", "--no-progress")
	cancel()
	health := store.Check{At: time.Now().UTC(), OK: ferr == nil}
	if ferr != nil {
		health.Msg = firstLine(ferr.Error())
	}
	gh := s.askGitHub(ctx, r)
	_ = s.Store.EditMeta(name, func(m *store.Meta) {
		m.Size, m.SizeAt, m.Health = size, time.Now().UTC(), health
		if gh != nil {
			m.GitHub = *gh
		}
	})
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

// Backup copies every project's history into the backup folder, as bare
// repositories that only ever gain: a branch deleted here stays there. The
// state file goes too, without the GitHub token and the sign-in sessions.
// Unsaved edits on the server are not in the history and are not copied.
func (s *Server) Backup(ctx context.Context, names []string) {
	var dir string
	s.Store.View(func(st *store.State) { dir = st.Backup.Dir })
	if dir == "" {
		return
	}
	res := store.Check{At: time.Now().UTC(), OK: true}
	var bad []string
	err := func() error {
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			return fmt.Errorf("the backup folder %s isn't there (is it mounted in the container?)", dir)
		}
		pd := filepath.Join(dir, "projects")
		if err := os.MkdirAll(pd, 0o775); err != nil {
			return err
		}
		for _, n := range names {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r, err := s.V.Repo(n)
			if err != nil {
				continue
			}
			if err := backupOne(ctx, r, filepath.Join(pd, n+".git")); err != nil {
				bad = append(bad, n+": "+firstLine(err.Error()))
			}
		}
		b, err := s.Store.Snapshot()
		if err != nil {
			return err
		}
		tmp := filepath.Join(dir, ".projectvault.json.tmp")
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, filepath.Join(dir, "projectvault.json"))
	}()
	switch {
	case err != nil:
		res.OK, res.Msg = false, err.Error()
	case len(bad) > 0:
		res.OK, res.Msg = false, fmt.Sprintf("%d of %d not copied: %s", len(bad), len(names), strings.Join(bad, "; "))
	default:
		res.Msg = fmt.Sprintf("%d projects copied", len(names))
	}
	_ = s.Store.Update(func(st *store.State) error { st.Backup.Last = res; return nil })
}

func backupOne(ctx context.Context, r gitx.Repo, to string) error {
	b := gitx.Repo{Dir: to}
	if _, err := os.Stat(filepath.Join(to, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(to, 0o775); err != nil {
			return err
		}
		if _, err := b.Run(nil, "init", "-q", "--bare"); err != nil {
			return err
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	_, err := b.RunCtx(cctx, nil, "fetch", "-q", "--no-prune", "--no-write-fetch-head", r.Dir,
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*", "+refs/projectvault/*:refs/projectvault/*")
	if err != nil {
		return err
	}
	if h := vault.Branch(r); h != "" {
		_, _ = b.Run(nil, "symbolic-ref", "HEAD", "refs/heads/"+h)
	}
	return nil
}
