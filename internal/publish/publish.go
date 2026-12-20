package publish

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/pingpongshow/projectvault/internal/gitx"
)

// Result of a publish or a dry run.
type Result struct {
	GitHub     string    `json:"github"`
	Branch     string    `json:"branch"`
	NewCommits int       `json:"new_commits"`
	PublicHead string    `json:"public_head"`
	GitHubHead string    `json:"github_head"`
	Pushed     bool      `json:"pushed"`
	Findings   []Finding `json:"findings"`
	Base       string    `json:"base"` // same · lined-up · new · unset
	Note       string    `json:"note,omitempty"`
	Warnings   []string  `json:"warnings,omitempty"`
}

// Refusal is a publish that was stopped for a reason the owner must look at.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return r.Reason }

// Refused marks it for the API.
func (r *Refusal) Refused() bool { return true }

// Options for one publish.
type Options struct {
	Who   Identity
	Token string   // GitHub token; "" for local paths in tests
	Words []string // private words
	Dry   bool
}

// remote returns a repo whose git commands carry the GitHub token, if any.
func remote(r gitx.Repo, url, token string) gitx.Repo {
	if token == "" || !strings.HasPrefix(url, "https://") {
		return r
	}
	auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return r.With("GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=Authorization: Basic "+auth)
}

// rulesAtHead reads RulesFile on the branch.
func rulesAtHead(r gitx.Repo, branch string) (*Rules, error) {
	text, err := r.Run(nil, "show", "refs/heads/"+branch+":"+RulesFile)
	if err != nil {
		text = nil
	}
	return ParseRules(text)
}

// remoteHead asks GitHub for the tip of a branch ("" if it has none).
func remoteHead(r gitx.Repo, url, branch string) (string, error) {
	out, err := r.Line("ls-remote", "--", url, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("can't reach %s: %w", url, err)
	}
	sha, _, _ := strings.Cut(out, "\t")
	return strings.TrimSpace(sha), nil
}

// fetchRemote brings GitHub's branch into refs/projectvault/github/<branch>.
func fetchRemote(r gitx.Repo, url, branch string) error {
	_, err := r.Run(nil, "fetch", "-q", "--no-tags", "--", url,
		"+refs/heads/"+branch+":refs/projectvault/github/"+branch)
	return err
}

// LineUp decides where a project's public history starts, by looking at what
// GitHub has. If GitHub's tip is in the project's history, publishing goes on
// from there with no seam. If it isn't (the histories differ), the first public
// commit brings GitHub's copy in line, but only once the owner agrees (force).
func LineUp(r gitx.Repo, project, token string, force bool) (string, error) {
	privateBranch := branchOf(r)
	rules, err := rulesAtHead(r, privateBranch)
	if err != nil {
		return "", err
	}
	url := rules.Public.GitHub
	if url == "" {
		return "", &Refusal{Reason: "No GitHub address: set github in " + RulesFile}
	}
	rr := remote(r, url, token)
	tip, err := remoteHead(rr, url, rules.Public.Branch)
	if err != nil {
		return "", err
	}
	if tip == "" {
		return "new", SetBase(r, Base{})
	}
	if err := fetchRemote(rr, url, rules.Public.Branch); err != nil {
		return "", err
	}
	head, err := r.Resolve("refs/heads/" + privateBranch)
	if err != nil {
		return "", err
	}
	if head != "" {
		if in, err := r.IsAncestor(tip, head); err != nil {
			return "", err
		} else if in {
			return "same", SetBase(r, Base{Private: tip, Public: tip})
		}
	}
	if !force {
		return "", &Refusal{Reason: "GitHub's history of " + project + " differs from this one. Look at the difference and line them up on the project's Public page first."}
	}
	if head == "" {
		return "", errors.New("the project has no commits")
	}
	return "lined-up", SetBase(r, Base{Private: head, Public: tip})
}

// LineUpAgain moves the start of the public history to the project's head:
// GitHub's copy is brought in line with it by the next publish. It is for a
// project whose rules changed before anything (more) was published, and only
// works while GitHub is where this project left it.
func LineUpAgain(r gitx.Repo, project, token string) (string, error) {
	base, set := ReadBase(r)
	if !set {
		return LineUp(r, project, token, true)
	}
	privateBranch := branchOf(r)
	rules, err := rulesAtHead(r, privateBranch)
	if err != nil {
		return "", err
	}
	url := rules.Public.GitHub
	if url == "" {
		return "", &Refusal{Reason: "No GitHub address: set github in " + RulesFile}
	}
	rr := remote(r, url, token)
	tip, err := remoteHead(rr, url, rules.Public.Branch)
	if err != nil {
		return "", err
	}
	head, err := r.Resolve("refs/heads/" + privateBranch)
	if err != nil {
		return "", err
	}
	if head == "" {
		return "", errors.New("the project has no commits")
	}
	if tip == "" {
		return "new", SetBase(r, Base{})
	}
	if err := fetchRemote(rr, url, rules.Public.Branch); err != nil {
		return "", err
	}
	// GitHub must be where this project left it, or at a commit that is in
	// the project's own history (pushed there by hand, then brought in here).
	if tip != base.Public && tip != r.Config(cfgPushed) {
		if in, err := r.IsAncestor(tip, head); err != nil || !in {
			return "", &Refusal{Reason: "GitHub has commits that didn't come from here, so " + project + " can't be lined up again."}
		}
	}
	return "lined-up", SetBase(r, Base{Private: head, Public: tip})
}

func branchOf(r gitx.Repo) string {
	b, err := r.Line("symbolic-ref", "--short", "HEAD")
	if err != nil || b == "" {
		return "main"
	}
	return b
}

// Publish builds the public history, checks what is new in it, and pushes it
// to GitHub as a fast-forward. It never forces.
func Publish(r gitx.Repo, project string, o Options) (*Result, error) {
	branch := branchOf(r)
	rules, err := rulesAtHead(r, branch)
	if err != nil {
		return nil, err
	}
	res := &Result{GitHub: rules.Public.GitHub, Branch: rules.Public.Branch, Findings: []Finding{}}
	if res.GitHub == "" {
		return res, &Refusal{Reason: "No GitHub address: set github in " + RulesFile}
	}
	base, ok := ReadBase(r)
	if !ok {
		kind, err := LineUp(r, project, o.Token, false)
		if err != nil {
			return res, err
		}
		res.Base = kind
		base, _ = ReadBase(r)
	} else {
		switch {
		case base.Public == "":
			res.Base = "new"
		case base.Private == base.Public:
			res.Base = "same"
		default:
			res.Base = "lined-up"
		}
	}
	out, err := build(r, o.Who, branch, base)
	if err != nil {
		return res, err
	}
	head := out.Public
	res.PublicHead = head
	for _, p := range out.Kept {
		res.Warnings = append(res.Warnings, p+" is on GitHub but a default rule hides it: kept as GitHub has it. Add \"!/"+p+"\" to the rules to publish it, or a never rule to remove it.")
	}

	rr := remote(r, res.GitHub, o.Token)
	gh, err := remoteHead(rr, res.GitHub, res.Branch)
	if err != nil {
		return res, err
	}
	res.GitHubHead = gh

	// GitHub must be where we left it: our last push, the start, or (lost
	// state) anything already in the public history.
	known := ""
	switch {
	case gh == "":
		if base.Public != "" {
			return res, &Refusal{Reason: "GitHub has no " + res.Branch + " branch any more, but this project's public history continues one. Nothing was pushed."}
		}
	case gh == r.Config(cfgPushed) || gh == base.Public:
		known = gh
	default:
		have, _ := r.Resolve(gh)
		in := false
		if have != "" && head != "" {
			in, _ = r.IsAncestor(gh, head)
		}
		if !in {
			return res, &Refusal{Reason: "GitHub has commits that didn't come from here. Nothing was pushed."}
		}
		known = gh
	}
	if head == "" || head == known {
		res.Note = "Nothing new to publish."
		return res, nil
	}
	n, err := r.Line("rev-list", "--count", head, "^"+known)
	if known == "" {
		n, err = r.Line("rev-list", "--count", head)
	}
	if err != nil {
		return res, err
	}
	fmt.Sscan(n, &res.NewCommits)

	allow := map[string]bool{}
	for _, a := range rules.Public.Allow {
		allow[a] = true
	}
	if text, err := r.Run(nil, "show", "refs/heads/"+branch+":"+AllowFile); err == nil {
		for _, l := range strings.Split(string(text), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				allow[l] = true
			}
		}
	}
	ck := &Checker{Repo: r, Words: o.Words, Allow: allow}
	if res.Findings, err = ck.Check(known, head); err != nil {
		return res, err
	}
	if res.Findings == nil {
		res.Findings = []Finding{}
	}
	if len(res.Findings) > 0 {
		return res, &Refusal{Reason: fmt.Sprintf("The check found %d thing(s) that look private. Nothing was pushed.", len(res.Findings))}
	}
	if o.Dry {
		return res, nil
	}
	// A plain push: GitHub itself refuses anything that isn't a fast-forward.
	if _, err := rr.Run(nil, "push", "-q", "--", res.GitHub, head+":refs/heads/"+res.Branch); err != nil {
		return res, fmt.Errorf("push to GitHub failed: %w", err)
	}
	res.Pushed = true
	if err := r.SetConfig(cfgPushed, head); err != nil {
		return res, err
	}
	_, err = r.Run(nil, "config", "--add", cfgPushedPrivate, out.Private)
	return res, err
}

// FilteredTree returns a commit's tree without the private paths, by the rules
// in that commit.
func FilteredTree(r gitx.Repo, commit string) (string, error) {
	gitDir, err := r.Line("rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	b := &Builder{Repo: r, rules: map[string]*Matcher{}, trees: map[string]string{},
		index: gitDir + "/projectvault-view.index"}
	defer os.Remove(b.index)
	return b.Tree(commit)
}

// MatcherAt returns the rules in force at a commit.
func MatcherAt(r gitx.Repo, commit string) (*Matcher, error) {
	b := &Builder{Repo: r, rules: map[string]*Matcher{}}
	return b.matcherAt(commit)
}
