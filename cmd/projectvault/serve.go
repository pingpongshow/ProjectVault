package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/server"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// serve runs the server: web UI, API, git over HTTP and publishing, on one port.
func serve(args []string) int {
	fs := flag.NewFlagSet("projectvault serve", flag.ExitOnError)
	data := fs.String("data", env("PV_DATA", "/data"), "folder for projects and the app's state")
	listen := fs.String("listen", env("PV_LISTEN", ":7700"), "address to listen on")
	name := fs.String("name", env("PV_PUBLISH_NAME", "pingpongshow"), "name on public commits and on the server's own commits")
	email := fs.String("email", env("PV_PUBLISH_EMAIL", "238887038+pingpongshow@users.noreply.github.com"), "email on public commits and on the server's own commits")
	share := fs.String("share", env("PV_SHARE_URL", ""), "where the projects folder is on the network share, such as smb://server/projectvault/projects")
	maxPush := fs.String("max-push", env("PV_MAX_PUSH", ""), "largest push taken, such as 16G (default 16G)")
	_ = fs.Parse(args)

	if *maxPush != "" {
		n, err := server.ParseSize(*maxPush)
		if err != nil {
			log.Fatal("PV_MAX_PUSH: ", err)
		}
		server.MaxPush = n
	}
	// Pushes are stored on the data volume while they are taken in, not in
	// the container's own /tmp; left-overs from a stop part way are cleared.
	server.SpoolDir = filepath.Join(*data, ".push-spool")
	_ = os.RemoveAll(server.SpoolDir)
	_ = os.MkdirAll(server.SpoolDir, 0o700)

	projects := filepath.Join(*data, "projects")
	if err := os.MkdirAll(projects, 0o775); err != nil {
		log.Fatal(err)
	}
	st, err := store.Open(filepath.Join(*data, "projectvault.json"))
	if err != nil {
		log.Fatal(err)
	}
	v := vault.New(projects, st, *name, *email)
	// Keep the repository settings and the push guard current in every project.
	if names, err := v.Names(); err == nil {
		for _, n := range names {
			if r, err := v.Repo(n); err == nil {
				if err := vault.Prepare(r); err != nil {
					log.Printf("%s: %v", n, err)
				}
			}
		}
	}

	who := publish.Identity{Name: *name, Email: *email}
	opts := func(dry bool) publish.Options {
		o := publish.Options{Who: who, Dry: dry}
		st.View(func(s *store.State) {
			o.Token = s.GitHubToken
			o.Words = append([]string{}, s.PrivateWords...)
		})
		return o
	}
	srv := server.New(v)
	server.PublishOptions = opts
	server.ShareURL = *share
	srv.Publish = func(project string, dry bool) (any, error) {
		r, err := v.Repo(project)
		if err != nil {
			return nil, err
		}
		defer v.Lock(project)()
		// What is published is the history; unsaved edits on the server are
		// not in it until they are saved as a version.
		return publish.Publish(r, project, opts(dry))
	}

	// Sizes, integrity checks and GitHub state: every day for each project,
	// looking for those that are due from soon after the start.
	go srv.Maintain(context.Background(), 2*time.Minute)

	listenAdmin(srv)
	hs := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 20 * time.Second,
	}
	log.Printf("ProjectVault %s on %s, projects in %s", version, *listen, projects)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	return 0
}
