// Command projectvault is ProjectVault in one program: the server
// (projectvault serve), the commands that check projects out to a computer and
// hand the work back, and a small tray app (projectvault tray).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/pingpongshow/projectvault/internal/client"
)

const usage = `projectvault: work on ProjectVault projects on this computer.

  projectvault login <server-url> [--name DEVICE]  sign this computer in
  projectvault list                                projects on the server
  projectvault checkout <name> [dir] [--lean]      copy a project here to work on; --lean leaves files over 20 MB on the server
  projectvault checkouts                           what this computer has checked out
  projectvault status [name]                       where this checkout stands
  projectvault sync [name]                         take in the server's changes
  projectvault return [name] [-m msg] [--keep|--empty]
                                                   hand the work back: removes the folder; --keep leaves it as it is;
                                                   --empty deletes what's inside and keeps the empty folder
                                                   (status, sync and return work in the checkout you're in, or the one named)
  projectvault end <name>                          end a checkout whose folder is gone (its work is kept on the server)
  projectvault publish [name] [--dry-run]          publish to GitHub
  projectvault publish [name] --line-up-again      start the public history over from the project as it is now (then a dry run)
  projectvault import <folder|zip> [--name N] [--git-dir DIR] [--unsure private|leave] [--dry-run]
          [--never PATTERN ...] [--github URL]
                                                   bring a project in, with its history and private files
  projectvault import --each <folder> [...]        import every folder and zip in a folder
  projectvault open [name]                         open the project's web page
  projectvault config [key [value]]                show or set: server, device, folder
  projectvault tray [--login on|off]               the menu-bar / tray app
  projectvault serve                               run the server (in its container)
  projectvault admin pending | approve CODE        approve a sign-in, inside the server's container

Every command takes --json. Exit codes: 0 ok; 1 error (something failed: the
message says what); 2 refused (nothing was changed or lost, and the message says
what to do first: fix a conflict, answer a question, allow a check finding).
`

var version = "dev"

func main() {
	args := os.Args[1:]
	// Opened as ProjectVault.app: its Info.plist sets PROJECTVAULT_APP, and
	// older macOS versions add a -psn_ argument.
	if os.Getenv("PROJECTVAULT_APP") == "1" && (len(args) == 0 || strings.HasPrefix(args[0], "-psn_")) {
		os.Exit(trayCmd(nil))
	}
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			os.Exit(serve(args[1:]))
		case "admin":
			os.Exit(admin(args[1:]))
		case "tray":
			os.Exit(trayCmd(args[1:]))
		case "version", "--version", "-version":
			fmt.Println(version)
			return
		}
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("projectvault "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "machine-readable output")
	var name, msg *string
	var keep, empty, dry *bool
	var gitDir, unsure *string
	var each *bool
	var again *bool
	var never []string
	var github *string
	var lean *bool
	switch cmd {
	case "login":
		name = fs.String("name", "", "name of this computer")
	case "return":
		msg = fs.String("m", "", "commit message")
		keep = fs.Bool("keep", false, "keep the local folder")
		empty = fs.Bool("empty", false, "delete what's inside the local folder but keep the folder")
	case "publish":
		dry = fs.Bool("dry-run", false, "check only, don't push")
		again = fs.Bool("line-up-again", false, "start the public history over from the project as it is now, then show a dry run")
	case "import":
		name = fs.String("name", "", "project name (default: the folder's name)")
		gitDir = fs.String("git-dir", "", "a separate git folder with the history")
		unsure = fs.String("unsure", "", "for items that need a choice: private or leave")
		dry = fs.Bool("dry-run", false, "report only, send nothing")
		each = fs.Bool("each", false, "import every folder and .zip inside the folder given")
		fs.Var((*listFlag)(&never), "never", "a never-public rule (gitignore pattern); may be repeated")
		github = fs.String("github", "", "the public GitHub repository, if the history doesn't name it")
	case "checkout":
		lean = fs.Bool("lean", false, "leave files over 20 MB on the server")
	case "end":
	case "list", "checkouts", "status", "sync", "open", "config":
	default:
		fmt.Fprintf(stderr, "projectvault: unknown command %q\n\n%s", cmd, usage)
		return client.ExitError
	}
	pos, err := parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return client.ExitError
	}
	max := map[string]int{"login": 1, "list": 0, "checkouts": 0, "checkout": 2, "status": 1, "sync": 1, "return": 1, "publish": 1, "open": 1, "config": 2, "import": 1, "end": 1}[cmd]
	min := map[string]int{"login": 1, "checkout": 1, "import": 1, "end": 1}[cmd]
	if len(pos) < min || len(pos) > max {
		fmt.Fprintf(stderr, "projectvault %s: wrong number of arguments\n\n%s", cmd, usage)
		return client.ExitError
	}
	arg := func(i int) string {
		if i < len(pos) {
			return pos[i]
		}
		return ""
	}

	if cmd == "return" && *keep && *empty {
		return fail(stdout, stderr, *jsonOut, errors.New("--keep and --empty don't go together: --keep leaves the files, --empty deletes them and keeps the folder"))
	}

	c, err := client.New()
	if err != nil {
		return fail(stdout, stderr, *jsonOut, err)
	}
	c.JSON = *jsonOut
	c.Out = stdout

	var res any
	switch cmd {
	case "login":
		res, err = c.Login(arg(0), *name)
	case "list":
		res, err = c.List()
	case "checkouts":
		res, err = c.Checkouts()
	case "checkout":
		res, err = c.CheckoutWith(arg(0), arg(1), client.CheckoutOptions{Lean: *lean})
	case "status", "sync", "return":
		cc := c
		if arg(0) != "" {
			if cc, err = c.ByName(arg(0)); err != nil {
				break
			}
		}
		switch cmd {
		case "status":
			res, err = cc.Status()
		case "sync":
			res, err = cc.Sync()
		default:
			res, err = cc.ReturnWith(*msg, client.ReturnOptions{Keep: *keep, Empty: *empty})
		}
	case "publish":
		if *again {
			res, err = c.LineUpAgain(arg(0))
		} else {
			res, err = c.Publish(arg(0), *dry)
		}
	case "end":
		res, err = c.End(arg(0))
	case "open":
		res, err = c.OpenPage(arg(0))
	case "import":
		if *unsure != "" && *unsure != "private" && *unsure != "leave" {
			return fail(stdout, stderr, *jsonOut, errors.New("--unsure is private or leave"))
		}
		o := client.ImportOptions{Name: *name, GitDir: *gitDir, Unsure: *unsure, Dry: *dry, Never: never, GitHub: *github}
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "github" {
				o.GitHubSet = true
			}
		})
		if !*jsonOut && isTerminal(os.Stdin) {
			o.Ask = client.AskOnTerminal(os.Stdin, stdout)
		}
		if *each {
			if *name != "" || *gitDir != "" {
				return fail(stdout, stderr, *jsonOut, errors.New("--name and --git-dir are for one project, not --each"))
			}
			res, err = c.ImportEach(arg(0), o)
		} else {
			res, err = c.Import(arg(0), o)
		}
	case "config":
		var v *string
		if len(pos) == 2 {
			v = &pos[1]
		}
		res, err = c.ConfigCmd(arg(0), v)
	}
	if err != nil {
		return fail(stdout, stderr, *jsonOut, err)
	}
	if *jsonOut {
		writeJSON(stdout, res)
	}
	return 0
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// parse lets flags come before, between or after the other arguments.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		if len(args) > len(rest) && args[len(args)-len(rest)-1] == "--" {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

func fail(stdout, stderr io.Writer, jsonOut bool, err error) int {
	code := client.ExitCode(err)
	if jsonOut {
		out := map[string]any{"error": err.Error(), "exit": code}
		var ce *client.Error
		if errors.As(err, &ce) && ce.Result != nil {
			out["result"] = ce.Result
		}
		writeJSON(stdout, out)
		return code
	}
	fmt.Fprintln(stderr, err.Error())
	if h := hint(err); h != "" {
		fmt.Fprintln(stderr, h)
	}
	return code
}

// hint says what to do about errors that come from below, worded for people.
func hint(err error) string {
	m := err.Error()
	switch {
	case strings.Contains(m, "connection refused"), strings.Contains(m, "no route to host"),
		strings.Contains(m, "i/o timeout"), strings.Contains(m, "no such host"), strings.Contains(m, "network is unreachable"):
		return "Can't reach the ProjectVault server. Is it running, and is this computer on its network? projectvault config server shows the address used."
	case strings.Contains(m, "Could not resolve host"), strings.Contains(m, "Failed to connect"):
		return "git couldn't reach the ProjectVault server. Is it running? projectvault config server shows the address used."
	case strings.Contains(m, "Authentication failed"), strings.Contains(m, "401"):
		return "The server didn't take this computer's token: run projectvault login <server-url> again, then approve it under Settings on the web page."
	}
	return ""
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
