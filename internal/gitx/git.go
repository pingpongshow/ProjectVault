// Package gitx runs git commands in a repository.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Repo is a git working tree or bare repository.
type Repo struct {
	Dir string
	Env []string // extra environment, KEY=VALUE
}

// Error is a failed git command.
type Error struct {
	Args   []string
	Code   int
	Stderr string
}

func (e *Error) Error() string {
	return fmt.Sprintf("git %s: exit %d: %s", strings.Join(e.Args, " "), e.Code, strings.TrimSpace(e.Stderr))
}

// ExitCode returns the exit code of a git error, or -1.
func ExitCode(err error) int {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return -1
}

// baseEnv keeps git from reading the user's or system's settings, so behaviour is
// the same everywhere, and from prompting.
func baseEnv() []string {
	env := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		// No personal settings (signing, hooks paths, aliases): results must be
		// the same on every machine. Files are owned by SMB users, not by us.
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=safe.directory",
		"GIT_CONFIG_VALUE_0=*",
		"LC_ALL=C",
	)
}

// Run runs git with args and returns its standard output.
func (r Repo) Run(stdin []byte, args ...string) ([]byte, error) {
	return r.RunCtx(context.Background(), stdin, args...)
}

// RunCtx is Run with a context.
func (r Repo) RunCtx(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(baseEnv(), r.Env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	err := cmd.Run()
	if err != nil {
		code := -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		return out.Bytes(), &Error{Args: args, Code: code, Stderr: errb.String()}
	}
	return out.Bytes(), nil
}

// Line runs git and returns its output without the trailing newline.
func (r Repo) Line(args ...string) (string, error) {
	out, err := r.Run(nil, args...)
	return strings.TrimRight(string(out), "\n"), err
}

// With returns a copy of r with more environment.
func (r Repo) With(env ...string) Repo {
	n := Repo{Dir: r.Dir}
	n.Env = append(append([]string{}, r.Env...), env...)
	return n
}

// Identity returns environment that makes git author and commit as name <email>.
func Identity(name, email string) []string {
	return []string{
		"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email,
	}
}

// Head returns the commit of HEAD, or "" if the branch has no commits yet.
func (r Repo) Head() (string, error) {
	s, err := r.Line("rev-parse", "-q", "--verify", "HEAD^{commit}")
	if err != nil {
		if ExitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return s, nil
}

// Resolve returns the commit a name points to, or "" if there is none.
func (r Repo) Resolve(name string) (string, error) {
	s, err := r.Line("rev-parse", "-q", "--verify", name+"^{commit}")
	if err != nil {
		if ExitCode(err) == 1 {
			return "", nil
		}
		return "", err
	}
	return s, nil
}

// IsAncestor reports whether a is an ancestor of (or equal to) b.
func (r Repo) IsAncestor(a, b string) (bool, error) {
	_, err := r.Run(nil, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	if ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}

// Config reads a repository config value; "" if unset.
func (r Repo) Config(key string) string {
	s, _ := r.Line("config", "--get", key)
	return s
}

// SetConfig sets a repository config value.
func (r Repo) SetConfig(key, value string) error {
	_, err := r.Run(nil, "config", key, value)
	return err
}

// Changed lists paths that differ between the working tree and HEAD, untracked
// ones included (ignored ones not).
func (r Repo) Changed() ([]string, error) {
	out, err := r.Run(nil, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	var paths []string
	parts := strings.Split(string(out), "\x00")
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		if len(p) < 4 {
			continue
		}
		paths = append(paths, p[3:])
		if p[0] == 'R' || p[0] == 'C' {
			i++ // the old name follows
		}
	}
	return paths, nil
}
