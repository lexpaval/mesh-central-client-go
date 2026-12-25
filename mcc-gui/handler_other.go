//go:build !windows && !darwin

package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adrg/xdg"
)

// The app's own desktop entry for mcrouter:// links, beside the one an
// AppImage tool or a package may add for the app itself.
const linkEntry = appID + "-mcrouter.desktop"

func linkEntryPath() string { return filepath.Join(xdg.DataHome, "applications", linkEntry) }

// execQuote is path in a desktop entry's Exec: quoted, then the string
// escape applied on top of it, and % doubled so it isn't a field code.
func execQuote(path string) string {
	return `"` + strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`).Replace(path) + `"`
}

func linksSupported() bool { return true }

// routerLinkHandler is what the desktop opens mcrouter:// links with.
func routerLinkHandler() linkHandler {
	out, _ := exec.Command("xdg-mime", "query", "default", "x-scheme-handler/mcrouter").Output()
	id := strings.TrimSpace(string(out))
	if id == "" {
		return linkHandler{}
	}
	for _, dir := range append([]string{xdg.DataHome}, xdg.DataDirs...) {
		b, err := os.ReadFile(filepath.Join(dir, "applications", id))
		if err != nil {
			continue
		}
		var name, run string
		for line := range strings.Lines(string(b)) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
			switch {
			case k == "Name" && name == "": // the entry's, its actions come after
				name = v
			case k == "Exec" && run == "":
				run = v
			}
		}
		exe, err := appExe()
		here := err == nil && (strings.Contains(run, execQuote(exe)) || slices.ContainsFunc(strings.Fields(run), func(f string) bool {
			f = strings.Trim(f, `"`)
			return filepath.IsAbs(f) && sameFile(f, exe)
		}))
		return linkHandler{app: cmp.Or(name, id), here: here, ours: id == linkEntry}
	}
	return linkHandler{} // its entry is gone
}

func registerLinkHandler() error {
	exe, err := appExe()
	if err != nil {
		return err
	}
	entry := "[Desktop Entry]\nType=Application\nName=" + appName + "\nIcon=" + appID +
		"\nExec=" + execQuote(exe) + " %u\nNoDisplay=true\nMimeType=x-scheme-handler/mcrouter;\n"
	path := linkEntryPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(entry), 0o644); err != nil {
		return err
	}
	exec.Command("update-desktop-database", filepath.Dir(path)).Run()
	if out, err := exec.Command("xdg-mime", "default", linkEntry, "x-scheme-handler/mcrouter").CombinedOutput(); err != nil {
		return fmt.Errorf("xdg-mime: %v %s", err, out)
	}
	return nil
}

// unregisterLinkHandler leaves the links to the next application that has
// an entry for them, desktops skip a default whose entry is gone.
func unregisterLinkHandler() error {
	path := linkEntryPath()
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	exec.Command("update-desktop-database", filepath.Dir(path)).Run()
	return nil
}
