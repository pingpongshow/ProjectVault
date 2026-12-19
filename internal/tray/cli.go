package tray

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// CLI says whether the command-line tool can be linked from the app, and
// where it is linked now. It only applies to the Mac app, whose bundle holds
// the projectvault program.
type CLI struct {
	Exe    string // this program, inside ProjectVault.app
	Linked string // the link that points to it, if any
}

// CLIDirs are where the link may go, the first one that can be written.
func CLIDirs() []string {
	dirs := []string{"/usr/local/bin", "/opt/homebrew/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	return dirs
}

// InApp returns the program's path when it runs from a .app bundle.
func InApp() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return ""
	}
	if !strings.Contains(exe, ".app/Contents/MacOS/") {
		return ""
	}
	return exe
}

// LookCLI finds a link to exe in dirs.
func LookCLI(exe string, dirs []string) CLI {
	c := CLI{Exe: exe}
	for _, d := range dirs {
		p := filepath.Join(d, "projectvault")
		if t, err := filepath.EvalSymlinks(p); err == nil && t == exe {
			c.Linked = p
			return c
		}
	}
	return c
}

// ErrCLITaken is returned when something else is already called projectvault.
var ErrCLITaken = errors.New("another projectvault is there already")

// InstallCLI links projectvault in the first of dirs that can be written (a
// missing ~/.local/bin is made). It never replaces a file that isn't a link.
func InstallCLI(exe string, dirs []string) (string, error) {
	var last error = errors.New("no folder to put it in")
	for i, d := range dirs {
		if i == len(dirs)-1 {
			os.MkdirAll(d, 0o755)
		}
		if !writable(d) {
			continue
		}
		p := filepath.Join(d, "projectvault")
		if fi, err := os.Lstat(p); err == nil {
			if fi.Mode()&os.ModeSymlink == 0 {
				last = ErrCLITaken
				continue
			}
			os.Remove(p)
		}
		if err := os.Symlink(exe, p); err != nil {
			last = err
			continue
		}
		return p, nil
	}
	return "", last
}

func writable(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	f, err := os.CreateTemp(dir, ".projectvault-")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

// OnPath reports whether dir is on PATH (as programs started from the menu
// bar see it, which may differ from a terminal's).
func OnPath(dir string) bool {
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(d) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}
