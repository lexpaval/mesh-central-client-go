package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// On a computer without any client every kind of route says what's missing.
func TestNoClient(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("goes by PATH and xdg-mime")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "xdg-mime"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", dir)
	t.Setenv("BROWSER", "")
	ui(t, func() {
		saveCustomPresets([]routePreset{
			{Name: "WinBox", Port: 8291, Open: "program", Program: "winbox"},
			{Name: "Share", Port: 445, Open: "link", Scheme: "smb"},
			{Name: "Syslog", Port: 514, UDP: true, Open: "link", Scheme: "syslog"},
		})
		defer saveCustomPresets(nil)
		for _, tc := range []struct {
			port int
			udp  bool
			app  string
			want string
		}{
			{22, false, "", "OpenSSH's ssh isn't"},
			{22, false, meshcentral.AppSCP, "OpenSSH's sftp isn't"},
			{3389, false, "", "opens rdp:// links. Install an RDP client"},
			{80, false, "", "opens http:// links. Install a web browser"},
			{443, false, "", "opens https:// links. Install a web browser"},
			{9000, false, "", "opens http:// links"},
			{5900, false, "", "opens vnc:// links. Install a VNC client"},
			{21, false, "ftp", "opens ftp:// links. Install one"},
			{23, false, "telnet", "opens telnet:// links"},
			{445, false, "", "opens smb:// links"},
			{514, true, "", "opens syslog:// links"},
			{8291, false, "", "WinBox: winbox isn't"},
		} {
			ar := &activeRoute{route: &meshcentral.Route{NodeID: "n", LocalPort: 40000, RemotePort: tc.port, UDP: tc.udp}, app: tc.app}
			if err := ar.open(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s %q: %v", portLabel(tc.port, tc.udp), tc.app, err)
			}
		}
		named := noClient(&activeRoute{route: &meshcentral.Route{LocalPort: 40000, RemotePort: 9000}, app: "nosuch"})
		if !strings.Contains(named, `opens "nosuch" links`) || !strings.Contains(named, "to 127.0.0.1:40000") || !strings.Contains(named, "preset named nosuch") {
			t.Errorf("unknown app: %q", named)
		}
		// A browser that isn't the default one will do.
		if has, _ := schemeApp("https"); has {
			t.Error("found a browser")
		}
		os.WriteFile(filepath.Join(dir, "firefox"), []byte("#!/bin/sh\n"), 0o755)
		if has, _ := schemeApp("https"); !has {
			t.Error("didn't find the browser")
		}
		// Without xdg-mime there's no telling.
		os.Remove(filepath.Join(dir, "xdg-mime"))
		if _, known := schemeApp("rdp"); known {
			t.Error("knows without xdg-mime")
		}
	})
}

// macOS's open says what's wrong in its output.
func TestOpenFailed(t *testing.T) {
	missing, exit := noApp("rdp"), errors.New("exit status 1")
	for out, want := range map[string]string{
		`No application knows how to open URL rdp://x (Error Domain=NSOSStatusErrorDomain Code=-10814 "kLSApplicationNotFoundErr")`: "Install an RDP client.",
		"Unable to find application named 'WinBox.app'":     "Install an RDP client.",
		"The file /Applications/WinBox.app does not exist.": "Install an RDP client.",
		"LSOpenURLsWithRole() failed with error -610":       "open: exit status 1: LSOpenURLsWithRole() failed with error -610",
	} {
		if err := openFailed(out, exit, missing); !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", out, err)
		}
	}
}

// What fails after a launcher started still shows.
func TestLauncherFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs sh")
	}
	const said = "No application knows how to open it"
	ui(t, func() {
		if err := startLauncher(exec.Command("sh", "-c", "echo "+said+" >&2; exit 1"), func(out string, err error) error {
			return openFailed(out, err, errors.New("missing: "+out))
		}); err != nil {
			t.Error(err)
		}
	})
	for range 100 {
		found := false
		mainthread.Wait(func() {
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.WindowTitle() == "Error" && w.IsVisible() && qt.UnsafeNewQMessageBox(w.UnsafePointer()).Text() == "missing: "+said {
					found = true
					w.Close()
				}
			}
		})
		if found {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the failure didn't show")
}

func TestShellLine(t *testing.T) {
	args := []string{"sftp", "-P", "40000", "-o", "User=a;b", "[::1]"}
	if got := shellLine(args, "linux"); got != `sftp -P 40000 -o 'User=a;b' '[::1]'` {
		t.Errorf("quoted %s", got)
	}
	if got := shellLine(args, "windows"); got != "sftp -P 40000 -o User=a;b [::1]" {
		t.Errorf("Windows %s", got)
	}
	if got := shellLine([]string{"ssh", "it's"}, "darwin"); got != `ssh 'it'\''s'` {
		t.Errorf("a quote %s", got)
	}
	if got := terminalScript([]string{"ssh", "-l", `a"$b\`}); got != `tell application "Terminal" to do script "ssh -l 'a\"$b\\'"` {
		t.Errorf("script %s", got)
	}
}
