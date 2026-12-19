package tray

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pingpongshow/projectvault/internal/client"
)

// The desktop's own tools: file manager, terminal, notifications, login items.

func run(cmd *exec.Cmd) error {
	client.HideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %v %s", filepath.Base(cmd.Path), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// OpenFolder shows a folder in the file manager.
func OpenFolder(dir string) error {
	switch runtime.GOOS {
	case "darwin":
		return run(exec.Command("open", dir))
	case "windows":
		// Explorer answers 1 even when it worked.
		cmd := exec.Command("explorer", dir)
		_ = cmd.Start()
		return nil
	}
	return run(exec.Command("xdg-open", dir))
}

// ClaudeCommand returns the command that opens a terminal in dir running
// Claude Code.
func ClaudeCommand(goos, dir string, have func(string) bool) (*exec.Cmd, error) {
	switch goos {
	case "darwin":
		// The folder is passed as an argument, never inside the script.
		return exec.Command("osascript",
			"-e", "on run argv",
			"-e", `tell application "Terminal"`,
			"-e", "activate",
			"-e", `do script "cd " & quoted form of (item 1 of argv) & " && claude"`,
			"-e", "end tell",
			"-e", "end run",
			dir), nil
	case "windows":
		return exec.Command("cmd", "/c", "start", "Claude", "/D", dir, "cmd", "/k", "claude"), nil
	}
	shell := []string{"bash", "-lc", "claude; exec bash"}
	switch {
	case have("gnome-terminal"):
		return exec.Command("gnome-terminal", append([]string{"--working-directory=" + dir, "--"}, shell...)...), nil
	case have("konsole"):
		return exec.Command("konsole", append([]string{"--workdir", dir, "-e"}, shell...)...), nil
	case have("x-terminal-emulator"), have("xterm"):
		name := "x-terminal-emulator"
		if !have(name) {
			name = "xterm"
		}
		cmd := exec.Command(name, append([]string{"-e"}, shell...)...)
		cmd.Dir = dir
		return cmd, nil
	}
	return nil, errors.New("no terminal found (gnome-terminal, konsole, x-terminal-emulator or xterm)")
}

func have(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// OpenClaude opens a terminal in dir running Claude Code.
func OpenClaude(dir string) error {
	cmd, err := ClaudeCommand(runtime.GOOS, dir, have)
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return run(cmd)
	}
	return cmd.Start()
}

// Notify shows a system notification. Texts go in as arguments or
// environment, never into a script.
func Notify(title, msg string) error {
	switch runtime.GOOS {
	case "darwin":
		return run(exec.Command("osascript",
			"-e", "on run argv",
			"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
			"-e", "end run",
			title, msg))
	case "windows":
		cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", toastScript)
		cmd.Env = append(os.Environ(), "PV_TITLE="+title, "PV_TEXT="+msg)
		return run(cmd)
	}
	return run(exec.Command("notify-send", "--app-name=ProjectVault", title, msg))
}

const toastScript = `[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] > $null
$t = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)
$n = $t.GetElementsByTagName('text')
$n.Item(0).AppendChild($t.CreateTextNode($env:PV_TITLE)) > $null
$n.Item(1).AppendChild($t.CreateTextNode($env:PV_TEXT)) > $null
$app = '{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe'
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($app).Show([Windows.UI.Notifications.ToastNotification]::new($t))`

// ---- start at login

const (
	launchLabel = "com.pingpongshow.projectvault.tray"
	runKey      = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	runValue    = "ProjectVault"
)

// LoginPaths are where the login entry goes; tests point them elsewhere.
type LoginPaths struct {
	Home string // the user's home folder
	Exe  string // this program
}

func defaultPaths() (LoginPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return LoginPaths{}, err
	}
	exe, err := os.Executable()
	if err != nil {
		return LoginPaths{}, err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return LoginPaths{Home: home, Exe: exe}, nil
}

// LoginFile is the file that starts the tray at login on macOS and Linux.
func (p LoginPaths) LoginFile(goos string) string {
	if goos == "darwin" {
		return filepath.Join(p.Home, "Library", "LaunchAgents", launchLabel+".plist")
	}
	return filepath.Join(p.Home, ".config", "autostart", "projectvault-tray.desktop")
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// LoginText is the content of LoginFile.
func (p LoginPaths) LoginText(goos string) string {
	if goos == "darwin" {
		return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>` + launchLabel + `</string>
  <key>ProgramArguments</key>
  <array><string>` + xmlEscape(p.Exe) + `</string><string>tray</string></array>
  <key>RunAtLoad</key><true/>
  <key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`
	}
	exe := strings.ReplaceAll(p.Exe, `"`, `\"`)
	return "[Desktop Entry]\nType=Application\nName=ProjectVault\nComment=Checkouts of ProjectVault projects\nExec=\"" + exe + "\" tray\nX-GNOME-Autostart-enabled=true\n"
}

// LoginOn reports whether the tray starts at login.
func LoginOn() bool {
	p, err := defaultPaths()
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return run(exec.Command("reg", "query", runKey, "/v", runValue)) == nil
	}
	_, err = os.Stat(p.LoginFile(runtime.GOOS))
	return err == nil
}

// SetLogin turns starting at login on or off.
func SetLogin(on bool) error {
	p, err := defaultPaths()
	if err != nil {
		return err
	}
	return p.set(runtime.GOOS, on)
}

func (p LoginPaths) set(goos string, on bool) error {
	if goos == "windows" {
		if on {
			return run(exec.Command("reg", "add", runKey, "/v", runValue, "/t", "REG_SZ", "/d", `"`+p.Exe+`" tray`, "/f"))
		}
		if run(exec.Command("reg", "query", runKey, "/v", runValue)) != nil {
			return nil
		}
		return run(exec.Command("reg", "delete", runKey, "/v", runValue, "/f"))
	}
	f := p.LoginFile(goos)
	if !on {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	return os.WriteFile(f, []byte(p.LoginText(goos)), 0o644)
}
