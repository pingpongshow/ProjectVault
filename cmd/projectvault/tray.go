package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/pingpongshow/projectvault/internal/client"
	"github.com/pingpongshow/projectvault/internal/tray"
)

// trayCmd runs the menu-bar / tray app, or sets whether it starts at login.
func trayCmd(args []string) int {
	fs := flag.NewFlagSet("projectvault tray", flag.ContinueOnError)
	login := fs.String("login", "", "on or off: start the tray at login")
	if err := fs.Parse(args); err != nil {
		return client.ExitError
	}
	switch *login {
	case "":
	case "on", "off":
		if err := trayLogin(*login == "on"); err != nil {
			fmt.Fprintln(os.Stderr, "projectvault tray:", err)
			return client.ExitError
		}
		fmt.Println("Start at login:", *login)
		return 0
	default:
		fmt.Fprintln(os.Stderr, "projectvault tray: --login takes on or off")
		return client.ExitError
	}
	c, err := client.New()
	if err != nil {
		fmt.Fprintln(os.Stderr, "projectvault tray:", err)
		return client.ExitError
	}
	if home, err := os.UserHomeDir(); err == nil {
		c.Dir = home
	}
	hideConsole()
	if err := tray.Run(c); err != nil {
		fmt.Fprintln(os.Stderr, "projectvault tray:", err)
		return client.ExitError
	}
	return 0
}

func trayLogin(on bool) error { return tray.SetLogin(on) }
