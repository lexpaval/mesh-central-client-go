package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
)

// Starting the clients routes and links open with. Whatever the client and
// the system, a missing one says so instead of doing nothing.

// clientHints say what kind of client to install for links nothing opens,
// without recommending one.
var clientHints = map[string]string{
	"http":  "Install a web browser, or set the default one.",
	"https": "Install a web browser, or set the default one.",
	"rdp":   "Install an RDP client.",
	"sftp":  "Install an SFTP client.",
	"vnc":   "Install a VNC client that registers them.",
}

// noApp is the error for scheme:// links no application opens.
func noApp(scheme string) error {
	hint := clientHints[scheme]
	if hint == "" {
		hint = "Install one that does."
	}
	if scheme != "http" && scheme != "https" { // only routes open these
		hint += " The route is running, Copy gives what to connect with."
	}
	return fmt.Errorf("No application on this computer opens %s:// links. %s", scheme, hint)
}

// noProgram is the error for a preset's program that isn't there.
func noProgram(p routePreset) error {
	return fmt.Errorf("%s: %s isn't on this computer. Install it, or change the route preset in Settings. The route is running, Copy gives its address.", p.Name, p.Program)
}

// notFound says whether starting a program failed for want of it.
func notFound(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

// schemeApp says whether an application is registered for scheme:// links,
// if the system tells. For Windows see launch_windows.go, macOS only tells
// by opening one.
var schemeApp = func(scheme string) (has, known bool) {
	if runtime.GOOS != "linux" {
		return false, false
	}
	out, err := exec.Command("xdg-mime", "query", "default", "x-scheme-handler/"+scheme).Output()
	if err != nil {
		return false, false
	}
	if len(bytes.TrimSpace(out)) > 0 {
		return true, true
	}
	// xdg-open finds a browser without a default one too.
	return (scheme == "http" || scheme == "https") && (os.Getenv("BROWSER") != "" ||
		slices.ContainsFunc([]string{"x-www-browser", "firefox", "chromium", "chromium-browser", "google-chrome"}, func(b string) bool {
			_, err := exec.LookPath(b)
			return err == nil
		})), true
}

// openURL opens a link in its default application. macOS gets it through
// open, QUrl would reencode Microsoft's rdp:// form.
func openURL(u *url.URL) error {
	if runtime.GOOS == "darwin" {
		return startLauncher(exec.Command("open", u.String()), func(out string, err error) error {
			return openFailed(out, err, noApp(u.Scheme))
		})
	}
	if has, known := schemeApp(u.Scheme); known && !has {
		return noApp(u.Scheme)
	}
	return launchURL(u)
}

// launchURL opens a link an application is registered for.
func launchURL(u *url.URL) error {
	q := qt.NewQUrl3(u.String())
	defer q.Delete()
	if !qt.QDesktopServices_OpenUrl(q) {
		return noApp(u.Scheme)
	}
	return nil
}

// openFailed is the error for macOS's open failing with out: missing if it
// found no application, else what it said.
func openFailed(out string, err, missing error) error {
	for _, s := range []string{"No application knows how to open", "kLSApplicationNotFoundErr", "Unable to find application", "does not exist"} {
		if strings.Contains(out, s) {
			return missing
		}
	}
	return fmt.Errorf("open: %w: %s", err, out)
}

// startLauncher runs one of macOS's launchers, open or osascript. They tell
// how it went when they exit, after a permission prompt at times, so a
// failure shows later, as what failed makes of its output.
func startLauncher(cmd *exec.Cmd, failed func(out string, err error) error) error {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			err = failed(strings.TrimSpace(out.String()), err)
			mainthread.Start(func() { showError(err) })
		}
	}()
	return nil
}

// openProgram runs a preset's program for a route.
func openProgram(p routePreset, cmd *exec.Cmd) error {
	if runtime.GOOS == "darwin" && cmd.Args[0] == "open" { // an app bundle
		return startLauncher(cmd, func(out string, err error) error { return openFailed(out, err, noProgram(p)) })
	}
	err := startCommand(cmd)
	if err != nil && notFound(err) {
		return noProgram(p)
	} else if err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}
	return nil
}

// openRDP runs Windows' own client, which doesn't register rdp://, or
// opens the link elsewhere.
func openRDP(ar *activeRoute) error {
	if runtime.GOOS != "windows" {
		return openURL(rdpURL(ar.route, runtime.GOOS))
	}
	err := startCommand(exec.Command("mstsc", "/v:"+localAddr(ar.route)))
	if err != nil && notFound(err) {
		return errors.New("Remote Desktop Connection (mstsc) isn't on this computer. Install it, or connect another RDP client: the route is running, Copy gives its address.")
	}
	return err
}

// openSFTP opens an SFTP route in the system's application for sftp:// links
// (WinSCP, FileZilla, a file manager), or OpenSSH's sftp in a terminal.
func openSFTP(ar *activeRoute) error {
	if has, _ := schemeApp("sftp"); has {
		return launchURL(sftpURL(ar))
	}
	return openTerminal(sftpArgs(ar.route, ar.user))
}

// terminals are tried in order on Linux, with the flag that runs a command.
var terminals = [][]string{
	{"xdg-terminal-exec"}, {"x-terminal-emulator", "-e"}, {"ptyxis", "--"}, {"gnome-terminal", "--"},
	{"konsole", "-e"}, {"xfce4-terminal", "-x"}, {"alacritty", "-e"}, {"kitty"}, {"foot"}, {"xterm", "-e"},
}

// openTerminal runs args, one of OpenSSH's clients, in a new terminal window.
func openTerminal(args []string) error {
	// Without it the terminal would close again at once.
	if _, err := exec.LookPath(args[0]); err != nil {
		hint := "Install the OpenSSH client."
		if runtime.GOOS == "windows" {
			hint = "Add OpenSSH Client under Optional features in Windows' settings."
		}
		return fmt.Errorf("OpenSSH's %s isn't on this computer. %s The route is running, Copy gives the command.", args[0], hint)
	}
	switch runtime.GOOS {
	case "windows": // a console program started from a GUI gets its own window
		return startCommand(exec.Command(args[0], args[1:]...))
	case "darwin":
		return startLauncher(exec.Command("osascript", "-e", terminalScript(args), "-e", `tell application "Terminal" to activate`), func(out string, err error) error {
			return fmt.Errorf("Unable to open Terminal, Copy gives the command to run there: %w: %s", err, out)
		})
	}
	for _, t := range terminals {
		if _, err := exec.LookPath(t[0]); err == nil {
			return startCommand(exec.Command(t[0], append(t[1:], args...)...))
		}
	}
	return errors.New("No terminal application found on this computer. Install one. The route is running, Copy gives the command.")
}

// terminalScript has macOS's Terminal run args, through the user's shell.
func terminalScript(args []string) string {
	line := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(shellLine(args, "darwin"))
	return `tell application "Terminal" to do script "` + line + `"`
}

// shellLine is args as typed in a shell. What it would expand is quoted, such
// as the brackets of an IPv6 address in zsh. Windows' shells take the few
// characters ssh's arguments have as they are, and cmd knows no single quotes.
func shellLine(args []string, goos string) string {
	if goos == "windows" {
		return strings.Join(args, " ")
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		if quoted[i] = a; a == "" || strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-:=@/%") != "" {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(quoted, " ")
}

// startConsole starts external clients on Windows instead, see launch_windows.go.
var startConsole func(*exec.Cmd) error

func startCommand(cmd *exec.Cmd) error {
	if startConsole != nil {
		return startConsole(cmd)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Reap external clients without blocking the UI while their windows are open.
	go func() { _ = cmd.Wait() }()
	return nil
}
