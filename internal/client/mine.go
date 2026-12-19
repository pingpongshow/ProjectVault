package client

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
)

// Mine is a checkout on this computer, with what is waiting in its folder.
type Mine struct {
	Project     string   `json:"project"`
	Checkout    string   `json:"checkout"`
	Folder      string   `json:"folder"`
	State       string   `json:"state"`        // open or conflict (on the server)
	Missing     bool     `json:"missing"`      // the folder isn't there
	Unsaved     int      `json:"unsaved"`      // files not committed
	NotReturned int      `json:"not_returned"` // commits the server doesn't have
	Conflicts   []string `json:"conflicts"`
	Merging     bool     `json:"merging"`
}

// Label says in a few words what is waiting, for lists and the tray.
func (m Mine) Label() string {
	var parts []string
	switch {
	case m.Missing:
		parts = append(parts, "folder missing")
	case m.State == "conflict" || m.Merging:
		parts = append(parts, "conflict")
	}
	if m.Unsaved > 0 {
		parts = append(parts, fmt.Sprintf("%d unsaved", m.Unsaved))
	}
	if m.NotReturned > 0 {
		parts = append(parts, fmt.Sprintf("%d not returned", m.NotReturned))
	}
	if len(parts) == 0 {
		return "no changes"
	}
	return strings.Join(parts, " · ")
}

// Overview is what the tray shows: this computer's checkouts and the projects
// that could be checked out.
type Overview struct {
	Server   string    `json:"server"`
	Device   string    `json:"device"`
	Mine     []Mine    `json:"checkouts"`
	Projects []Project `json:"projects"`
}

// Look asks the server once for its projects and looks at the local folders of
// this computer's checkouts. Nothing is changed.
func (c *Client) Look() (*Overview, error) {
	server, tok, err := c.auth("")
	if err != nil {
		return nil, err
	}
	var who struct {
		Device string `json:"device"`
		ID     string `json:"id"`
	}
	if err := c.do(server, tok, "GET", "/api/whoami", nil, &who); err != nil {
		return nil, err
	}
	var ps []Project
	if err := c.do(server, tok, "GET", "/api/projects", nil, &ps); err != nil {
		return nil, err
	}
	o := &Overview{Server: server, Device: who.Device, Projects: ps, Mine: []Mine{}}
	if o.Projects == nil {
		o.Projects = []Project{}
	}
	for _, p := range ps {
		for _, co := range p.Checkouts {
			if co.DeviceID != who.ID {
				continue
			}
			o.Mine = append(o.Mine, c.lookAt(co, tok))
		}
	}
	sort.Slice(o.Mine, func(i, j int) bool { return o.Mine[i].Project < o.Mine[j].Project })
	return o, nil
}

func (c *Client) lookAt(co Checkout, tok string) Mine {
	m := Mine{Project: co.Project, Checkout: co.ID, Folder: co.Folder, State: co.State,
		Conflicts: nonNil(co.Conflicts)}
	meta := filepath.Join(co.Folder, ".git", metaFile)
	b, err := os.ReadFile(meta)
	if co.Folder == "" || err != nil || !strings.Contains(string(b), co.ID) {
		m.Missing = true
		return m
	}
	l := &local{top: co.Folder, git: gitRun{dir: co.Folder, token: tok}}
	if st, err := l.git.status(); err == nil {
		m.Unsaved = len(st.changed)
	}
	m.Merging = l.git.merging()
	if head, _ := l.git.head(); head != "" {
		m.NotReturned = l.git.count(notHanded(l, head)...)
	}
	return m
}

// Checkouts lists this computer's checkouts.
func (c *Client) Checkouts() (*Overview, error) {
	o, err := c.Look()
	if err != nil {
		return nil, err
	}
	if !c.JSON && c.Out != nil {
		if len(o.Mine) == 0 {
			c.say("Nothing checked out on %s.", o.Device)
			return o, nil
		}
		w := tabwriter.NewWriter(c.Out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "PROJECT\tFOLDER\tWAITING")
		for _, m := range o.Mine {
			fmt.Fprintf(w, "%s\t%s\t%s\n", m.Project, tilde(m.Folder), m.Label())
		}
		w.Flush()
	}
	return o, nil
}

// In returns a copy of the client that works in another folder.
func (c *Client) In(dir string) *Client {
	n := *c
	n.Dir = dir
	return &n
}
