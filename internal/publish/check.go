package publish

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/pingpongshow/projectvault/internal/gitx"
)

// Finding is something in the public set that looks private. The matching text
// itself is never kept or shown.
type Finding struct {
	Path   string `json:"path"` // file, or "(message)"
	Line   int    `json:"line,omitempty"`
	Kind   string `json:"kind"`
	Commit string `json:"commit"` // public commit that brings it
	Key    string `json:"key"`    // what "allow" stores: "<blob or commit>:<kind>"
}

type contentRule struct {
	kind string
	re   *regexp.Regexp
}

// Content patterns, after ArkNAS's privacycheck.
var contentRules = []contentRule{
	{"private key", regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----`)},
	{"access token", regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|sk-ant-[A-Za-z0-9_-]{20,}|tskey-[A-Za-z0-9-]{15,}|AKIA[A-Z0-9]{16}|xox[baprs]-[A-Za-z0-9-]{10,})\b`)},
	{"password hash", regexp.MustCompile(`\$(1|5|6|y|2[aby])\$[./A-Za-z0-9$=,]{20,}`)},
	{"private network address", regexp.MustCompile(`\b(10\.\d{1,3}|192\.168|172\.(1[6-9]|2\d|3[01]))\.\d{1,3}\.\d{1,3}\b`)},
	{"email address", regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`)},
	{"personal folder path", regexp.MustCompile(`(/Users/|/home/)[a-z][a-z0-9._-]+/`)},
	{"planning marker", regexp.MustCompile(`internal-planning-` + `do-not-publish`)},
}

// Emails that may be public.
var publicEmail = regexp.MustCompile(`(?i)^[A-Za-z0-9._%+-]+@users\.noreply\.github\.com$|@example\.(com|org|net)$|@example\.invalid$|^noreply@`)

// Paths that look like planning papers or secrets.
var pathRules = []contentRule{
	{"planning file", regexp.MustCompile(`(?i)(^|/)(plan[^/]*\.(md|txt|html|docx?)|planning|private|notes)(/|$)`)},
	{"secret file", regexp.MustCompile(`(?i)(^|/)(\.env(\..*)?|[^/]+\.(key|pem|p12|pfx|kdbx)|id_(rsa|ed25519|ecdsa)(\.pub)?|shadow|passwd|smbpasswd|secrets\.tdb|credentials(\.json)?)$`)},
}

// MaxSize is the largest public file before it counts as a finding.
const MaxSize = 20 << 20

// Checker looks at new public commits.
type Checker struct {
	Repo  gitx.Repo
	Words []string // the owner's private words
	Allow map[string]bool
}

// Check returns the findings in the public commits after `from` up to `to`
// (from "" = all of to's history).
func (c *Checker) Check(from, to string) ([]Finding, error) {
	if to == "" {
		return nil, nil
	}
	args := []string{"rev-list", "--reverse", to}
	if from != "" {
		args = append(args, "^"+from)
	}
	list, err := c.Repo.Line(args...)
	if err != nil {
		return nil, err
	}
	var out []Finding
	seen := map[string]bool{} // blobs already looked at
	add := func(f Finding) {
		if !c.Allow[f.Key] {
			out = append(out, f)
		}
	}
	type blobAt struct{ blob, path, commit string }
	var blobs []blobAt
	for _, commit := range strings.Fields(list) {
		msg, err := c.Repo.Run(nil, "log", "-1", "--format=%B", commit)
		if err != nil {
			return nil, err
		}
		for _, f := range c.scan(msg) {
			f.Path, f.Commit = "(message)", commit
			f.Key = commit + ":" + f.Kind
			add(f)
		}
		diff, err := c.Repo.Run(nil, "diff-tree", "-r", "-z", "--root", "--no-renames", "--diff-filter=AMT", "--no-commit-id", commit)
		if err != nil {
			return nil, err
		}
		parts := bytes.Split(diff, []byte{0})
		for i := 0; i+1 < len(parts); i += 2 {
			meta := strings.Fields(strings.TrimPrefix(string(parts[i]), ":"))
			if len(meta) < 4 {
				continue
			}
			path := string(parts[i+1])
			blob := meta[3]
			for _, pr := range pathRules {
				if pr.re.MatchString(path) && !(pr.kind == "secret file" && exampleFile.MatchString(path)) {
					add(Finding{Path: path, Kind: pr.kind, Commit: commit, Key: blob + ":" + pr.kind})
				}
			}
			if meta[1] == "160000" || seen[blob] {
				continue
			}
			seen[blob] = true
			blobs = append(blobs, blobAt{blob, path, commit})
		}
	}
	if len(blobs) == 0 {
		return out, nil
	}
	// Read the blobs through one cat-file.
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Dir = c.Repo.Dir
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*")
	var in bytes.Buffer
	for _, b := range blobs {
		in.WriteString(b.blob + "\n")
	}
	cmd.Stdin = &in
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	rd := bufio.NewReaderSize(stdout, 1<<16)
	for _, b := range blobs {
		hdr, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		f := strings.Fields(hdr)
		if len(f) != 3 {
			return nil, fmt.Errorf("cat-file: %q", hdr)
		}
		size, _ := strconv.Atoi(f[2])
		data := make([]byte, size+1) // with the newline after it
		if _, err := io.ReadFull(rd, data); err != nil {
			return nil, err
		}
		data = data[:size]
		if size > MaxSize {
			add(Finding{Path: b.path, Kind: "file over 20 MB", Commit: b.commit, Key: b.blob + ":file over 20 MB"})
			continue
		}
		binary := bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
		for _, fd := range c.scanBytes(data, binary) {
			fd.Path, fd.Commit = b.path, b.commit
			fd.Key = b.blob + ":" + fd.Kind
			add(fd)
		}
	}
	if err := cmd.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Checker) scan(b []byte) []Finding { return c.scanBytes(b, false) }

// scanBytes reports each kind at most once per file, at its first line.
func (c *Checker) scanBytes(b []byte, binary bool) []Finding {
	var out []Finding
	lineOf := func(off int) int { return bytes.Count(b[:off], []byte{'\n'}) + 1 }
	for _, r := range contentRules {
		if binary && r.kind != "private key" && r.kind != "access token" && r.kind != "planning marker" {
			continue // too many chance hits in binaries
		}
		for _, loc := range r.re.FindAllIndex(b, -1) {
			if r.kind == "email address" && publicEmail.Match(b[loc[0]:loc[1]]) {
				continue
			}
			line := 0
			if !binary {
				line = lineOf(loc[0])
			}
			out = append(out, Finding{Line: line, Kind: r.kind})
			break
		}
	}
	lower := bytes.ToLower(b)
	for _, w := range c.Words {
		w = strings.TrimSpace(strings.ToLower(w))
		if w == "" {
			continue
		}
		if i := bytes.Index(lower, []byte(w)); i >= 0 {
			line := 0
			if !binary {
				line = lineOf(i)
			}
			out = append(out, Finding{Line: line, Kind: "private word"})
		}
	}
	return out
}
