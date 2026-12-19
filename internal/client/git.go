package client

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// gitRun runs the system git. It keeps the user's own git settings (so commits
// carry their identity) but never prompts. With token set, git gets it as an
// HTTP header through the environment: not in argv, not in .git/config.
type gitRun struct {
	dir   string
	token string
}

// GitError is a failed git command; Stderr never holds the token.
type GitError struct {
	Args   []string
	Code   int
	Stderr string
}

func (e *GitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		msg = fmt.Sprintf("exit %d", e.Code)
	}
	return fmt.Sprintf("git %s: %s", e.Args[0], msg)
}

func gitCode(err error) int {
	var ge *GitError
	if errors.As(err, &ge) {
		return ge.Code
	}
	return -1
}

// dropEnv are variables that would point git somewhere else or add config.
func dropEnv(k string) bool {
	switch k {
	case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_COMMON_DIR",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS", "GIT_TERMINAL_PROMPT", "GIT_NAMESPACE":
		return true
	}
	return strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_")
}

func (g gitRun) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !dropEnv(k) {
			env = append(env, kv)
		}
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "LC_ALL=C")
	if g.token != "" {
		env = append(env,
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=http.extraHeader",
			"GIT_CONFIG_VALUE_0=Authorization: Bearer "+g.token,
			// No credential helper: nothing gets saved or asked for.
			"GIT_CONFIG_KEY_1=credential.helper",
			"GIT_CONFIG_VALUE_1=",
		)
	}
	return env
}

func (g gitRun) run(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	HideWindow(cmd)
	cmd.Dir = g.dir
	cmd.Env = g.env()
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			return nil, fmt.Errorf("can't run git (is it installed?): %w", err)
		}
		stderr := errb.String()
		if g.token != "" {
			stderr = strings.ReplaceAll(stderr, g.token, "<token>")
		}
		return out.Bytes(), &GitError{Args: args, Code: code, Stderr: stderr}
	}
	return out.Bytes(), nil
}

func (g gitRun) line(args ...string) (string, error) {
	out, err := g.run(args...)
	return strings.TrimRight(string(out), "\n"), err
}

// head returns HEAD's commit, or "" on a branch with no commits yet.
func (g gitRun) head() (string, error) {
	return g.resolve("HEAD")
}

func (g gitRun) resolve(name string) (string, error) {
	s, err := g.line("rev-parse", "-q", "--verify", name+"^{commit}")
	if err != nil {
		if gitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return s, nil
}

func (g gitRun) isAncestor(a, b string) (bool, error) {
	_, err := g.run("merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if gitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

func (g gitRun) count(args ...string) int {
	s, err := g.line(append([]string{"rev-list", "--count"}, args...)...)
	if err != nil {
		return 0
	}
	var n int
	fmt.Sscan(s, &n)
	return n
}

// porcelain is the working tree's state.
type porcelain struct {
	changed  []string          // anything not committed, untracked included
	unmerged []string          // paths still in conflict
	kind     map[string]string // unmerged path → its two-letter state (UU, DU, …)
}

func (g gitRun) status() (porcelain, error) {
	p := porcelain{kind: map[string]string{}}
	out, err := g.run("status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return p, err
	}
	parts := strings.Split(string(out), "\x00")
	for i := 0; i < len(parts); i++ {
		e := parts[i]
		if len(e) < 4 {
			continue
		}
		xy, path := e[:2], e[3:]
		p.changed = append(p.changed, path)
		switch xy {
		case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
			p.unmerged = append(p.unmerged, path)
			p.kind[path] = xy
		}
		if xy[0] == 'R' || xy[0] == 'C' {
			i++ // the old name follows
		}
	}
	return p, nil
}

// merging reports whether a merge is under way (MERGE_HEAD exists).
func (g gitRun) merging() bool {
	_, err := g.run("rev-parse", "-q", "--verify", "MERGE_HEAD")
	return err == nil
}
