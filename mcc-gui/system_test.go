package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adrg/xdg"
	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
)

// Settings puts the bundled mcc on PATH: installs a copy into ~/.local/bin,
// offers another build of it as an update, and removes it.
func TestCLICommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Linux copy")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	exe, _ := os.Executable()
	// The test binary stands in for the bundled CLI, a Go binary of this module.
	cli := filepath.Join(filepath.Dir(exe), "mcc")
	self, _ := os.ReadFile(exe)
	if err := os.WriteFile(cli, self, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(cli) })
	dest := filepath.Join(home, ".local", "bin", "mcc")

	// click presses the button and waits for the label to change.
	click := func(want string) {
		t.Helper()
		mainthread.Wait(func() { settingsTab.cli.btn.Click() })
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var got string
			mainthread.Wait(func() {
				settle()
				for _, w := range qt.QApplication_TopLevelWidgets() {
					if w.WindowTitle() == cliTitle {
						w.Close()
					}
				}
				got = settingsTab.cli.btn.Text()
			})
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("the button says %q, want %q", got, want)
			}
		}
	}
	label := func() (s string) {
		mainthread.Wait(func() { openSettings(); s = settingsTab.cli.btn.Text() })
		return s
	}

	ui(t, openSettings)
	defer mainthread.Wait(func() { settingsTab.close() })
	if got := label(); got != "Install mcc in PATH" {
		t.Fatalf("button says %q without a copy", got)
	}
	click("Remove mcc")
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, self) {
		t.Fatal("installed copy differs from the bundled mcc")
	}

	// Another build of the CLI, as left by an older AppImage.
	os.WriteFile(dest, append(slices.Clone(self), 0), 0o755)
	if got := label(); got != "Update mcc" {
		t.Fatalf("button says %q for another build", got)
	}
	click("Remove mcc")
	click("Install mcc in PATH")
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("remove left the copy")
	}
}

// Settings makes a portable copy open the web UI's links, says when another
// copy or an AppImage tool's entry does, and undoes only its own.
func TestRouterLinksRow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("desktop entries")
	}
	for _, p := range []string{"xdg-mime", "update-desktop-database"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(err)
		}
	}
	dir := t.TempDir()
	t.Cleanup(xdg.Reload) // after the variables are back
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_DATA_DIRS", filepath.Join(dir, "system"))
	os.MkdirAll(filepath.Join(dir, "config"), 0o755)
	xdg.Reload()
	image := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Setenv("APPIMAGE", image(`mcc 100% $x.AppImage`))

	ui(t, func() {
		openSettings()
		defer func() { settingsTab.close() }()
		check := func(when, status, action string) {
			t.Helper()
			openSettings()
			r := settingsTab.links
			if r.status.Text() != status || r.btn.Text() != action || r.btn.IsVisibleTo(r.w) != (action != "") {
				t.Errorf("%s: %q with button %q", when, r.status.Text(), r.btn.Text())
			}
		}
		// click waits for the button to come back.
		click := func() {
			settingsTab.links.btn.Click()
			for deadline := time.Now().Add(5 * time.Second); !settingsTab.links.btn.IsEnabled(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Error("the button didn't come back")
					return
				}
				settle()
			}
		}
		check("at first", "No application opens them", "Open with this app")
		click()
		check("registered", "Open with this app", "Remove")

		os.Setenv("APPIMAGE", image("mcc-new.AppImage"))
		check("another version", "Open with another copy of this app", "Open with this copy")
		click()
		check("registered again", "Open with this app", "Remove")
		click()
		check("removed", "No application opens them", "Open with this app")

		// Entries of other tools, for this AppImage and for another program.
		entry := func(name, run string) {
			apps := filepath.Join(dir, "data", "applications")
			os.WriteFile(filepath.Join(apps, "tool.desktop"), []byte("[Desktop Entry]\nType=Application\nName="+name+
				"\nExec="+run+" %u\nMimeType=x-scheme-handler/mcrouter;\nActions=x;\n[Desktop Action x]\nName=Other\nExec=other\n"), 0o644)
			exec.Command("update-desktop-database", apps).Run()
		}
		entry(appName, "env DESKTOPINTEGRATION=1 "+os.Getenv("APPIMAGE"))
		check("integrated", "Open with this app", "")
		entry("Router", image("router"))
		check("another program", "Open with Router", "Open with this app")
		click()
		check("taken over", "Open with this app", "Remove")
		click()
		check("given back", "Open with Router", "Open with this app")

		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.IsVisible() && strings.HasPrefix(w.WindowTitle(), "Error") {
				t.Error("an error showed")
				w.Close()
			}
		}
	})
}
