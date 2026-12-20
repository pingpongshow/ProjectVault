package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Types of the server's API (docs/api.md).

// Checkout is one copy of a project on a computer.
type Checkout struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	DeviceID  string    `json:"device_id"`
	Device    string    `json:"device"`
	Folder    string    `json:"folder"`
	Base      string    `json:"base"`
	Started   time.Time `json:"started"`
	LastSeen  time.Time `json:"last_seen"`
	State     string    `json:"state"`
	Conflicts []string  `json:"conflicts,omitempty"`
	Handed    string    `json:"handed,omitempty"`
	Merged    string    `json:"merged,omitempty"`
	Branch    string    `json:"branch,omitempty"`
}

// Project is a project on the server.
type Project struct {
	Name      string     `json:"name"`
	Branch    string     `json:"branch"`
	Head      string     `json:"head"`
	Changed   []string   `json:"changed"`
	LastTime  int64      `json:"last_time,omitempty"`
	LastLine  string     `json:"last_line,omitempty"`
	Checkouts []Checkout `json:"checkouts"`
}

// CheckoutInfo is GET /api/checkouts/{id}.
type CheckoutInfo struct {
	Checkout
	Ref         string     `json:"ref"`
	ServerAhead int        `json:"server_ahead"`
	ServerEdits []string   `json:"server_edits"`
	Others      []Checkout `json:"others"`
}

type checkoutStart struct {
	Checkout Checkout   `json:"checkout"`
	Others   []Checkout `json:"others"`
	GitURL   string     `json:"git_url"`
	Ref      string     `json:"ref"`
}

type returnAnswer struct {
	State     string   `json:"state"`
	Head      string   `json:"head"`
	Merged    bool     `json:"merged"`
	Conflicts []string `json:"conflicts"`
}

// Finding is something the publish check found.
type Finding struct {
	Path   string `json:"path"`
	Line   int    `json:"line"`
	Kind   string `json:"kind"`
	Commit string `json:"commit,omitempty"`
	Key    string `json:"key,omitempty"` // what to put in .projectvault-allow to allow it
}

// PublishResult is what a publish did or would do.
type PublishResult struct {
	GitHub     string    `json:"github"`
	Branch     string    `json:"branch"`
	NewCommits int       `json:"new_commits"`
	PublicHead string    `json:"public_head"`
	GitHubHead string    `json:"github_head"`
	Pushed     bool      `json:"pushed"`
	Findings   []Finding `json:"findings"`
}

// apiError is an error answer from the server.
type apiError struct {
	Status int
	Code   string
	Msg    string
}

func (e *apiError) Error() string {
	if e.Msg != "" {
		return "server: " + e.Msg
	}
	return fmt.Sprintf("server answered %d %s", e.Status, http.StatusText(e.Status))
}

// raw sends a request and returns the status and body, whatever the status.
func (c *Client) raw(server, token, method, path string, in any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, server+path, body)
	if err != nil {
		return 0, nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("can't reach %s: %w", server, unwrapURL(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, b, nil
}

func unwrapURL(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}

// errorFrom turns an error answer into an error.
func errorFrom(status int, body []byte) error {
	var e struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	ae := &apiError{Status: status, Code: e.Code, Msg: e.Error}
	if status == http.StatusUnauthorized {
		ae.Msg = "this computer isn't signed in (or its token was removed); run projectvault login <server-url>"
	}
	return ae
}

// do sends a request; any status but 2xx is an error, a 2xx body goes in out.
func (c *Client) do(server, token, method, path string, in, out any) error {
	status, body, err := c.raw(server, token, method, path, in)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return errorFrom(status, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("odd answer from the server: %w", err)
		}
	}
	return nil
}
