package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pingpongshow/projectvault/internal/server"
	"github.com/pingpongshow/projectvault/internal/store"
)

// The admin socket lets someone with a shell in the server's container (root
// on the host, through docker exec) approve a computer's sign-in without the
// web page. It lives in the container's own /tmp, never in the data folder, so
// nothing outside the container can reach it.
func adminSocket() string {
	if p := os.Getenv("PV_ADMIN_SOCKET"); p != "" {
		return p
	}
	return filepath.Join(os.TempDir(), "projectvault-admin.sock")
}

type waiting struct {
	Code    string    `json:"code"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`
}

func listenAdmin(srv *server.Server) {
	p := adminSocket()
	os.Remove(p)
	l, err := net.Listen("unix", p)
	if err != nil {
		fmt.Fprintln(os.Stderr, "admin socket:", err)
		return
	}
	os.Chmod(p, 0o600)
	m := http.NewServeMux()
	m.HandleFunc("GET /pending", func(w http.ResponseWriter, r *http.Request) {
		out := []waiting{}
		srv.Store.View(func(st *store.State) {
			for _, x := range st.Pending {
				if x.Token == "" && time.Since(x.Created) < 15*time.Minute {
					out = append(out, waiting{x.Code, x.Name, x.Created})
				}
			}
		})
		json.NewEncoder(w).Encode(out)
	})
	m.HandleFunc("POST /approve/{code}", func(w http.ResponseWriter, r *http.Request) {
		if err := srv.ApproveDevice(r.PathValue("code")); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		io.WriteString(w, "approved\n")
	})
	go http.Serve(l, m)
}

// admin is "projectvault admin pending" and "projectvault admin approve CODE".
func admin(args []string) int {
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", adminSocket())
		}}}
	var resp *http.Response
	var err error
	switch {
	case len(args) == 1 && args[0] == "pending":
		resp, err = hc.Get("http://admin/pending")
	case len(args) == 2 && args[0] == "approve":
		resp, err = hc.Post("http://admin/approve/"+url.PathEscape(strings.TrimSpace(args[1])), "", nil)
	default:
		fmt.Fprintln(os.Stderr, "usage: projectvault admin pending | approve CODE   (inside the server's container)")
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "can't reach the server's admin socket (run this inside its container):", err)
		return 1
	}
	defer resp.Body.Close()
	if args[0] == "pending" {
		var ws []waiting
		json.NewDecoder(resp.Body).Decode(&ws)
		if len(ws) == 0 {
			fmt.Println("No sign-ins waiting.")
		}
		for _, x := range ws {
			fmt.Printf("%s  %s  (%s ago)\n", x.Code, x.Name, time.Since(x.Created).Round(time.Second))
		}
		return 0
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprint(os.Stderr, string(b))
		return 1
	}
	fmt.Print(string(b))
	return 0
}
