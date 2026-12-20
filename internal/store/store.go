// Package store keeps the app's own state in one JSON file: the owner's
// password, sessions, devices and checkouts. The projects are git repositories
// and keep their own history.
package store

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Device is a computer that may use the API and git.
type Device struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	TokenHash string    `json:"token_hash"`
	Created   time.Time `json:"created"`
	LastUsed  time.Time `json:"last_used"`
}

// Pending is a device waiting to be approved in the web UI.
type Pending struct {
	Code       string    `json:"code"`
	SecretHash string    `json:"secret_hash"`
	Name       string    `json:"name"`
	Created    time.Time `json:"created"`
	Token      string    `json:"token,omitempty"` // set on approval, cleared once collected
}

// Checkout states.
const (
	OpenState = "open"
	Conflict  = "conflict"
	Returned  = "returned"
	Ended     = "ended"
)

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
	Handed    string    `json:"handed,omitempty"` // last commit handed back
	Merged    string    `json:"merged,omitempty"` // commit on main that took it in
	Branch    string    `json:"branch,omitempty"` // "Keep as a branch"
	Closed    time.Time `json:"closed,omitempty"`
}

// State is everything in the file.
type State struct {
	PasswordHash string               `json:"password_hash"`
	Sessions     map[string]time.Time `json:"sessions"` // hash of session id → expiry
	Devices      []*Device            `json:"devices"`
	Pending      []*Pending           `json:"pending"`
	Checkouts    []*Checkout          `json:"checkouts"`
	PrivateWords []string             `json:"private_words"`
	GitHubToken  string               `json:"github_token,omitempty"`
	// Comments are the owner's notes about each project, by project name.
	// They live only in this file, never in a project's history, so they
	// can't reach GitHub.
	Comments map[string][]Comment `json:"comments,omitempty"`
	// Projects holds what the server knows about each project besides its
	// history: description, status, size, health, GitHub state.
	Projects map[string]*Meta `json:"projects,omitempty"`
	Backup   Backup           `json:"backup"`
}

// Project statuses. "" reads as active.
const (
	Active   = "active"
	Paused   = "paused"
	Idea     = "idea"
	Archived = "archived"
)

// Statuses are the statuses in the order they are offered.
var Statuses = []string{Active, Paused, Idea, Archived}

// Meta is the server's own record of a project.
type Meta struct {
	Description string `json:"description,omitempty"`
	Status      string `json:"status,omitempty"`
	// Size is the project's folder on the server, history included, in bytes.
	Size   int64     `json:"size,omitempty"`
	SizeAt time.Time `json:"size_at,omitempty"`
	Health Check     `json:"health"`
	GitHub GitHub    `json:"github"`
	// PublishedAt is the last publish from this server that pushed.
	PublishedAt time.Time `json:"published_at,omitempty"`
}

// Check is the result of a job that ran on its own.
type Check struct {
	At  time.Time `json:"at,omitempty"`
	OK  bool      `json:"ok"`
	Msg string    `json:"msg,omitempty"`
}

// GitHub is what GitHub said about a project's public repository.
type GitHub struct {
	At      time.Time `json:"at,omitempty"`
	Repo    string    `json:"repo,omitempty"` // https://github.com/owner/name
	Found   bool      `json:"found"`
	Private bool      `json:"private"`
	Err     string    `json:"err,omitempty"`
}

// Backup is where the projects are copied, and how the last copy went.
type Backup struct {
	Dir  string `json:"dir,omitempty"`
	Last Check  `json:"last"`
}

// StatusOf reads a status, "" as active.
func (m *Meta) StatusOf() string {
	if m == nil || m.Status == "" {
		return Active
	}
	return m.Status
}

// ValidStatus says whether s is one of Statuses.
func ValidStatus(s string) bool {
	for _, x := range Statuses {
		if s == x {
			return true
		}
	}
	return false
}

// Snapshot is the state file's text for a backup: without the GitHub token
// and the sign-in sessions.
func (s *Store) Snapshot() ([]byte, error) {
	var b []byte
	var err error
	s.View(func(st *State) {
		cp := *st
		cp.GitHubToken = ""
		cp.Sessions = map[string]time.Time{}
		b, err = json.MarshalIndent(&cp, "", "  ")
	})
	return b, err
}

// MetaOf returns a copy of project's record (an empty one if there is none).
func (s *Store) MetaOf(project string) Meta {
	var m Meta
	s.View(func(st *State) {
		if p := st.Projects[project]; p != nil {
			m = *p
		}
	})
	return m
}

// EditMeta changes project's record.
func (s *Store) EditMeta(project string, f func(*Meta)) error {
	return s.Update(func(st *State) error {
		if st.Projects == nil {
			st.Projects = map[string]*Meta{}
		}
		m := st.Projects[project]
		if m == nil {
			m = &Meta{}
			st.Projects[project] = m
		}
		f(m)
		return nil
	})
}

// MaxDescription is the longest description kept, in bytes.
const MaxDescription = 500

// SetInfo sets a project's description and status.
func (s *Store) SetInfo(project, description, status string) error {
	description = strings.Join(strings.Fields(description), " ")
	if len(description) > MaxDescription {
		return fmt.Errorf("the description is longer than %d characters", MaxDescription)
	}
	if status == "" {
		status = Active
	}
	if !ValidStatus(status) {
		return fmt.Errorf("unknown status %q", status)
	}
	return s.EditMeta(project, func(m *Meta) { m.Description, m.Status = description, status })
}

// Comment is one note the owner wrote about a project.
type Comment struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Edited time.Time `json:"edited,omitempty"`
	Pinned bool      `json:"pinned,omitempty"`
}

// MaxComment is the longest comment kept, in bytes.
const MaxComment = 10000

// ErrEmptyComment and ErrLongComment refuse a comment that can't be kept.
var (
	ErrEmptyComment = errors.New("the comment is empty")
	ErrLongComment  = fmt.Errorf("the comment is longer than %d characters", MaxComment)
)

func cleanComment(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	switch {
	case text == "":
		return "", ErrEmptyComment
	case len(text) > MaxComment:
		return "", ErrLongComment
	}
	return text, nil
}

// EditComment changes a comment's text.
func (s *Store) EditComment(project, id, text string) error {
	text, err := cleanComment(text)
	if err != nil {
		return err
	}
	return s.Update(func(st *State) error {
		for i := range st.Comments[project] {
			if c := &st.Comments[project][i]; c.ID == id {
				c.Text, c.Edited = text, time.Now().UTC()
				return nil
			}
		}
		return errors.New("that comment isn't there any more")
	})
}

// PinComment pins a comment to the top (only one is pinned), or unpins it.
func (s *Store) PinComment(project, id string, pin bool) error {
	return s.Update(func(st *State) error {
		found := false
		for i := range st.Comments[project] {
			c := &st.Comments[project][i]
			if c.ID == id {
				c.Pinned, found = pin, true
			} else if pin {
				c.Pinned = false
			}
		}
		if !found {
			return errors.New("that comment isn't there any more")
		}
		return nil
	})
}

// AddComment keeps a new comment on project, newest last.
func (s *Store) AddComment(project, text string) (Comment, error) {
	text, err := cleanComment(text)
	if err != nil {
		return Comment{}, err
	}
	c := Comment{ID: RandomID(9), Text: text, At: time.Now().UTC()}
	err = s.Update(func(st *State) error {
		if st.Comments == nil {
			st.Comments = map[string][]Comment{}
		}
		st.Comments[project] = append(st.Comments[project], c)
		return nil
	})
	return c, err
}

// DeleteComment removes one of project's comments; a missing one is no error.
func (s *Store) DeleteComment(project, id string) error {
	return s.Update(func(st *State) error {
		cs := st.Comments[project]
		for i, c := range cs {
			if c.ID == id {
				cs = append(cs[:i:i], cs[i+1:]...)
				break
			}
		}
		if len(cs) == 0 {
			delete(st.Comments, project)
		} else {
			st.Comments[project] = cs
		}
		return nil
	})
}

// Comments returns a copy of project's comments: the pinned one first, then
// newest first.
func (s *Store) Comments(project string) []Comment {
	var out []Comment
	s.View(func(st *State) {
		cs := st.Comments[project]
		out = make([]Comment, 0, len(cs))
		for i := len(cs) - 1; i >= 0; i-- {
			if cs[i].Pinned {
				out = append([]Comment{cs[i]}, out...)
			} else {
				out = append(out, cs[i])
			}
		}
	})
	return out
}

// Store is the state file.
type Store struct {
	path string
	mu   sync.Mutex
	st   State
}

// Open reads the state file, or starts an empty one.
func Open(path string) (*Store, error) {
	s := &Store{path: path}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &s.st); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	if s.st.Sessions == nil {
		s.st.Sessions = map[string]time.Time{}
	}
	return s, nil
}

// View calls f with the state; f must not change it or keep pointers.
func (s *Store) View(f func(*State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(&s.st)
}

// Update calls f and saves the state if f returns nil.
func (s *Store) Update(f func(*State) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := f(&s.st); err != nil {
		return err
	}
	return s.save()
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(&s.st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// RandomID returns n random bytes, base64url.
func RandomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// HashToken hashes a token or session id for storage.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// Iterations of PBKDF2 for new passwords. Tests lower it.
var Iterations = 600_000

// HashPassword returns a storable hash of pw.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	k, err := pbkdf2.Key(sha256.New, pw, salt, Iterations, 32)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", Iterations,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(k)), nil
}

// CheckPassword reports whether pw matches hash.
func CheckPassword(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil || n < 1 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	k, err := pbkdf2.Key(sha256.New, pw, salt, n, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(k, want) == 1
}

// FindCheckout returns the checkout with id, or nil.
func (st *State) FindCheckout(id string) *Checkout {
	for _, c := range st.Checkouts {
		if c.ID == id {
			return c
		}
	}
	return nil
}

// DeviceByToken returns the device a token belongs to, or nil.
func (st *State) DeviceByToken(token string) *Device {
	h := HashToken(token)
	for _, d := range st.Devices {
		if subtle.ConstantTimeCompare([]byte(d.TokenHash), []byte(h)) == 1 {
			return d
		}
	}
	return nil
}
