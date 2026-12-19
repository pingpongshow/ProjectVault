package client

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is what projectvault remembers between runs.
type Config struct {
	Server string `toml:"server,omitempty" json:"server"`
	Device string `toml:"device,omitempty" json:"device"`
	Folder string `toml:"folder,omitempty" json:"folder"` // where checkouts go
}

// ConfigKeys are the keys "projectvault config" knows.
var ConfigKeys = []string{"server", "device", "folder"}

// ConfigDir is where projectvault keeps its config (and, off macOS, the token).
// PROJECTVAULT_CONFIG_DIR overrides it.
func ConfigDir() (string, error) {
	if d := os.Getenv("PROJECTVAULT_CONFIG_DIR"); d != "" {
		return filepath.Abs(d)
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "projectvault"), nil
}

// LoadConfig reads config.toml in dir; a missing file is an empty config.
func LoadConfig(dir string) (Config, error) {
	var c Config
	b, err := os.ReadFile(filepath.Join(dir, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if _, err := toml.Decode(string(b), &c); err != nil {
		return c, fmt.Errorf("%s: %w", filepath.Join(dir, "config.toml"), err)
	}
	return c, nil
}

// SaveConfig writes config.toml in dir.
func SaveConfig(dir string, c Config) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# projectvault settings. Change them with: projectvault config <key> <value>\n")
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	p := filepath.Join(dir, "config.toml")
	tmp := p + ".new"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Get returns a config value by key.
func (c Config) Get(key string) (string, error) {
	switch key {
	case "server":
		return c.Server, nil
	case "device":
		return c.Device, nil
	case "folder":
		return c.Folder, nil
	}
	return "", fmt.Errorf("unknown setting %q; the settings are %s", key, strings.Join(ConfigKeys, ", "))
}

// Set changes a config value by key, checking it.
func (c *Config) Set(key, value string) error {
	value = strings.TrimSpace(value)
	switch key {
	case "server":
		if value != "" {
			s, err := NormalizeServer(value)
			if err != nil {
				return err
			}
			value = s
		}
		c.Server = value
	case "device":
		if len(value) > 64 {
			return errors.New("device names are up to 64 characters")
		}
		c.Device = value
	case "folder":
		if value != "" {
			p, err := expandHome(value)
			if err != nil {
				return err
			}
			if !filepath.IsAbs(p) {
				if p, err = filepath.Abs(p); err != nil {
					return err
				}
			}
			value = p
		}
		c.Folder = value
	default:
		_, err := c.Get(key)
		return err
	}
	return nil
}

// NormalizeServer checks a server URL and drops a trailing slash.
func NormalizeServer(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "://") {
		return "", fmt.Errorf("give the server as a URL, like http://homeserver:7700 (got %q)", s)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("give the server as an http:// or https:// URL (got %q)", s)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the server URL should have no user name, query or #fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func expandHome(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[1:]), nil
	}
	return p, nil
}

// tilde shortens a path under the home folder to ~/….
func tilde(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return p
}

// defaultDevice names this computer.
func defaultDevice() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/sbin/scutil", "--get", "ComputerName").Output(); err == nil {
			if s := strings.TrimSpace(string(out)); s != "" {
				return s
			}
		}
	}
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "computer"
	}
	h = strings.TrimSuffix(h, ".local")
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// ---- tokens

// TokenStore keeps device tokens, one per server.
type TokenStore interface {
	Get(server string) (string, error) // "" if none
	Set(server, token string) error
}

// FileTokens keeps tokens in a file readable only by the user.
type FileTokens struct{ Path string }

// Get implements TokenStore.
func (f FileTokens) Get(server string) (string, error) {
	m, err := f.read()
	if err != nil {
		return "", err
	}
	return m[server], nil
}

// Set implements TokenStore.
func (f FileTokens) Set(server, token string) error {
	m, err := f.read()
	if err != nil {
		return err
	}
	m[server] = token
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# projectvault device tokens: <server> <token>. Keep this file private.\n")
	for s, t := range m {
		if t != "" {
			fmt.Fprintf(&buf, "%s %s\n", s, t)
		}
	}
	tmp := f.Path + ".new"
	_ = os.Remove(tmp)
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fh.Write(buf.Bytes()); err != nil {
		fh.Close()
		return err
	}
	if err := fh.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}

func (f FileTokens) read() (map[string]string, error) {
	m := map[string]string{}
	fh, err := os.Open(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	if fi, err := fh.Stat(); err == nil && fi.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(f.Path, 0o600)
	}
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		s, t, ok := strings.Cut(line, " ")
		if ok {
			m[s] = strings.TrimSpace(t)
		}
	}
	return m, sc.Err()
}

// Keychain keeps tokens in the macOS login Keychain (service "projectvault",
// account = server URL). The token never goes on a command line: it is handed
// to "security -i" on stdin. If the Keychain doesn't take it, Fallback does.
type Keychain struct{ Fallback FileTokens }

const securityTool = "/usr/bin/security"

// Get implements TokenStore.
func (k Keychain) Get(server string) (string, error) {
	if t := keychainFind(server); t != "" {
		return t, nil
	}
	return k.Fallback.Get(server)
}

// Set implements TokenStore.
func (k Keychain) Set(server, token string) error {
	if keychainSafe(server) && keychainSafe(token) {
		cmd := exec.Command(securityTool, "-i")
		cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s projectvault -a \"%s\" -w \"%s\"\n", server, token))
		if err := cmd.Run(); err == nil && keychainFind(server) == token {
			// Drop any older copy in the file so the two can't disagree.
			if old, _ := k.Fallback.Get(server); old != "" {
				_ = k.Fallback.Set(server, "")
			}
			return nil
		}
	}
	return k.Fallback.Set(server, token)
}

func keychainFind(server string) string {
	out, err := exec.Command(securityTool, "find-generic-password", "-s", "projectvault", "-a", server, "-w").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// keychainSafe reports whether s can go in a quoted "security -i" line.
func keychainSafe(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r <= ' ' || r == '"' || r == '\\' || r == '\'' || r > '~' {
			return false
		}
	}
	return true
}

// DefaultTokens is the token store for this OS. With PROJECTVAULT_CONFIG_DIR
// set, the token stays in that folder too (a separate setup, such as a test).
func DefaultTokens(configDir string) TokenStore {
	f := FileTokens{Path: filepath.Join(configDir, "token")}
	if runtime.GOOS == "darwin" && os.Getenv("PROJECTVAULT_CONFIG_DIR") == "" {
		if _, err := os.Stat(securityTool); err == nil {
			return Keychain{Fallback: f}
		}
	}
	return f
}
