package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

// Deleting projects is only for the owner, signed in on the web page: the API
// that computers use has no way to do it.

type deleteData struct {
	Meta      store.Meta
	Commits   int
	Changed   int
	Comments  int
	Checkouts []store.Checkout
	GitHub    string
}

// deletePage shows what a project holds and asks for its name.
func (s *Server) deletePage(w http.ResponseWriter, r *http.Request) {
	s.askDelete(w, r.URL.Query().Get("name"), "")
}

func (s *Server) askDelete(w http.ResponseWriter, name, problem string) {
	repo, err := s.V.Repo(name)
	if err != nil {
		http.Error(w, "no such project", http.StatusNotFound)
		return
	}
	d := deleteData{Meta: s.Store.MetaOf(name), Comments: len(s.Store.Comments(name)), Checkouts: s.openCheckouts(name)}
	d.GitHub, _ = githubRepo(repo)
	// A damaged project must be deletable too, so what can't be read is left out.
	if n, err := repo.Line("rev-list", "--count", "--all"); err == nil {
		d.Commits, _ = strconv.Atoi(n)
	}
	if ch, err := repo.Changed(); err == nil {
		d.Changed = len(ch)
	}
	s.render(w, "delete", page{Title: "Delete " + name, Project: name, Data: d, Error: problem})
}

func (s *Server) deletePost(w http.ResponseWriter, r *http.Request) {
	name := r.FormValue("name")
	if strings.TrimSpace(r.FormValue("confirm")) != name {
		s.askDelete(w, name, "Not deleted: that isn't the project's name.")
		return
	}
	if _, err := s.V.Delete(name); err != nil {
		back(w, r, "/settings", "Not deleted: "+err.Error())
		return
	}
	back(w, r, "/settings", name+" is deleted. You can restore it under Deleted projects.")
}

func (s *Server) restorePost(w http.ResponseWriter, r *http.Request) {
	name, err := s.V.Restore(r.FormValue("id"))
	switch {
	case errors.Is(err, vault.ErrExists):
		back(w, r, "/settings", "Not restored: another project has that name now.")
	case err != nil:
		back(w, r, "/settings", "Not restored: "+err.Error())
	default:
		back(w, r, "/p/"+url.PathEscape(name), "Restored.")
	}
}

func (s *Server) purgePost(w http.ResponseWriter, r *http.Request) {
	name, err := s.V.Purge(r.FormValue("id"))
	if err != nil {
		back(w, r, "/settings", "Not fully deleted: "+err.Error())
		return
	}
	back(w, r, "/settings", name+" is deleted for good.")
}
