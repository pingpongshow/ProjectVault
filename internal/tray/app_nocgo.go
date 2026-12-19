//go:build darwin && !cgo

package tray

import (
	"errors"

	"github.com/pingpongshow/projectvault/internal/client"
)

// Available reports whether this build has the tray. macOS needs cgo for it.
const Available = false

// Run explains that this build has no tray.
func Run(*client.Client) error {
	return errors.New("this build has no tray: Mac builds with the tray are made on a Mac (cgo); the commands all work")
}
