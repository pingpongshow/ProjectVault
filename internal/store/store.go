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
