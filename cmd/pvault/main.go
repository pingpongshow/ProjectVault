// Command pvault checks ProjectVault projects out to this computer and hands
// the work back.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/pingpongshow/projectvault/internal/client"
)

const usage = `pvault: work on ProjectVault projects on this computer.

  pvault login <server-url> [--name DEVICE]   sign this computer in
  pvault list                                 projects on the server
  pvault checkout <name> [dir]                copy a project here to work on
  pvault status                               where this checkout stands
  pvault sync                                 take in the server's changes
  pvault return [-m msg] [--keep]             hand the work back (removes the folder unless --keep)
  pvault publish [name] [--dry-run]           publish to GitHub
  pvault open [name]                          open the project's page
  pvault config [key [value]]                 show or set: server, device, folder

Every command takes --json. Exit codes: 0 ok, 1 error, 2 refused (conflict,
check failed, unresolved).
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("pvault "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "machine-readable output")
	var name, msg *string
	var keep, dry *bool
	switch cmd {
	case "login":
		name = fs.String("name", "", "name of this computer")
	case "return":
		msg = fs.String("m", "", "commit message")
		keep = fs.Bool("keep", false, "keep the local folder")
	case "publish":
		dry = fs.Bool("dry-run", false, "check only, don't push")
	case "list", "checkout", "status", "sync", "open", "config":
	default:
		fmt.Fprintf(stderr, "pvault: unknown command %q\n\n%s", cmd, usage)
		return client.ExitError
	}
	pos, err := parse(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return client.ExitError
	}
	max := map[string]int{"login": 1, "list": 0, "checkout": 2, "status": 0, "sync": 0, "return": 0, "publish": 1, "open": 1, "config": 2}[cmd]
	min := map[string]int{"login": 1, "checkout": 1}[cmd]
	if len(pos) < min || len(pos) > max {
		fmt.Fprintf(stderr, "pvault %s: wrong number of arguments\n\n%s", cmd, usage)
		return client.ExitError
	}
	arg := func(i int) string {
		if i < len(pos) {
			return pos[i]
		}
		return ""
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
	case "checkout":
		res, err = c.Checkout(arg(0), arg(1))
	case "status":
		res, err = c.Status()
	case "sync":
		res, err = c.Sync()
	case "return":
		res, err = c.Return(*msg, *keep)
	case "publish":
		res, err = c.Publish(arg(0), *dry)
	case "open":
		res, err = c.OpenPage(arg(0))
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
	return code
}

func writeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}
