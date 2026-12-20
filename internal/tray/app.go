//go:build !darwin || cgo

package tray

import (
	_ "embed"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"fyne.io/systray"

	"github.com/pingpongshow/projectvault/internal/client"
)

//go:embed icons/template.png
var templateIcon []byte

//go:embed icons/color.png
var colorIcon []byte

// Available reports whether this build has the tray.
const Available = true

// CheckEvery is how often the tray asks the server how things stand.
var CheckEvery = 5 * time.Minute

type app struct {
	c       *client.Client
	mu      sync.Mutex // one action at a time
	done    chan struct{}
	known   map[string]string // conflicts already told about
	first   bool
	refresh chan struct{}
}

// Run shows the tray until Quit.
func Run(c *client.Client) error {
	c.Out = io.Discard
	c.JSON = true // no text output; results come back as values
	a := &app{c: c, known: map[string]string{}, first: true, refresh: make(chan struct{}, 1)}
	systray.Run(a.ready, func() {})
	return nil
}

func (a *app) ready() {
	if runtime.GOOS == "darwin" {
		systray.SetTemplateIcon(templateIcon, templateIcon)
	} else if runtime.GOOS == "windows" {
		systray.SetIcon(ICO(colorIcon, 64))
	} else {
		systray.SetIcon(colorIcon)
	}
	systray.SetTooltip("ProjectVault")
	go func() {
		t := time.NewTicker(CheckEvery)
		defer t.Stop()
		a.update()
		for {
			select {
			case <-t.C:
			case <-a.refresh:
			}
			a.update()
		}
	}()
}

func (a *app) again() {
	select {
	case a.refresh <- struct{}{}:
	default:
	}
}

// update looks once and rebuilds the menu.
func (a *app) update() {
	o, err := a.c.Look()
	now := Conflicts(o)
	if err == nil {
		for id, project := range now {
			if _, told := a.known[id]; !told && !a.first {
				a.notify(project+" needs attention", "Its return ran into a conflict. Open in Claude, run projectvault sync, fix, and return.")
			}
		}
		a.known = now
		a.first = false
	}
	var cli *CLI
	if exe := InApp(); exe != "" {
		c := LookCLI(exe, CLIDirs())
		cli = &c
	}
	items := Model(o, err, LoginOn(), cli)
	if a.done != nil {
		close(a.done)
	}
	a.done = make(chan struct{})
	systray.ResetMenu()
	for _, it := range items {
		a.add(nil, it)
	}
	title := ""
	if len(now) > 0 {
		title = "!"
	}
	if runtime.GOOS == "darwin" {
		systray.SetTitle(title)
	}
}

func (a *app) add(parent *systray.MenuItem, it Item) {
	if it.Label == "" {
		if parent == nil {
			systray.AddSeparator()
		} else {
			parent.AddSeparator()
		}
		return
	}
	var m *systray.MenuItem
	switch {
	case parent == nil && it.Checkbox:
		m = systray.AddMenuItemCheckbox(it.Label, it.Tooltip, it.Checked)
	case parent == nil:
		m = systray.AddMenuItem(it.Label, it.Tooltip)
	case it.Checkbox:
		m = parent.AddSubMenuItemCheckbox(it.Label, it.Tooltip, it.Checked)
	default:
		m = parent.AddSubMenuItem(it.Label, it.Tooltip)
	}
	if it.Disabled {
		m.Disable()
	}
	for _, ch := range it.Children {
		a.add(m, ch)
	}
	if it.Action != nil {
		act, done := *it.Action, a.done
		go func() {
			for {
				select {
				case <-done:
					return
				case <-m.ClickedCh:
					go a.do(act)
				}
			}
		}()
	}
}

func (a *app) notify(title, msg string) {
	if err := Notify(title, msg); err != nil {
		log.Printf("notification: %v", err)
	}
}

func (a *app) fail(what string, err error) {
	a.notify(what, firstLine(err.Error()))
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

func (a *app) do(act Action) {
	switch act.Kind {
	case DoQuit:
		systray.Quit()
		return
	case DoRefresh:
		a.again()
		return
	case DoFolder:
		if err := OpenFolder(act.Folder); err != nil {
			a.fail("Couldn't open the folder", err)
		}
		return
	case DoClaude:
		if err := OpenClaude(act.Folder); err != nil {
			a.fail("Couldn't open Claude", err)
		}
		return
	case DoHome:
		if err := client.OpenURL(a.c.Config.Server + "/"); err != nil {
			a.fail("Couldn't open the browser", err)
		}
		return
	case DoPage:
		if _, err := a.c.OpenPage(act.Project); err != nil {
			a.fail("Couldn't open the browser", err)
		}
		return
	}
	// The rest change things: one at a time, then look again.
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.again()
	switch act.Kind {
	case DoLogin:
		on := !LoginOn()
		if err := SetLogin(on); err != nil {
			a.fail("Couldn't change Start at login", err)
		}
	case DoCLI:
		exe := InApp()
		if exe == "" {
			return
		}
		p, err := InstallCLI(exe, CLIDirs())
		if err != nil {
			a.fail("Couldn't install the command-line tool", err)
			return
		}
		msg := "projectvault is linked at " + p + "."
		if !OnPath(filepath.Dir(p)) && filepath.Dir(p) != "/usr/local/bin" {
			msg += " Add " + filepath.Dir(p) + " to your PATH."
		}
		a.notify("Command-line tool installed", msg)
	case DoEnd:
		ended, err := a.c.End(act.Project)
		if err != nil {
			a.fail("Couldn't end "+act.Project, err)
			return
		}
		msg := "Nothing was handed back from it."
		for _, e := range ended {
			if e.Branch != "" {
				msg = "Its work is kept on the server as branch " + e.Branch + "."
			}
		}
		a.notify("Ended "+act.Project, msg)
	case DoCheckout:
		res, err := a.c.Checkout(act.Project, "")
		if err != nil {
			a.fail("Couldn't check out "+act.Project, err)
			return
		}
		msg := "In " + res.Dir
		if len(res.Others) > 0 {
			msg += fmt.Sprintf(". Also checked out on %d other computer(s).", len(res.Others))
		}
		a.notify("Checked out "+act.Project, msg)
	case DoReturn, DoEmpty:
		res, err := a.c.In(act.Folder).ReturnWith("", client.ReturnOptions{Empty: act.Kind == DoEmpty})
		if err != nil {
			if client.ExitCode(err) == client.ExitRefused {
				a.notify(act.Project+" wasn't returned", firstLine(err.Error())+" Your work is safe. Open in Claude to sync and fix.")
				return
			}
			a.fail("Couldn't return "+act.Project, err)
			return
		}
		msg := "The server has the work."
		if res.Removed {
			msg += " The local copy was removed."
		} else if res.Emptied {
			msg += " The local folder was emptied and kept."
		} else if res.Kept != "" {
			msg += " The local copy was kept: " + res.Kept
		}
		a.notify("Returned "+act.Project, msg)
	}
}
