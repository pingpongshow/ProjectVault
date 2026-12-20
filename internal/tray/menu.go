// Package tray is the small menu-bar / tray app: this computer's checkouts and
// one-click actions on them. Browsing stays in the server's web page.
package tray

import (
	"runtime"
	"sort"
	"strings"

	"github.com/pingpongshow/projectvault/internal/client"
)

// Action kinds.
const (
	DoReturn   = "return"
	DoEmpty    = "return-empty" // return, keep the folder, delete what's inside
	DoFolder   = "folder"
	DoClaude   = "claude"
	DoPage     = "page" // a project's web page
	DoCheckout = "checkout"
	DoHome     = "home" // the server's web page
	DoRefresh  = "refresh"
	DoLogin    = "login" // start at login on/off
	DoCLI      = "cli"   // link the command-line tool
	DoEnd      = "end"   // end a checkout whose folder is gone
	DoQuit     = "quit"
)

// Action is what a menu item does.
type Action struct {
	Kind    string
	Project string
	Folder  string
}

// Item is one menu entry; Children make it a submenu. Label "" is a separator.
type Item struct {
	Label    string
	Tooltip  string
	Disabled bool
	Checked  bool
	Checkbox bool
	Action   *Action
	Children []Item
}

// FolderWord is what the file manager is called here.
func FolderWord() string {
	switch runtime.GOOS {
	case "darwin":
		return "Open in Finder"
	case "windows":
		return "Open in Explorer"
	}
	return "Open folder"
}

// Model builds the menu from what the server and the folders said. err is the
// error of the last look, if it failed.
// cli is the Mac app's command-line tool; nil elsewhere.
func Model(o *client.Overview, err error, loginOn bool, cli *CLI) []Item {
	var items []Item
	switch {
	case err != nil:
		msg := "Can't reach the server"
		if e := err.Error(); strings.HasPrefix(e, "not signed in") || strings.HasPrefix(e, "no token") {
			msg = "Not signed in: run projectvault login"
		}
		items = append(items, Item{Label: msg, Tooltip: err.Error(), Disabled: true})
	case len(o.Mine) == 0:
		items = append(items, Item{Label: "Nothing checked out here", Disabled: true})
	default:
		items = append(items, Item{Label: "Checked out here", Disabled: true})
		for _, m := range o.Mine {
			items = append(items, checkoutItem(m))
		}
	}
	if err == nil {
		items = append(items, Item{}, checkoutMenu(o))
	}
	items = append(items,
		Item{},
		Item{Label: "Open web page", Action: &Action{Kind: DoHome}, Disabled: o == nil || o.Server == ""},
		Item{Label: "Refresh", Action: &Action{Kind: DoRefresh}},
		Item{Label: "Start at login", Checkbox: true, Checked: loginOn, Action: &Action{Kind: DoLogin}},
	)
	if cli != nil {
		if cli.Linked != "" {
			items = append(items, Item{Label: "Command-line tool: " + cli.Linked, Disabled: true})
		} else {
			items = append(items, Item{Label: "Install command-line tool", Action: &Action{Kind: DoCLI},
				Tooltip: "Link projectvault into /usr/local/bin or ~/.local/bin, for the terminal and Claude Code"})
		}
	}
	items = append(items, Item{Label: "Quit", Action: &Action{Kind: DoQuit}})
	return items
}

func checkoutItem(m client.Mine) Item {
	it := Item{Label: m.Project + " — " + m.Label(), Tooltip: m.Folder}
	if !m.Missing {
		it.Children = append(it.Children,
			Item{Label: "Return", Action: &Action{Kind: DoReturn, Project: m.Project, Folder: m.Folder},
				Tooltip: "Hand the work back to the server and remove this copy"},
			Item{Label: "Return, keep empty folder", Action: &Action{Kind: DoEmpty, Project: m.Project, Folder: m.Folder},
				Tooltip: "Hand the work back and delete the files, but keep the folder (for a Claude session working in it)"},
			Item{Label: FolderWord(), Action: &Action{Kind: DoFolder, Project: m.Project, Folder: m.Folder}},
			Item{Label: "Open in Claude", Action: &Action{Kind: DoClaude, Project: m.Project, Folder: m.Folder},
				Tooltip: "A terminal in this folder, running claude"},
		)
	} else {
		it.Children = append(it.Children,
			Item{Label: "The folder isn't here any more", Disabled: true},
			Item{Label: "End", Action: &Action{Kind: DoEnd, Project: m.Project},
				Tooltip: "Close this checkout; work the server has from it is kept as a branch"})
	}
	it.Children = append(it.Children, Item{Label: "Open web page", Action: &Action{Kind: DoPage, Project: m.Project}})
	return it
}

func checkoutMenu(o *client.Overview) Item {
	here := map[string]bool{}
	for _, m := range o.Mine {
		here[m.Project] = true
	}
	menu := Item{Label: "Check out"}
	var names []string
	for _, p := range o.Projects {
		if !here[p.Name] {
			names = append(names, p.Name)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		menu.Children = append(menu.Children, Item{Label: n, Action: &Action{Kind: DoCheckout, Project: n}})
	}
	if len(menu.Children) == 0 {
		menu.Children = []Item{{Label: "Nothing else to check out", Disabled: true}}
	}
	return menu
}

// Conflicts returns the checkouts that need attention, by checkout id.
func Conflicts(o *client.Overview) map[string]string {
	out := map[string]string{}
	if o == nil {
		return out
	}
	for _, m := range o.Mine {
		if m.State == "conflict" {
			out[m.Checkout] = m.Project
		}
	}
	return out
}
