// Command projectvault is the ProjectVault server: web UI, API, git over HTTP
// and publishing to GitHub, on one port.
package main

import (
	"errors"
	"flag"
	"fmt"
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

var version = "dev"

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	data := flag.String("data", env("PV_DATA", "/data"), "folder for projects and the app's state")
	listen := flag.String("listen", env("PV_LISTEN", ":7700"), "address to listen on")
	name := flag.String("name", env("PV_PUBLISH_NAME", "pingpongshow"), "name on public commits and on the server's own commits")
	email := flag.String("email", env("PV_PUBLISH_EMAIL", "238887038+pingpongshow@users.noreply.github.com"), "email on public commits and on the server's own commits")
	share := flag.String("share", env("PV_SHARE_URL", ""), "where the projects folder is on the network share, such as smb://server/projectvault/projects")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if len(flag.Args()) > 0 && flag.Arg(0) != "serve" {
		log.Fatalf("unknown command %q (the only one is serve)", flag.Arg(0))
	}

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
		// Server edits go into the history first, so what is published is
		// what is on the server.
		if _, err := v.SaveEdits(r); err != nil {
			return nil, err
		}
		return publish.Publish(r, project, opts(dry))
	}

	hs := &http.Server{
		Addr:              *listen,
		Handler:           srv,
		ReadHeaderTimeout: 20 * time.Second,
	}
	log.Printf("ProjectVault %s on %s, projects in %s", version, *listen, projects)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
