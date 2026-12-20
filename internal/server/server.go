// Package server is the HTTP side: web UI, JSON API and git over HTTP.
package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pingpongshow/projectvault/internal/publish"
	"github.com/pingpongshow/projectvault/internal/store"
	"github.com/pingpongshow/projectvault/internal/vault"
)

// Downloads is the folder of projectvault builds served at /download/.
var Downloads = "/usr/local/share/projectvault/downloads"

// Server serves everything on one port.
type Server struct {
	V     *vault.Vault
	Store *store.Store
	// Publish runs a publish (set by main; nil disables it).
	Publish PublishFunc

	mux      *http.ServeMux
	failMu   sync.Mutex
	failures map[string][]time.Time // failed sign-ins and tokens, by address
}

// PublishFunc publishes a project; dry only computes and checks.
type PublishFunc func(project string, dry bool) (any, error)

// New builds the server.
func New(v *vault.Vault) *Server {
	s := &Server{V: v, Store: v.Store, mux: http.NewServeMux()}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	m := s.mux
	// API for projectvault.
	m.HandleFunc("POST /api/device/start", s.apiDeviceStart)
	m.HandleFunc("POST /api/device/poll", s.apiDevicePoll)
	m.HandleFunc("GET /api/whoami", s.device(s.apiWhoami))
	m.HandleFunc("GET /api/projects", s.device(s.apiProjects))
	m.HandleFunc("POST /api/projects", s.device(s.apiCreate))
	m.HandleFunc("GET /api/projects/{name}", s.device(s.apiProject))
	m.HandleFunc("POST /api/projects/{name}/checkouts", s.device(s.apiCheckout))
	m.HandleFunc("POST /api/projects/{name}/publish", s.device(s.apiPublish))
	m.HandleFunc("POST /api/projects/{name}/lineup-again", s.device(s.apiLineUpAgain))
	m.HandleFunc("POST /api/projects/{name}/import", s.device(s.apiImport))
	m.HandleFunc("DELETE /api/projects/{name}", s.device(s.apiRemoveEmpty))
	m.HandleFunc("GET /api/projects/{name}/large", s.device(s.apiLarge))
	m.HandleFunc("GET /api/checkouts/{id}", s.device(s.apiCheckoutGet))
	m.HandleFunc("POST /api/checkouts/{id}/return", s.device(s.apiReturn))
	m.HandleFunc("POST /api/checkouts/{id}/end", s.device(s.apiEnd))
	// git smart HTTP.
	m.HandleFunc("/git/", s.git)
	// projectvault for other computers, before they are signed in.
	if fi, err := os.Stat(Downloads); err == nil && fi.IsDir() {
		m.Handle("GET /download/", http.StripPrefix("/download/", http.FileServer(http.Dir(Downloads))))
	}
	// Web UI.
	s.uiRoutes()
}

// ---- helpers

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func fail(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, apiError{Error: msg, Code: code})
}

func failErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, vault.ErrNotFound), errors.Is(err, vault.ErrNoCheck):
		fail(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, vault.ErrExists):
		fail(w, http.StatusConflict, "exists", err.Error())
	case errors.Is(err, vault.ErrNotEmpty):
		fail(w, http.StatusConflict, "not_empty", err.Error())
	case errors.Is(err, vault.ErrReturned):
		fail(w, http.StatusConflict, "returned", err.Error())
	case errors.Is(err, vault.ErrNothing):
		fail(w, http.StatusBadRequest, "nothing_handed", err.Error())
	case errors.As(err, new(*vault.ServerEditsError)):
		fail(w, http.StatusConflict, "server_edits", err.Error())
	case errors.Is(err, vault.ErrNotEmptyProject):
		fail(w, http.StatusConflict, "not_empty", err.Error())
	case errors.Is(err, vault.ErrBadName):
		fail(w, http.StatusBadRequest, "bad_name", err.Error())
	default:
		log.Printf("error: %v", err)
		fail(w, http.StatusInternalServerError, "error", err.Error())
	}
}

func readJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	if r.ContentLength == 0 {
		return nil
	}
	return json.NewDecoder(r.Body).Decode(v)
}

// tooMany throttles failed sign-ins and token checks: at most 10 a minute from
// one address. Valid tokens are never held up by it.
func (s *Server) tooMany(r *http.Request) bool {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	ip := clientIP(r)
	cut := time.Now().Add(-time.Minute)
	var keep []time.Time
	for _, t := range s.failures[ip] {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	if keep == nil {
		delete(s.failures, ip)
	} else {
		s.failures[ip] = keep
	}
	return len(keep) >= 10
}

func (s *Server) failed(r *http.Request) {
	s.failMu.Lock()
	if s.failures == nil {
		s.failures = map[string][]time.Time{}
	}
	ip := clientIP(r)
	s.failures[ip] = append(s.failures[ip], time.Now())
	s.failMu.Unlock()
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// tokenFrom reads a device token from Bearer or Basic (password) auth.
func tokenFrom(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if t, ok := strings.CutPrefix(h, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	if b, ok := strings.CutPrefix(h, "Basic "); ok {
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b))
		if err == nil {
			_, pw, _ := strings.Cut(string(raw), ":")
			return pw
		}
	}
	return ""
}

// deviceOf returns the device of a request's token, updating "last used".
func (s *Server) deviceOf(r *http.Request) *store.Device {
	tok := tokenFrom(r)
	if tok == "" {
		return nil
	}
	var dev *store.Device
	s.Store.View(func(st *store.State) {
		if d := st.DeviceByToken(tok); d != nil {
			cp := *d
			dev = &cp
		}
	})
	if dev == nil {
		if !s.tooMany(r) {
			s.failed(r)
		}
		return nil
	}
	if time.Since(dev.LastUsed) > time.Minute {
		_ = s.Store.Update(func(st *store.State) error {
			for _, d := range st.Devices {
				if d.ID == dev.ID {
					d.LastUsed = time.Now().UTC()
				}
			}
			return nil
		})
	}
	return dev
}

type deviceHandler func(w http.ResponseWriter, r *http.Request, d *store.Device)

func (s *Server) device(h deviceHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		d := s.deviceOf(r)
		if d == nil {
			fail(w, http.StatusUnauthorized, "unauthorized", "not signed in: run projectvault login")
			return
		}
		h(w, r, d)
	}
}

// ---- git over HTTP

func (s *Server) git(w http.ResponseWriter, r *http.Request) {
	d := s.deviceOf(r)
	if d == nil {
		w.Header().Set("WWW-Authenticate", `Basic realm="ProjectVault"`)
		http.Error(w, "sign in with a device token", http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/git/")
	name, _, _ := strings.Cut(rest, "/")
	name = strings.TrimSuffix(name, ".git")
	if _, err := s.V.Repo(name); err != nil {
		http.NotFound(w, r)
		return
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		http.Error(w, "git is missing", http.StatusInternalServerError)
		return
	}
	// Pushes may only add to the app's own refs (the pre-receive hook set up by
	// vault.Prepare enforces it); main moves through a return.
	h := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Dir:  s.V.Root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + s.V.Root,
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=" + d.Name,
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=safe.directory",
			"GIT_CONFIG_VALUE_0=*",
			"HOME=" + os.Getenv("HOME"),
		},
		InheritEnv: []string{"PATH"},
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = "/" + rest
	if strings.HasPrefix(rest, name+".git/") {
		r2.URL.Path = "/" + name + strings.TrimPrefix(rest, name+".git")
	}
	if r2.ContentLength > MaxPush {
		http.Error(w, tooLarge(), http.StatusRequestEntityTooLarge)
		return
	}
	// git sends a push over 1 MB as a chunked body, which CGI can't pass on.
	// Spool it to a file first (streamed to disk, never held in memory), so
	// the backend gets a length.
	if len(r2.TransferEncoding) > 0 {
		if SpoolDir != "" {
			_ = os.MkdirAll(SpoolDir, 0o700)
		}
		f, err := os.CreateTemp(SpoolDir, "projectvault-push-")
		if err != nil {
			http.Error(w, "can't take the push", http.StatusInternalServerError)
			return
		}
		defer os.Remove(f.Name())
		defer f.Close()
		n, err := io.Copy(f, http.MaxBytesReader(w, r2.Body, MaxPush))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, tooLarge(), http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "push cut short or not stored: "+err.Error(), http.StatusBadRequest)
			}
			return
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			http.Error(w, "can't take the push", http.StatusInternalServerError)
			return
		}
		r2.Body, r2.ContentLength, r2.TransferEncoding = f, n, nil
		r2.Header.Del("Transfer-Encoding")
	}
	h.ServeHTTP(w, r2)
}

// MaxPush is the largest push the server takes. projectvault serve sets it
// from PV_MAX_PUSH.
var MaxPush int64 = DefaultMaxPush

// DefaultMaxPush is MaxPush unless PV_MAX_PUSH says otherwise.
const DefaultMaxPush int64 = 16 << 30

// SpoolDir is where a push is stored while it is taken in; "" is the system's
// temporary folder. projectvault serve puts it on the data volume, since a
// push can be many GB.
var SpoolDir string

func tooLarge() string {
	return fmt.Sprintf("push too large: the server takes up to %s (PV_MAX_PUSH in the server's settings)", sizeText(MaxPush))
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GB", n>>30)
	case n >= 1<<20:
		return fmt.Sprintf("%d MB", n>>20)
	}
	return fmt.Sprintf("%d bytes", n)
}

// ParseSize reads a size such as 16G, 8192M, 500K or a number of bytes.
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	t = strings.TrimSuffix(strings.TrimSuffix(t, "B"), "I")
	mult := int64(1)
	if t != "" {
		switch t[len(t)-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult > 1 {
			t = t[:len(t)-1]
		}
	}
	n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
	if err != nil || n <= 0 || n > (1<<62)/mult {
		return 0, fmt.Errorf("%q isn't a size (such as 16G or 8192M)", s)
	}
	return n * mult, nil
}

// ---- device sign-in

func (s *Server) apiDeviceStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in); err != nil || strings.TrimSpace(in.Name) == "" || len(in.Name) > 64 {
		fail(w, http.StatusBadRequest, "bad_request", "give the device a name, up to 64 characters")
		return
	}
	code := signInCode()
	secret := store.RandomID(24)
	err := s.Store.Update(func(st *store.State) error {
		keep := st.Pending[:0]
		for _, p := range st.Pending {
			if time.Since(p.Created) < 15*time.Minute {
				keep = append(keep, p)
			}
		}
		if len(keep) >= 20 {
			return errors.New("too many devices waiting; approve or wait 15 minutes")
		}
		st.Pending = append(keep, &store.Pending{
			Code: code, SecretHash: store.HashToken(secret), Name: strings.TrimSpace(in.Name), Created: time.Now().UTC(),
		})
		return nil
	})
	if err != nil {
		fail(w, http.StatusTooManyRequests, "busy", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"code": code, "secret": secret, "approve_at": "/settings#devices"})
}

func (s *Server) apiDevicePoll(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Secret string `json:"secret"`
	}
	if err := readJSON(r, &in); err != nil || in.Secret == "" {
		fail(w, http.StatusBadRequest, "bad_request", "secret missing")
		return
	}
	h := store.HashToken(in.Secret)
	var token string
	found := false
	_ = s.Store.Update(func(st *store.State) error {
		for i, p := range st.Pending {
			if subtle.ConstantTimeCompare([]byte(p.SecretHash), []byte(h)) == 1 {
				found = true
				if p.Token != "" {
					token = p.Token
					st.Pending = append(st.Pending[:i], st.Pending[i+1:]...)
				}
				break
			}
		}
		return nil
	})
	switch {
	case !found:
		fail(w, http.StatusNotFound, "expired", "this sign-in expired or was refused; run projectvault login again")
	case token == "":
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "waiting"})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"state": "approved", "token": token})
	}
}

// ApproveDevice turns a pending sign-in into a device.
func (s *Server) ApproveDevice(code string) error {
	return s.Store.Update(func(st *store.State) error {
		for _, p := range st.Pending {
			if p.Code == code && p.Token == "" && time.Since(p.Created) < 15*time.Minute {
				tok := "pvt_" + store.RandomID(32)
				st.Devices = append(st.Devices, &store.Device{
					ID: strings.ToLower(store.RandomID(6)), Name: p.Name, TokenHash: store.HashToken(tok), Created: time.Now().UTC(),
				})
				p.Token = tok
				return nil
			}
		}
		return errors.New("no such code waiting")
	})
}

// ---- projects

type projectInfo struct {
	*vault.Status
	Checkouts []store.Checkout `json:"checkouts"`
}

// apiLarge lists the files at the head of a project from a size up, for a
// lean checkout.
func (s *Server) apiLarge(w http.ResponseWriter, r *http.Request, d *store.Device) {
	repo, err := s.V.Repo(r.PathValue("name"))
	if err != nil {
		failErr(w, err)
		return
	}
	min, _ := strconv.ParseInt(r.URL.Query().Get("min"), 10, 64)
	if min <= 0 {
		min = 20 << 20
	}
	out := struct {
		Paths []string `json:"paths"`
		Bytes int64    `json:"bytes"`
	}{Paths: []string{}}
	if head, _ := repo.Head(); head != "" {
		b, err := repo.Run(nil, "ls-tree", "-r", "-l", "-z", head)
		if err != nil {
			failErr(w, err)
			return
		}
		for _, ln := range strings.Split(string(b), "\x00") {
			meta, p, ok := strings.Cut(ln, "\t")
			f := strings.Fields(meta)
			if !ok || len(f) < 4 || f[1] != "blob" {
				continue
			}
			if n, _ := strconv.ParseInt(f[3], 10, 64); n >= min {
				out.Paths = append(out.Paths, p)
				out.Bytes += n
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// apiRemoveEmpty takes back a project with nothing in it (a failed import's).
func (s *Server) apiRemoveEmpty(w http.ResponseWriter, r *http.Request, d *store.Device) {
	if r.URL.Query().Get("empty") != "1" {
		fail(w, http.StatusBadRequest, "bad_request", "only empty projects can be removed, with ?empty=1")
		return
	}
	if err := s.V.RemoveEmpty(r.PathValue("name")); err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"removed": r.PathValue("name")})
}

func (s *Server) apiWhoami(w http.ResponseWriter, r *http.Request, d *store.Device) {
	writeJSON(w, http.StatusOK, map[string]string{"device": d.Name, "id": d.ID})
}

func (s *Server) openCheckouts(name string) []store.Checkout {
	var out []store.Checkout
	for _, c := range s.V.Checkouts(name) {
		if c.State == store.OpenState || c.State == store.Conflict {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) apiProjects(w http.ResponseWriter, r *http.Request, d *store.Device) {
	names, err := s.V.Names()
	if err != nil {
		failErr(w, err)
		return
	}
	out := []projectInfo{}
	for _, n := range names {
		st, err := s.V.ProjectStatus(n)
		if err != nil {
			continue
		}
		out = append(out, projectInfo{Status: st, Checkouts: s.openCheckouts(n)})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiProject(w http.ResponseWriter, r *http.Request, d *store.Device) {
	name := r.PathValue("name")
	st, err := s.V.ProjectStatus(name)
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, projectInfo{Status: st, Checkouts: s.openCheckouts(name)})
}

func (s *Server) apiCreate(w http.ResponseWriter, r *http.Request, d *store.Device) {
	var in struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err := s.V.Create(in.Name); err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": in.Name})
}

func (s *Server) apiCheckout(w http.ResponseWriter, r *http.Request, d *store.Device) {
	var in struct {
		Folder string `json:"folder"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	co, others, err := s.V.Checkout(r.PathValue("name"), d.ID, d.Name, in.Folder)
	if err != nil {
		failErr(w, err)
		return
	}
	if others == nil {
		others = []store.Checkout{}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"checkout": co, "others": others,
		"git_url": "/git/" + co.Project, "ref": vault.CheckoutRef(co.ID),
	})
}

type checkoutInfo struct {
	store.Checkout
	Ref         string           `json:"ref"`
	ServerAhead int              `json:"server_ahead"` // commits on main that the base lacks
	ServerEdits []string         `json:"server_edits"` // uncommitted edits on the server
	Others      []store.Checkout `json:"others"`
}

func (s *Server) checkoutInfo(id string) (*checkoutInfo, error) {
	var co *store.Checkout
	s.Store.View(func(st *store.State) {
		if c := st.FindCheckout(id); c != nil {
			cp := *c
			co = &cp
		}
	})
	if co == nil {
		return nil, vault.ErrNoCheck
	}
	info := &checkoutInfo{Checkout: *co, Ref: vault.CheckoutRef(id), Others: []store.Checkout{}}
	info.ServerAhead, _ = s.V.Since(co.Project, co.Base)
	if st, err := s.V.ProjectStatus(co.Project); err == nil {
		info.ServerEdits = st.Changed
	}
	if info.ServerEdits == nil {
		info.ServerEdits = []string{}
	}
	for _, c := range s.openCheckouts(co.Project) {
		if c.ID != id {
			info.Others = append(info.Others, c)
		}
	}
	return info, nil
}

func (s *Server) apiCheckoutGet(w http.ResponseWriter, r *http.Request, d *store.Device) {
	id := r.PathValue("id")
	info, err := s.checkoutInfo(id)
	if err != nil {
		failErr(w, err)
		return
	}
	s.V.Touch(id)
	writeJSON(w, http.StatusOK, info)
}

func (s *Server) apiReturn(w http.ResponseWriter, r *http.Request, d *store.Device) {
	res, err := s.V.Return(r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	status := http.StatusOK
	if res.State == store.Conflict {
		status = http.StatusConflict
	}
	writeJSON(w, status, res)
}

// apiLineUpAgain moves the start of a project's public history to its head
// (see publish.LineUpAgain).
func (s *Server) apiLineUpAgain(w http.ResponseWriter, r *http.Request, d *store.Device) {
	name := r.PathValue("name")
	repo, err := s.V.Repo(name)
	if err != nil {
		failErr(w, err)
		return
	}
	tok := ""
	s.Store.View(func(st *store.State) { tok = st.GitHubToken })
	release := s.V.Lock(name)
	kind, err := publish.LineUpAgain(repo, name, tok)
	release()
	if err != nil {
		var pe interface{ Refused() bool }
		if errors.As(err, &pe) && pe.Refused() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "refused"})
			return
		}
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"base": kind})
}

func (s *Server) apiPublish(w http.ResponseWriter, r *http.Request, d *store.Device) {
	if s.Publish == nil {
		fail(w, http.StatusNotImplemented, "unavailable", "publishing is not set up")
		return
	}
	var in struct {
		DryRun bool `json:"dry_run"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	res, err := s.publish(r.PathValue("name"), in.DryRun)
	if err != nil {
		var pe interface{ Refused() bool }
		if errors.As(err, &pe) && pe.Refused() {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "refused", "result": res})
			return
		}
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// publish runs a publish and notes when one pushed.
func (s *Server) publish(name string, dry bool) (any, error) {
	res, err := s.Publish(name, dry)
	if pr, ok := res.(*publish.Result); ok && err == nil && pr.Pushed {
		_ = s.Store.EditMeta(name, func(m *store.Meta) { m.PublishedAt = time.Now().UTC() })
	}
	return res, err
}

func (s *Server) apiEnd(w http.ResponseWriter, r *http.Request, d *store.Device) {
	branch, err := s.V.End(r.PathValue("id"))
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"state": "ended", "branch": branch})
}

func (s *Server) apiImport(w http.ResponseWriter, r *http.Request, d *store.Device) {
	var in struct {
		Branch string `json:"branch"`
	}
	if err := readJSON(r, &in); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	name := r.PathValue("name")
	if err := s.V.FinishImport(name, in.Branch); err != nil {
		failErr(w, err)
		return
	}
	st, err := s.V.ProjectStatus(name)
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// signInCode is 8 characters, 4-4, without ones that look alike (0/O, 1/I/L).
func signInCode() string {
	const letters = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}
