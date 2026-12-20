// Package client is projectvault: it checks projects out of a ProjectVault server
// into folders on this computer and hands the work back.
package client

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pingpongshow/projectvault/internal/publish"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitError   = 1
	ExitRefused = 2 // conflict, check failed, unresolved
)

// Error is a failed or refused command. Result, if set, goes in --json output.
type Error struct {
	Code   int
	Msg    string
	Result any
}

func (e *Error) Error() string { return e.Msg }

// ExitCode returns the exit code for err.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var e *Error
	if errors.As(err, &e) && e.Code != 0 {
		return e.Code
	}
	return ExitError
}

func refused(result any, format string, a ...any) error {
	return &Error{Code: ExitRefused, Msg: fmt.Sprintf(format, a...), Result: result}
}

// Client runs projectvault's commands.
type Client struct {
	ConfigDir string
	Config    Config
	Tokens    TokenStore
	HTTP      *http.Client
	Out       io.Writer // what people read; not written with JSON set
	JSON      bool
	Dir       string // working folder the command runs in

	PollEvery time.Duration // login polling
	PollFor   time.Duration
	Open      func(url string) error // opens a browser
	Now       func() time.Time

	beforeVerify func(dir string) // tests: runs before a returned folder is checked
}

// New makes a Client from the config on this computer.
func New() (*Client, error) {
	dir, err := ConfigDir()
	if err != nil {
		return nil, err
	}
	cfg, err := LoadConfig(dir)
	if err != nil {
		return nil, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return &Client{ConfigDir: dir, Config: cfg, Tokens: DefaultTokens(dir), Out: os.Stdout, Dir: wd}, nil
}

func (c *Client) say(format string, a ...any) {
	if c.JSON || c.Out == nil {
		return
	}
	fmt.Fprintf(c.Out, format+"\n", a...)
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) device() string {
	if c.Config.Device != "" {
		return c.Config.Device
	}
	return defaultDevice()
}

func (c *Client) folder() (string, error) {
	f := c.Config.Folder
	if f == "" {
		f = "~/ProjectVault"
	}
	f, err := expandHome(f)
	if err != nil {
		return "", err
	}
	return filepath.Abs(f)
}

// auth returns the server and its token.
func (c *Client) auth(server string) (string, string, error) {
	if server == "" {
		server = c.Config.Server
	}
	if server == "" {
		return "", "", errors.New("not signed in: run projectvault login <server-url>")
	}
	tok, err := c.Tokens.Get(server)
	if err != nil {
		return "", "", fmt.Errorf("can't read the token: %w", err)
	}
	if tok == "" {
		return "", "", fmt.Errorf("no token for %s: run projectvault login %s", server, server)
	}
	return server, tok, nil
}

func (c *Client) abs(p string) (string, error) {
	p, err := expandHome(p)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(c.Dir, p)
	}
	return filepath.Clean(p), nil
}

// ---- the checkout a folder belongs to

// Meta is .git/projectvault.json in a checkout.
type Meta struct {
	Server   string `json:"server"`
	Project  string `json:"project"`
	Checkout string `json:"checkout"`
	Ref      string `json:"ref"`
	Branch   string `json:"branch"`
	// Lean lists files left on the server by checkout --lean.
	Lean []string `json:"lean,omitempty"`
}

const metaFile = "projectvault.json"

type local struct {
	Meta
	top    string // the checkout's folder
	gitDir string
	token  string
	git    gitRun // with the token
}

func (c *Client) here() (*local, error) {
	g := gitRun{dir: c.Dir}
	out, err := g.line("rev-parse", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return nil, errors.New("this folder isn't a projectvault checkout; run projectvault checkout <name>")
	}
	parts := strings.Split(out, "\n")
	if len(parts) != 2 {
		return nil, fmt.Errorf("odd answer from git rev-parse: %q", out)
	}
	l := &local{top: parts[0], gitDir: parts[1]}
	b, err := os.ReadFile(filepath.Join(l.gitDir, metaFile))
	if err != nil {
		return nil, fmt.Errorf("%s is a git folder but not a projectvault checkout; run projectvault checkout <name>", tilde(l.top))
	}
	if err := json.Unmarshal(b, &l.Meta); err != nil || l.Server == "" || l.Checkout == "" || l.Project == "" {
		return nil, fmt.Errorf("%s is damaged", filepath.Join(l.gitDir, metaFile))
	}
	if l.Ref == "" {
		l.Ref = "refs/projectvault/checkouts/" + l.Checkout
	}
	if l.Branch == "" {
		l.Branch = "main"
	}
	_, tok, err := c.auth(l.Server)
	if err != nil {
		return nil, err
	}
	l.token = tok
	l.git = gitRun{dir: l.top, token: tok}
	return l, nil
}

func (c *Client) info(l *local) (*CheckoutInfo, error) {
	var info CheckoutInfo
	if err := c.do(l.Server, l.token, "GET", "/api/checkouts/"+url.PathEscape(l.Checkout), nil, &info); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, fmt.Errorf("the server doesn't know checkout %s any more", l.Checkout)
		}
		return nil, err
	}
	return &info, nil
}

// ---- login

// LoginResult is what login did.
type LoginResult struct {
	Server string `json:"server"`
	Device string `json:"device"`
	Code   string `json:"code"`
}

// Login signs this computer in to a server: the owner approves a code in the
// web UI, and the token is kept in the token store.
func (c *Client) Login(server, name string) (*LoginResult, error) {
	server, err := NormalizeServer(server)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = c.device()
	}
	var start struct {
		Code      string `json:"code"`
		Secret    string `json:"secret"`
		ApproveAt string `json:"approve_at"`
	}
	if err := c.do(server, "", "POST", "/api/device/start", map[string]string{"name": name}, &start); err != nil {
		return nil, err
	}
	at := start.ApproveAt
	if at == "" {
		at = "/settings#devices"
	}
	c.say("Approve code %s at %s%s", start.Code, server, at)
	if c.JSON && c.Out != nil {
		// Whoever reads the JSON needs the code before the wait ends.
		_ = json.NewEncoder(c.Out).Encode(map[string]string{"state": "waiting", "code": start.Code, "approve_at": server + at})
	}
	every, total := c.PollEvery, c.PollFor
	if every <= 0 {
		every = 2 * time.Second
	}
	if total <= 0 {
		total = 15 * time.Minute
	}
	deadline := time.Now().Add(total)
	var token string
	for token == "" {
		if time.Now().After(deadline) {
			return nil, errors.New("nobody approved the code in time; run projectvault login again")
		}
		time.Sleep(every)
		status, body, err := c.raw(server, "", "POST", "/api/device/poll", map[string]string{"secret": start.Secret})
		if err != nil {
			continue // the network hiccupped; keep trying until the deadline
		}
		switch status {
		case http.StatusAccepted:
		case http.StatusOK:
			var a struct {
				State string `json:"state"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal(body, &a); err != nil || a.Token == "" {
				return nil, errors.New("odd answer from the server while signing in")
			}
			token = a.Token
		case http.StatusNotFound:
			return nil, errors.New("the code expired or was refused; run projectvault login again")
		default:
			return nil, errorFrom(status, body)
		}
	}
	if err := c.Tokens.Set(server, token); err != nil {
		return nil, fmt.Errorf("signed in, but couldn't keep the token: %w", err)
	}
	c.Config.Server = server
	c.Config.Device = name
	if err := SaveConfig(c.ConfigDir, c.Config); err != nil {
		return nil, err
	}
	var who struct {
		Device string `json:"device"`
	}
	if err := c.do(server, token, "GET", "/api/whoami", nil, &who); err != nil {
		return nil, fmt.Errorf("signed in, but the token doesn't work: %w", err)
	}
	c.say("Signed in to %s as %s.", server, who.Device)
	if strings.HasPrefix(server, "http://") && !isLocal(server) {
		c.say("Note: http:// isn't encrypted. Use it only on your own network.")
	}
	return &LoginResult{Server: server, Device: who.Device, Code: start.Code}, nil
}

func isLocal(server string) bool {
	u, err := url.Parse(server)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// ---- list

// List returns the server's projects.
func (c *Client) List() ([]Project, error) {
	server, tok, err := c.auth("")
	if err != nil {
		return nil, err
	}
	var ps []Project
	if err := c.do(server, tok, "GET", "/api/projects", nil, &ps); err != nil {
		return nil, err
	}
	if ps == nil {
		ps = []Project{}
	}
	if len(ps) == 0 {
		c.say("No projects on %s yet.", server)
		return ps, nil
	}
	if !c.JSON && c.Out != nil {
		w := tabwriter.NewWriter(c.Out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PROJECT\tLAST CHANGE\tOUT ON\tSERVER EDITS")
		for _, p := range ps {
			last := "never"
			if p.LastTime > 0 {
				last = c.ago(time.Unix(p.LastTime, 0))
			}
			var outs []string
			for _, co := range p.Checkouts {
				s := co.Device
				if co.State != "open" {
					s += " (" + co.State + ")"
				}
				outs = append(outs, s)
			}
			out := "-"
			if len(outs) > 0 {
				out = strings.Join(outs, ", ")
			}
			edits := "-"
			if len(p.Changed) > 0 {
				edits = fmt.Sprint(len(p.Changed))
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Name, last, out, edits)
		}
		w.Flush()
	}
	return ps, nil
}

// ago says when t was, briefly.
func (c *Client) ago(t time.Time) string {
	now := c.now()
	t = t.Local()
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case sameDay(now, t):
		return "today " + t.Format("15:04")
	case d < 6*24*time.Hour:
		return t.Format("Mon 15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2")
	}
	return t.Format("Jan 2 2006")
}

// since says since when, briefly: "since 14:05", "since Tue", "since Mar 3".
func (c *Client) since(t time.Time) string {
	now := c.now()
	t = t.Local()
	switch {
	case sameDay(now, t):
		return "since " + t.Format("15:04")
	case now.Sub(t) < 6*24*time.Hour:
		return "since " + t.Format("Mon")
	case t.Year() == now.Year():
		return "since " + t.Format("Jan 2")
	}
	return "since " + t.Format("Jan 2 2006")
}

func sameDay(a, b time.Time) bool {
	a, b = a.Local(), b.Local()
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

func (c *Client) others(cs []Checkout) string {
	var parts []string
	for _, o := range cs {
		s := o.Device
		if o.State != "" && o.State != "open" {
			s += ", " + o.State
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", s, c.since(o.Started)))
	}
	return strings.Join(parts, "; ")
}

// ---- checkout

// CheckoutResult is what checkout did.
type CheckoutResult struct {
	Project  string     `json:"project"`
	Checkout string     `json:"checkout"`
	Dir      string     `json:"dir"`
	Ref      string     `json:"ref"`
	Others   []Checkout `json:"others"`
	Lean     []string   `json:"lean,omitempty"` // files left on the server
}

// Checkout takes a copy of a project into dir (default: the checkout folder).
func (c *Client) Checkout(name, dir string) (*CheckoutResult, error) {
	return c.CheckoutWith(name, dir, CheckoutOptions{})
}

// CheckoutOptions change how a checkout is made.
type CheckoutOptions struct {
	// Lean leaves files over LeanSize on the server: they aren't downloaded
	// or written to the folder, and returns and syncs leave them alone.
	Lean bool
}

// LeanSize is the size from which checkout --lean leaves a file out.
var LeanSize int64 = 20 << 20

// sparseEscape makes a path a literal sparse-checkout (gitignore) pattern.
func sparseEscape(p string) string {
	var b strings.Builder
	for _, r := range p {
		if strings.ContainsRune(`\*?[!#`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	s := b.String()
	if strings.HasSuffix(s, " ") {
		s = strings.TrimSuffix(s, " ") + "\\ "
	}
	return s
}

// CheckoutWith checks a project out with options.
func (c *Client) CheckoutWith(name, dir string, o CheckoutOptions) (*CheckoutResult, error) {
	server, tok, err := c.auth("")
	if err != nil {
		return nil, err
	}
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return nil, fmt.Errorf("%q isn't a project name", name)
	}
	if dir == "" {
		f, err := c.folder()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(f, name)
	} else if dir, err = c.abs(dir); err != nil {
		return nil, err
	}
	existed := false
	if fi, err := os.Stat(dir); err == nil {
		if !fi.IsDir() {
			return nil, fmt.Errorf("%s exists and isn't a folder", tilde(dir))
		}
		ents, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		// An empty folder (Finder's .DS_Store aside) is filled in place, so a
		// folder emptied by return --empty, or one a session works in, can
		// take the project again.
		for _, e := range ents {
			if e.Name() != ".DS_Store" {
				return nil, fmt.Errorf("%s exists and isn't empty; pick another folder: projectvault checkout %s <folder>", tilde(dir), name)
			}
		}
		existed = true
	}
	var p Project
	if err := c.do(server, tok, "GET", "/api/projects/"+url.PathEscape(name), nil, &p); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
			return nil, fmt.Errorf("there's no project %q on %s; projectvault list shows them", name, server)
		}
		return nil, err
	}
	var st checkoutStart
	if err := c.do(server, tok, "POST", "/api/projects/"+url.PathEscape(name)+"/checkouts", map[string]string{"folder": dir}, &st); err != nil {
		return nil, err
	}
	co := st.Checkout
	if st.Ref == "" {
		st.Ref = "refs/projectvault/checkouts/" + co.ID
	}
	gitURL := server + "/git/" + url.PathEscape(name)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if existed {
		// git clone wants a truly empty folder.
		_ = os.Remove(filepath.Join(dir, ".DS_Store"))
	}
	var lean []string
	var leanBytes int64
	if o.Lean {
		var lg struct {
			Paths []string `json:"paths"`
			Bytes int64    `json:"bytes"`
		}
		if err := c.do(server, tok, "GET", fmt.Sprintf("/api/projects/%s/large?min=%d", url.PathEscape(name), LeanSize), nil, &lg); err != nil {
			_ = c.do(server, tok, "POST", "/api/checkouts/"+url.PathEscape(co.ID)+"/end", nil, nil)
			return nil, fmt.Errorf("the server couldn't list the large files (is it up to date?): %w", err)
		}
		lean, leanBytes = lg.Paths, lg.Bytes
	}
	g := gitRun{dir: filepath.Dir(dir), token: tok}
	cloneArgs := []string{"clone", "-q", "--origin", "origin"}
	if o.Lean {
		cloneArgs = append(cloneArgs, fmt.Sprintf("--filter=blob:limit=%d", LeanSize), "--no-checkout")
	}
	_, err = g.run(append(cloneArgs, gitURL, dir)...)
	if err == nil && o.Lean {
		lg := gitRun{dir: dir, token: tok}
		gd, gerr := lg.line("rev-parse", "--absolute-git-dir")
		err = gerr
		if err == nil {
			var pat strings.Builder
			pat.WriteString("/*\n")
			for _, p := range lean {
				pat.WriteString("!/" + sparseEscape(p) + "\n")
			}
			_ = os.MkdirAll(filepath.Join(gd, "info"), 0o755)
			err = os.WriteFile(filepath.Join(gd, "info", "sparse-checkout"), []byte(pat.String()), 0o644)
		}
		if err == nil {
			_, err = lg.run("config", "core.sparseCheckout", "true")
		}
		if h, _ := lg.line("rev-parse", "-q", "--verify", "HEAD"); err == nil && h != "" {
			_, err = lg.run("checkout", "-q", "HEAD")
		}
	}
	if err != nil {
		if !existed {
			_ = os.RemoveAll(dir)
		}
		if endErr := c.do(server, tok, "POST", "/api/checkouts/"+url.PathEscape(co.ID)+"/end", nil, nil); endErr != nil {
			return nil, fmt.Errorf("copying failed, and checkout %s is still open on the server (end it on the project's Checkouts page): %w", co.ID, err)
		}
		return nil, fmt.Errorf("copying failed; the checkout was ended: %w", err)
	}
	branch := p.Branch
	if branch == "" {
		branch = "main"
	}
	lg := gitRun{dir: dir, token: tok}
	if h, _ := lg.head(); h == "" {
		// An empty project: start on the server's branch.
		_, _ = lg.run("symbolic-ref", "HEAD", "refs/heads/"+branch)
	}
	gitDir, err := lg.line("rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	meta := Meta{Server: server, Project: name, Checkout: co.ID, Ref: st.Ref, Branch: branch, Lean: lean}
	b, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(gitDir, metaFile), append(b, '\n'), 0o644); err != nil {
		return nil, err
	}
	c.say("Checked out %s to %s.", name, tilde(dir))
	if len(lean) > 0 {
		c.say("Left on the server (lean): %d file(s) over %d MB, %d MB in all. They aren't in the folder; returns and syncs leave them as they are.", len(lean), LeanSize>>20, leanBytes>>20)
	} else if o.Lean {
		c.say("Nothing over %d MB to leave out: this is a full copy.", LeanSize>>20)
	}
	if len(st.Others) > 0 {
		c.say("Also out on: %s.", c.others(st.Others))
	}
	if st.Others == nil {
		st.Others = []Checkout{}
	}
	return &CheckoutResult{Project: name, Checkout: co.ID, Dir: dir, Ref: st.Ref, Others: st.Others, Lean: lean}, nil
}

// ---- status

// StatusResult is the state of a checkout here and on the server.
type StatusResult struct {
	Project       string     `json:"project"`
	Checkout      string     `json:"checkout"`
	Server        string     `json:"server"`
	Dir           string     `json:"dir"`
	State         string     `json:"state"`           // open, conflict, returned, ended
	Uncommitted   []string   `json:"uncommitted"`     // local files not committed
	NotHandedBack int        `json:"not_handed_back"` // local commits the server doesn't have
	ServerAhead   int        `json:"server_ahead"`    // server commits this folder doesn't have
	ServerEdits   []string   `json:"server_edits"`    // uncommitted edits on the server
	Others        []Checkout `json:"others"`
	Conflicts     []string   `json:"conflicts"` // from the last return
	Unmerged      []string   `json:"unmerged"`  // local paths still in conflict
	Markers       []string   `json:"markers"`   // files with conflict markers left
	Merging       bool       `json:"merging"`   // a merge is under way
	Next          string     `json:"next"`
}

// Status reports on the checkout this folder is in.
func (c *Client) Status() (*StatusResult, error) {
	l, err := c.here()
	if err != nil {
		return nil, err
	}
	info, err := c.info(l)
	if err != nil {
		return nil, err
	}
	pc, err := l.git.status()
	if err != nil {
		return nil, err
	}
	r := &StatusResult{
		Project: l.Project, Checkout: l.Checkout, Server: l.Server, Dir: l.top, State: info.State,
		Uncommitted: nonNil(pc.changed), ServerEdits: nonNil(info.ServerEdits), Others: info.Others,
		Conflicts: nonNil(info.Conflicts), Unmerged: nonNil(pc.unmerged), Merging: l.git.merging(),
	}
	if r.Others == nil {
		r.Others = []Checkout{}
	}
	r.Markers = nonNil(c.markers(l, pc, info.Conflicts))
	head, _ := l.git.head()
	// Ask the server what its main is now, so the counts fit this folder.
	r.ServerAhead = info.ServerAhead
	if _, err := l.git.run("fetch", "-q", "origin", l.Branch); err == nil {
		if head == "" {
			r.ServerAhead = l.git.count("FETCH_HEAD")
		} else {
			r.ServerAhead = l.git.count(head + "..FETCH_HEAD")
		}
	}
	if head != "" {
		r.NotHandedBack = l.git.count(notHanded(l, head)...)
	}

	r.Next = "projectvault return when you're done"
	switch {
	case len(r.Unmerged) > 0 || len(r.Markers) > 0:
		files := append(append([]string{}, r.Unmerged...), r.Markers...)
		r.Next = "fix the conflicts in " + strings.Join(uniq(files), ", ") + ", then projectvault return"
	case r.Merging:
		r.Next = "projectvault return to finish the merge"
	case info.State == "conflict":
		r.Next = "projectvault sync, fix, projectvault return"
	case info.State == "returned" || info.State == "ended":
		r.Next = "this checkout is closed; projectvault checkout " + l.Project + " for a new one"
	case r.ServerAhead > 0:
		r.Next = "projectvault sync to take in the server's changes, or projectvault return"
	}

	if !c.JSON {
		c.say("%s, checkout %s (%s) in %s", l.Project, l.Checkout, info.State, tilde(l.top))
		if len(r.Uncommitted) > 0 {
			c.say("Changed here, not committed: %s", list(r.Uncommitted))
		}
		if r.NotHandedBack > 0 {
			c.say("Commits here not handed back yet: %d", r.NotHandedBack)
		}
		if r.ServerAhead > 0 {
			c.say("Server has %d commit(s) this folder doesn't.", r.ServerAhead)
		}
		if len(r.ServerEdits) > 0 {
			c.say("Edited on the server, not saved yet: %s", list(r.ServerEdits))
		}
		if len(r.Others) > 0 {
			c.say("Also out on: %s.", c.others(r.Others))
		}
		if len(r.Conflicts) > 0 {
			c.say("Last return clashed in: %s", strings.Join(r.Conflicts, ", "))
		}
		if len(r.Unmerged) > 0 {
			c.say("Still in conflict: %s", strings.Join(r.Unmerged, ", "))
		}
		if len(r.Markers) > 0 {
			c.say("Conflict markers left in: %s", strings.Join(r.Markers, ", "))
		}
		if len(r.Uncommitted) == 0 && r.NotHandedBack == 0 && r.ServerAhead == 0 && len(r.ServerEdits) == 0 &&
			len(r.Conflicts) == 0 && len(r.Unmerged) == 0 {
			c.say("Nothing new here or on the server.")
		}
		c.say("Next: %s.", r.Next)
	}
	return r, nil
}

// notHanded are rev-list args for local commits the server doesn't have.
func notHanded(l *local, head string) []string {
	args := []string{head, "--not", "--remotes"}
	if h, _ := l.git.resolve("refs/projectvault/local/handed"); h != "" {
		args = append(args, h)
	}
	return args
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func uniq(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func list(s []string) string {
	if len(s) > 8 {
		return strings.Join(s[:8], ", ") + fmt.Sprintf(" and %d more", len(s)-8)
	}
	return strings.Join(s, ", ")
}

// markers lists files that still hold conflict markers: those in conflict
// now, those the server said clashed, and during a merge all changed files.
func (c *Client) markers(l *local, pc porcelain, serverConflicts []string) []string {
	cand := append(append([]string{}, pc.unmerged...), serverConflicts...)
	if l.git.merging() {
		cand = append(cand, pc.changed...)
	}
	var out []string
	for _, p := range uniq(cand) {
		if hasMarkers(filepath.Join(l.top, filepath.FromSlash(p))) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// hasMarkers reports whether a file has both a <<<<<<< and a >>>>>>> line.
func hasMarkers(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	open, close := false, false
	for sc.Scan() {
		t := sc.Text()
		if t == "<<<<<<<" || strings.HasPrefix(t, "<<<<<<< ") {
			open = true
		} else if open && (t == ">>>>>>>" || strings.HasPrefix(t, ">>>>>>> ")) {
			close = true
			break
		}
	}
	return open && close
}

// ---- sync

// SyncResult is what sync did.
type SyncResult struct {
	Project    string   `json:"project"`
	Result     string   `json:"result"` // up-to-date, nothing-on-server, merged, conflict
	Took       int      `json:"took"`   // server commits taken in
	SavedLocal bool     `json:"saved_local"`
	Conflicts  []string `json:"conflicts"`
}

// Sync takes the server's main into this folder.
func (c *Client) Sync() (*SyncResult, error) {
	l, err := c.here()
	if err != nil {
		return nil, err
	}
	r := &SyncResult{Project: l.Project, Conflicts: []string{}}
	pc, err := l.git.status()
	if err != nil {
		return nil, err
	}
	if len(pc.unmerged) > 0 || l.git.merging() {
		r.Result = "conflict"
		r.Conflicts = nonNil(pc.unmerged)
		msg := "A merge is still unfinished"
		if len(pc.unmerged) > 0 {
			msg += " (conflicts in " + strings.Join(pc.unmerged, ", ") + ")"
		}
		return nil, refused(r, "%s. Fix it, then projectvault return (or git merge --abort to start over).", msg)
	}
	if len(pc.changed) > 0 {
		if err := c.commitAll(l, fmt.Sprintf("Work from %s (before sync)", c.device())); err != nil {
			return nil, err
		}
		r.SavedLocal = true
		c.say("Committed your changes first.")
	}
	if _, err := l.git.run("fetch", "-q", "origin", l.Branch); err != nil {
		var p Project
		if e := c.do(l.Server, l.token, "GET", "/api/projects/"+url.PathEscape(l.Project), nil, &p); e == nil && p.Head == "" {
			r.Result = "nothing-on-server"
			c.say("The server has no commits yet; nothing to take in.")
			return r, nil
		}
		return nil, err
	}
	head, _ := l.git.head()
	if head == "" {
		r.Took = l.git.count("FETCH_HEAD")
	} else {
		r.Took = l.git.count(head + "..FETCH_HEAD")
	}
	if r.Took == 0 {
		r.Result = "up-to-date"
		c.say("Up to date with the server.")
		return r, nil
	}
	msg := fmt.Sprintf("Take in the server's %s", l.Branch)
	if _, err := l.git.run("merge", "-q", "--no-edit", "-m", msg, "FETCH_HEAD"); err != nil {
		pc, serr := l.git.status()
		if serr != nil || len(pc.unmerged) == 0 {
			return nil, err
		}
		r.Result = "conflict"
		r.Conflicts = pc.unmerged
		c.say("Conflicts in: %s", strings.Join(pc.unmerged, ", "))
		return nil, refused(r, "Fix those files (look for <<<<<<< and >>>>>>>), then projectvault return.")
	}
	r.Result = "merged"
	c.say("Took in %d commit(s) from the server.", r.Took)
	return r, nil
}

func (c *Client) commitAll(l *local, msg string) error {
	if _, err := l.git.run("add", "-A"); err != nil {
		return err
	}
	if _, err := l.git.run("commit", "-q", "-m", msg); err != nil {
		return err
	}
	return nil
}

// ---- return

// ReturnResult is what return did.
type ReturnResult struct {
	Project   string   `json:"project"`
	Checkout  string   `json:"checkout"`
	State     string   `json:"state"` // returned or conflict
	Head      string   `json:"head"`  // local commit handed back
	Main      string   `json:"main"`  // server main after the return
	Merged    bool     `json:"merged"`
	Committed bool     `json:"committed"`
	Conflicts []string `json:"conflicts"`
	Private   []string `json:"private"`        // ignored files handed back as private files
	Removed   bool     `json:"removed"`        // local folder deleted
	Emptied   bool     `json:"emptied"`        // its contents deleted, the folder kept (--empty)
	Kept      string   `json:"kept,omitempty"` // why the folder (or its contents) was kept
	Dir       string   `json:"dir"`
}

// ReturnOptions say what happens to the local folder after a return.
type ReturnOptions struct {
	Keep  bool // leave the folder as it is
	Empty bool // delete everything inside it, but keep the folder itself
}

// Return hands this folder's work back to the server. Unless keep is set, a
// successful return deletes the folder once it's sure the server has it all.
func (c *Client) Return(message string, keep bool) (*ReturnResult, error) {
	return c.ReturnWith(message, ReturnOptions{Keep: keep})
}

// ReturnWith is Return with the choice of keeping, emptying or removing the
// folder. With Empty, the folder stays (a session working in it keeps a valid
// folder) and only what's inside goes, once the server has it all.
func (c *Client) ReturnWith(message string, o ReturnOptions) (*ReturnResult, error) {
	if o.Keep && o.Empty {
		return nil, errors.New("--keep and --empty don't go together: --keep leaves the files, --empty deletes them and keeps the folder")
	}
	keep := o.Keep
	l, err := c.here()
	if err != nil {
		return nil, err
	}
	if o.Empty {
		// Refuse up front, before anything is handed back, where the folder
		// couldn't be emptied safely.
		if why := c.notDeletable(l); why != "" {
			return nil, refused(&ReturnResult{Project: l.Project, Checkout: l.Checkout, Dir: l.top, State: "open", Conflicts: []string{}, Kept: why},
				"Not returned: %s can't be emptied: %s.", tilde(l.top), why)
		}
		if n := l.nestedRepos(true); len(n) > 0 {
			return nil, refused(&ReturnResult{Project: l.Project, Checkout: l.Checkout, Dir: l.top, State: "open", Conflicts: []string{}, Kept: "nested git repositories"},
				"Not returned: %s holds git repositories of its own (%s); the server would get only a pointer to them, not their files. Move them out, or add their files to this project, then return.", tilde(l.top), strings.Join(n, ", "))
		}
	}
	info, err := c.info(l)
	if err != nil {
		return nil, err
	}
	if info.State == "returned" || info.State == "ended" {
		return nil, fmt.Errorf("checkout %s is %s already; projectvault checkout %s for a new one", l.Checkout, info.State, l.Project)
	}
	r := &ReturnResult{Project: l.Project, Checkout: l.Checkout, Dir: l.top, Conflicts: []string{}, Private: []string{}}
	pc, err := l.git.status()
	if err != nil {
		return nil, err
	}
	// Edited-here-deleted-there conflicts have no markers: git add or git rm
	// says which side wins.
	var choose []string
	for _, p := range pc.unmerged {
		if k := pc.kind[p]; k != "UU" && k != "AA" {
			choose = append(choose, p)
		}
	}
	if len(choose) > 0 {
		r.State = "unresolved"
		r.Conflicts = choose
		return nil, refused(r, "Deleted on one side and changed on the other: %s. Keep a file with git add <file> or drop it with git rm <file>, then projectvault return.", strings.Join(choose, ", "))
	}
	if m := c.markers(l, pc, info.Conflicts); len(m) > 0 {
		r.State = "unresolved"
		r.Conflicts = m
		return nil, refused(r, "Conflict markers (<<<<<<< >>>>>>>) are still in: %s. Fix them, then projectvault return.", strings.Join(m, ", "))
	}

	// The folder goes (or is emptied) after the return: files git ignores
	// would go with it. Build output may; anything else is handed back as a
	// private file, the way import keeps them, or the return is refused.
	var private []string
	if !keep {
		var stop []string
		private, stop = l.ignoredLeft()
		if len(stop) > 0 {
			r.State = "open"
			r.Kept = "ignored files that can't be handed back"
			return nil, refused(r, "Not returned: these files are ignored by git and wouldn't reach the server, so they'd be lost with the folder: %s. Move them out of the folder, or use projectvault return --keep.", strings.Join(stop, ", "))
		}
	}
	if _, err := l.git.run("add", "-A"); err != nil {
		return nil, err
	}
	if len(private) > 0 {
		if err := l.neverPublic(private); err != nil {
			return nil, fmt.Errorf("couldn't mark the ignored files never public: %w", err)
		}
		if _, err := l.git.run(append([]string{"add", "-f", "--", publish.RulesFile}, private...)...); err != nil {
			return nil, err
		}
		r.Private = private
		c.say("Handing back %d ignored file(s) as private files (never public): %s", len(private), strings.Join(private, ", "))
	}
	_, derr := l.git.run("diff", "--cached", "--quiet")
	staged := gitCode(derr) == 1
	if derr != nil && !staged {
		head, _ := l.git.head()
		if head != "" {
			return nil, derr
		}
		staged = len(pc.changed) > 0 // a fresh, empty project
	}
	if staged || l.git.merging() {
		if strings.TrimSpace(message) == "" {
			message = "Work from " + c.device()
		}
		if _, err := l.git.run("commit", "-q", "-m", message); err != nil {
			return nil, err
		}
		r.Committed = true
	}
	head, err := l.git.head()
	if err != nil {
		return nil, err
	}
	if head == "" {
		return nil, errors.New("nothing to hand back: this checkout has no files yet")
	}
	r.Head = head
	if _, err := l.git.run("push", "-q", "origin", "HEAD:"+l.Ref); err != nil {
		return nil, fmt.Errorf("couldn't hand the work to the server: %w", err)
	}
	_, _ = l.git.run("update-ref", "refs/projectvault/local/handed", head)

	status, body, err := c.raw(l.Server, l.token, "POST", "/api/checkouts/"+url.PathEscape(l.Checkout)+"/return", nil)
	if err != nil {
		return nil, fmt.Errorf("the work is on the server (checkout %s), but taking it in failed: %w; run projectvault return again", l.Checkout, err)
	}
	var a returnAnswer
	switch status {
	case http.StatusOK, http.StatusConflict:
		if err := json.Unmarshal(body, &a); err != nil {
			return nil, fmt.Errorf("odd answer from the server: %w", err)
		}
	default:
		return nil, fmt.Errorf("the work is on the server (checkout %s), but taking it in failed: %w", l.Checkout, errorFrom(status, body))
	}
	r.State, r.Main, r.Merged = a.State, a.Head, a.Merged
	if status == http.StatusConflict || a.State == "conflict" {
		r.State = "conflict"
		r.Conflicts = nonNil(a.Conflicts)
		c.say("Conflicts with the server's copy in: %s", strings.Join(r.Conflicts, ", "))
		return nil, refused(r, "Your work is safe on the server (checkout %s). Next: projectvault sync, fix, projectvault return", l.Checkout)
	}
	how := "now"
	if a.Merged {
		how = "merged with the server's changes; now"
	}
	c.say("Handed back %s (%s at %s).", l.Project, how, short(a.Head))

	if keep {
		r.Kept = "--keep"
		c.say("Kept %s. It's still checkout %s's folder, but that checkout is closed; projectvault checkout %s to start a new one.", tilde(l.top), l.Checkout, l.Project)
		return r, nil
	}
	if c.beforeVerify != nil {
		c.beforeVerify(l.top)
	}
	if why := c.safeToRemove(l, head); why != "" {
		r.Kept = why
		c.say("Kept %s: %s.", tilde(l.top), why)
		return r, nil
	}
	if o.Empty {
		if err := emptyFolder(l.top); err != nil {
			r.Kept = err.Error()
			c.say("Couldn't empty %s: %v", tilde(l.top), err)
			return r, nil
		}
		r.Emptied = true
		c.say("Emptied %s (the folder is kept). projectvault checkout %s there to start again.", tilde(l.top), l.Project)
		if inside(c.Dir, l.top) && filepath.Clean(c.Dir) != filepath.Clean(l.top) {
			c.say("Your shell was in a folder inside it: cd %s", tilde(l.top))
		}
		return r, nil
	}
	if err := os.RemoveAll(l.top); err != nil {
		r.Kept = err.Error()
		c.say("Couldn't remove %s: %v", tilde(l.top), err)
		return r, nil
	}
	r.Removed = true
	c.say("Removed %s.", tilde(l.top))
	if inside(c.Dir, l.top) {
		c.say("Your shell was in that folder: cd ..")
	}
	return r, nil
}

// safeToRemove checks a returned folder before it's deleted: the server's main
// must contain HEAD and nothing may be left uncommitted. It says why not, or "".
func (c *Client) safeToRemove(l *local, head string) string {
	if now, _ := l.git.head(); now != head {
		return "there are new commits since the return"
	}
	if _, err := l.git.run("fetch", "-q", "origin", l.Branch); err != nil {
		return "couldn't check the server's copy"
	}
	main, err := l.git.resolve("FETCH_HEAD")
	if err != nil || main == "" {
		return "couldn't check the server's copy"
	}
	if ok, err := l.git.isAncestor(head, main); err != nil || !ok {
		return "the server's " + l.Branch + " doesn't contain this folder's last commit"
	}
	out, err := l.git.run("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return "couldn't check for leftover files"
	}
	if len(strings.TrimSpace(string(out))) > 0 {
		return "it has files that weren't handed back"
	}
	if n := l.nestedRepos(false); len(n) > 0 {
		return "it holds git repositories of its own whose files the server doesn't have: " + strings.Join(n, ", ")
	}
	return c.notDeletable(l)
}

// notDeletable is the last guard against deleting the wrong thing: it says
// why l's folder isn't one projectvault would delete or empty, or "".
func (c *Client) notDeletable(l *local) string {
	home, _ := os.UserHomeDir()
	f, _ := c.folder()
	top := filepath.Clean(l.top)
	if top == "/" || top == filepath.Clean(home) || top == f || filepath.Dir(top) == top {
		return "it's not a folder projectvault would delete"
	}
	if _, err := os.Stat(filepath.Join(l.gitDir, metaFile)); err != nil || filepath.Dir(l.gitDir) != top {
		return "it's not a plain checkout folder"
	}
	return ""
}

// nestedRepos lists folders in the checkout that are git repositories of
// their own: recorded as pointers (gitlinks) with files in them, and, with
// untracked set, ones not yet added that git add -A would turn into pointers.
// The server never gets their files, so deleting them would lose them.
func (l *local) nestedRepos(untracked bool) []string {
	var out []string
	if b, err := l.git.run("ls-files", "-s", "-z"); err == nil {
		for _, e := range strings.Split(string(b), "\x00") {
			if !strings.HasPrefix(e, "160000 ") {
				continue
			}
			_, p, ok := strings.Cut(e, "\t")
			if !ok {
				continue
			}
			if ents, err := os.ReadDir(filepath.Join(l.top, p)); err == nil && len(ents) > 0 {
				out = append(out, p)
			}
		}
	}
	if untracked {
		if b, err := l.git.run("ls-files", "--others", "--exclude-standard", "--directory", "-z"); err == nil {
			for _, p := range strings.Split(string(b), "\x00") {
				if p == "" || !strings.HasSuffix(p, "/") {
					continue
				}
				// A wholly untracked folder is listed once: look inside it.
				_ = filepath.WalkDir(filepath.Join(l.top, p), func(path string, d fs.DirEntry, err error) error {
					if err != nil || !d.IsDir() {
						return nil
					}
					if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
						if rel, err := filepath.Rel(l.top, path); err == nil {
							out = append(out, filepath.ToSlash(rel))
						}
						return filepath.SkipDir
					}
					return nil
				})
			}
		}
	}
	return out
}

// ignoredLeft sorts the files git ignores and doesn't track: private lists
// the ones to hand back as private files; stop lists the ones that can't be
// (a git repository of its own, or larger than MaxPrivate). Build output
// (node_modules, *.log, .DS_Store, …) is in neither: it goes with the folder.
func (l *local) ignoredLeft() (private, stop []string) {
	b, err := l.git.run("ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil, []string{"(git couldn't list the ignored files)"}
	}
	for _, p := range strings.Split(string(b), "\x00") {
		if p == "" || isBuild(p) {
			continue
		}
		path := strings.TrimSuffix(p, "/")
		full := filepath.Join(l.top, filepath.FromSlash(path))
		switch {
		case strings.HasSuffix(p, "/") && len(nestedGit(l.top, path)) > 0:
			stop = append(stop, path+" (holds a git repository of its own)")
		case sizeOf(full) > MaxPrivate:
			stop = append(stop, fmt.Sprintf("%s (%d MB)", path, sizeOf(full)>>20))
		default:
			private = append(private, path)
		}
	}
	return private, stop
}

// neverPublic adds never-public rules for paths the project's rules don't
// already keep private.
func (l *local) neverPublic(paths []string) error {
	rf := filepath.Join(l.top, publish.RulesFile)
	text, err := os.ReadFile(rf)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	rules, err := publish.ParseRules(text)
	if err != nil {
		return err
	}
	m := publish.NewMatcher(rules.Public.Never)
	var add []string
	for _, p := range paths {
		q := p
		if fi, err := os.Stat(filepath.Join(l.top, filepath.FromSlash(p))); err == nil && fi.IsDir() {
			q += "/"
		}
		if !m.Private(q) && !m.Private(p) {
			add = append(add, "/"+q)
		}
	}
	if len(add) == 0 {
		return nil
	}
	out, err := addNever(string(text), add)
	if err != nil {
		return err
	}
	return os.WriteFile(rf, []byte(out), 0o644)
}

// addNever adds patterns to the never = [...] list of a rules file's text,
// keeping the rest of it as it was.
func addNever(text string, add []string) (string, error) {
	var lines strings.Builder
	for _, a := range add {
		fmt.Fprintf(&lines, "  %q,\n", a)
	}
	loc := regexp.MustCompile(`(?m)^[ \t]*never[ \t]*=[ \t]*\[`).FindStringIndex(text)
	if loc == nil {
		if text == "" {
			text = "# ProjectVault: public rules. This file is never public.\n"
		}
		if !regexp.MustCompile(`(?m)^\[public\][ \t]*$`).MatchString(text) {
			if !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			return text + "[public]\nnever = [\n" + lines.String() + "]\n", nil
		}
		i := regexp.MustCompile(`(?m)^\[public\][ \t]*$`).FindStringIndex(text)[1]
		return text[:i] + "\nnever = [\n" + lines.String() + "]" + text[i:], nil
	}
	// Find the closing bracket, skipping quoted strings and comments, and
	// the last thing in the list before it.
	i, depth, last := loc[1], 1, loc[1]-1
	for ; i < len(text) && depth > 0; i++ {
		switch c := text[i]; c {
		case '"', '\'':
			for i++; i < len(text) && text[i] != c; i++ {
				if c == '"' && text[i] == '\\' {
					i++
				}
			}
			last = i
		case '#':
			for i+1 < len(text) && text[i+1] != '\n' {
				i++
			}
		case '[':
			depth++
			last = i
		case ']':
			depth--
			if depth > 0 {
				last = i
			}
		case ' ', '\t', '\n', '\r':
		default:
			last = i
		}
	}
	if depth != 0 {
		return "", errors.New("the never list in " + publish.RulesFile + " isn't closed")
	}
	end := i - 1 // the closing ]
	comma := ""
	if text[last] != '[' && text[last] != ',' {
		comma = ","
	}
	middle := strings.TrimRight(text[last+1:end], " \t")
	if !strings.HasSuffix(middle, "\n") {
		middle += "\n"
	}
	out := text[:last+1] + comma + middle + lines.String() + text[end:]
	if _, err := publish.ParseRules([]byte(out)); err != nil {
		return "", fmt.Errorf("adding the rules would break %s: %w", publish.RulesFile, err)
	}
	return out, nil
}

// emptyFolder deletes everything inside dir, hidden files included, and
// keeps dir itself. .git goes last, so a failure part way leaves the history.
func emptyFolder(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var gitEnt bool
	for _, e := range ents {
		if e.Name() == ".git" {
			gitEnt = true
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	if gitEnt {
		if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
			return err
		}
	}
	return nil
}

func inside(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// ---- publish

// PublishOutcome is what publish did, as --json shows it.
type PublishOutcome struct {
	Project string `json:"project"`
	DryRun  bool   `json:"dry_run"`
	PublishResult
}

// Publish publishes a project to GitHub (or checks it, with dry).
// LineUpAgain moves the start of a project's public history to its head, so
// the next publish brings GitHub in line with it as it is now. Then it shows
// what a publish would do.
func (c *Client) LineUpAgain(name string) (*PublishOutcome, error) {
	server := ""
	if name == "" {
		l, err := c.here()
		if err != nil {
			return nil, errors.New("give a project name, or run this inside a checkout")
		}
		name, server = l.Project, l.Server
	}
	server, tok, err := c.auth(server)
	if err != nil {
		return nil, err
	}
	var ans struct {
		Base string `json:"base"`
	}
	status, body, err := c.raw(server, tok, "POST", "/api/projects/"+url.PathEscape(name)+"/lineup-again", nil)
	if err != nil {
		return nil, err
	}
	switch status {
	case http.StatusOK:
		_ = json.Unmarshal(body, &ans)
	case http.StatusConflict:
		var a struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &a)
		return nil, refused(nil, "Not lined up: %s", a.Error)
	default:
		return nil, errorFrom(status, body)
	}
	c.say("Lined up %s again (%s).", name, ans.Base)
	return c.Publish(name, true)
}

func (c *Client) Publish(name string, dry bool) (*PublishOutcome, error) {
	server := ""
	if name == "" {
		l, err := c.here()
		if err != nil {
			return nil, errors.New("give a project name, or run this inside a checkout")
		}
		name, server = l.Project, l.Server
	}
	server, tok, err := c.auth(server)
	if err != nil {
		return nil, err
	}
	status, body, err := c.raw(server, tok, "POST", "/api/projects/"+url.PathEscape(name)+"/publish", map[string]bool{"dry_run": dry})
	if err != nil {
		return nil, err
	}
	out := &PublishOutcome{Project: name, DryRun: dry}
	switch status {
	case http.StatusOK:
		if err := json.Unmarshal(body, &out.PublishResult); err != nil {
			return nil, fmt.Errorf("odd answer from the server: %w", err)
		}
	case http.StatusConflict:
		var a struct {
			Error  string        `json:"error"`
			Result PublishResult `json:"result"`
		}
		_ = json.Unmarshal(body, &a)
		out.PublishResult = a.Result
		if out.Findings == nil {
			out.Findings = []Finding{}
		}
		c.printFindings(out.Findings)
		msg := a.Error
		if msg == "" {
			msg = "the server refused to publish"
		}
		return nil, refused(out, "Not published: %s", msg)
	default:
		return nil, errorFrom(status, body)
	}
	if out.Findings == nil {
		out.Findings = []Finding{}
	}
	to := out.GitHub
	if out.Branch != "" {
		to += " (" + out.Branch + ")"
	}
	switch {
	case dry:
		c.say("Dry run for %s: %d new commit(s) would go to %s.", name, out.NewCommits, to)
		if len(out.Findings) == 0 {
			c.say("The check found nothing.")
		}
	case out.Pushed:
		c.say("Published %s: %d new commit(s) to %s.", name, out.NewCommits, to)
	default:
		c.say("Nothing new to publish for %s; %s is up to date.", name, to)
	}
	c.printFindings(out.Findings)
	return out, nil
}

func (c *Client) printFindings(fs []Finding) {
	for _, f := range fs {
		c.say("  %s:%d %s", f.Path, f.Line, f.Kind)
		if f.Key != "" {
			c.say("    to allow it, add this line to .projectvault-allow: %s", f.Key)
		}
	}
}

// ---- open

// OpenResult is the page that was opened.
type OpenResult struct {
	URL string `json:"url"`
}

// OpenPage opens a project's page in the browser.
func (c *Client) OpenPage(name string) (*OpenResult, error) {
	server := c.Config.Server
	if name == "" {
		l, err := c.here()
		if err != nil {
			return nil, errors.New("give a project name, or run this inside a checkout")
		}
		name, server = l.Project, l.Server
	}
	if server == "" {
		return nil, errors.New("no server set: run projectvault login <server-url>")
	}
	u := server + "/p/" + url.PathEscape(name)
	open := c.Open
	if open == nil {
		open = openBrowser
	}
	if err := open(u); err != nil {
		return nil, fmt.Errorf("couldn't open a browser (%v); go to %s", err, u)
	}
	c.say("Opened %s", u)
	return &OpenResult{URL: u}, nil
}

// OpenURL opens an address in the browser.
func OpenURL(u string) error { return openBrowser(u) }

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	HideWindow(cmd)
	return cmd.Run()
}

// ---- config

// ConfigCmd shows all settings (key ""), one (value nil), or sets one.
func (c *Client) ConfigCmd(key string, value *string) (map[string]string, error) {
	show := func(k string) string {
		v, _ := c.Config.Get(k)
		if k == "folder" && v == "" {
			return "~/ProjectVault (default)"
		}
		if k == "device" && v == "" {
			return defaultDevice() + " (default)"
		}
		return v
	}
	if key == "" {
		m := map[string]string{}
		for _, k := range ConfigKeys {
			m[k] = show(k)
			c.say("%s = %s", k, m[k])
		}
		return m, nil
	}
	if _, err := c.Config.Get(key); err != nil {
		return nil, err
	}
	if value != nil {
		if err := c.Config.Set(key, *value); err != nil {
			return nil, err
		}
		if err := SaveConfig(c.ConfigDir, c.Config); err != nil {
			return nil, err
		}
	}
	v := show(key)
	c.say("%s = %s", key, v)
	return map[string]string{key: v}, nil
}
