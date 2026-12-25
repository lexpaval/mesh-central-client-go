package main

import (
	"bytes"
	"cmp"
	"debug/buildinfo"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
)

// Settings' System integration: this app as what opens the web UI's Router
// links, and the mcc CLI it carries on PATH. The Windows installer does both
// and an integrated AppImage or the macOS app the links, unless another
// application has them. A portable copy leaves them to the user.

// systemRow says how one of them stands, with a button to change it.
type systemRow struct {
	w      *qt.QWidget
	status *qt.QLabel
	btn    *qt.QPushButton
	icon   string
	state  func() (status, action, icon string) // no button without an action
}

func (sp *settingsPage) systemRow(tip string, state func() (status, action, icon string), clicked func()) *systemRow {
	r := &systemRow{w: qt.NewQWidget2(), status: newElidedLabel(""), btn: qt.NewQPushButton3(""), state: state}
	r.btn.SetToolTip(tip)
	r.btn.OnClicked(clicked)
	l := hbox(false)
	l.AddWidget2(r.status.QWidget, 1)
	l.AddWidget(r.btn.QWidget)
	r.w.SetLayout(l.QLayout)
	r.refresh()
	sp.icons = append(sp.icons, r.retheme)
	return r
}

func (r *systemRow) refresh() {
	status, action, icon := r.state()
	setStatus(r.status, status, false)
	r.icon = icon
	r.btn.SetText(action)
	r.btn.SetVisible(action != "")
	r.retheme()
}

func (r *systemRow) retheme() {
	if r.icon != "" {
		r.btn.SetIcon(icon(r.icon))
	}
}

// refreshSystem shows what changed outside the app, if anything.
func (sp *settingsPage) refreshSystem() {
	for _, r := range []*systemRow{sp.links, sp.cli} {
		if r != nil {
			r.refresh()
		}
	}
}

const linksTip = "The web UI's device links and Launch MeshCentral Router (mcrouter://) then open in this app, in place of MeshCentral Router"

// linkHandler is what opens mcrouter:// links, see routerLinkHandler for
// each system.
type linkHandler struct {
	app  string // "" for none
	here bool   // this copy of the app
	ours bool   // registered by takeRouterLinks, not by an installer or AppImage tool
}

const appName = "MeshCentral Client"

// appExe is the file that starts this app: the AppImage itself, not the
// program in its temporary mount.
func appExe() (string, error) {
	if p := os.Getenv("APPIMAGE"); p != "" {
		return p, nil
	}
	return os.Executable()
}

// sameFile says whether both paths lead to one file, which has to exist.
func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// takeRouterLinks makes this copy of the app open mcrouter:// links for the
// current user, the way MeshCentral Router's install button does. done runs
// after it, macOS may ask the user first.
func takeRouterLinks(done func(ok bool)) {
	if !macInstalled("Links from the web UI") {
		done(false)
		return
	}
	go func() {
		err := registerLinkHandler()
		mainthread.Start(func() {
			if err == nil {
				if h := routerLinkHandler(); !h.here {
					err = fmt.Errorf("This app is registered for mcrouter:// links, but the system still opens them with %s. Change that in the system's default applications.", cmp.Or(h.app, "another application"))
				}
			}
			if err != nil {
				showError(err)
			} else {
				logf("Links from the web UI open with this app")
			}
			done(err == nil)
		})
	}()
}

// macInstalled is false, telling the user, for a quarantined copy macOS runs
// from a random path or one in the mounted disk image: what points there
// breaks once that goes away.
func macInstalled(title string) bool {
	exe, _ := os.Executable()
	if runtime.GOOS == "darwin" && (strings.Contains(exe, "/AppTranslocation/") || strings.HasPrefix(exe, "/Volumes/")) {
		showInfo(title, "Move MeshCentral Client to the Applications folder and open it from there first.")
		return false
	}
	return true
}

// linksRow is nil for a macOS program outside an app bundle.
func (sp *settingsPage) linksRow() *systemRow {
	if !linksSupported() {
		return nil
	}
	return sp.systemRow(linksTip, func() (string, string, string) {
		h := routerLinkHandler()
		switch {
		case h.here && h.ours:
			return "Open with this app", "Remove", "trash-can"
		case h.here:
			return "Open with this app", "", ""
		case h.app == "":
			return "No application opens them", "Open with this app", "link"
		case h.app == appName: // moved, or another version
			return "Open with another copy of this app", "Open with this copy", "link"
		}
		return "Open with " + h.app, "Open with this app", "link"
	}, func() {
		if h := routerLinkHandler(); h.here && h.ours {
			if err := unregisterLinkHandler(); err != nil {
				showError(err)
			} else {
				logf("Links from the web UI no longer open with this app")
			}
			sp.links.refresh()
			return
		}
		sp.links.btn.SetEnabled(false)
		takeRouterLinks(func(bool) {
			if settingsTab == sp { // a prompt can outlive the tab
				sp.links.btn.SetEnabled(true)
				sp.links.refresh()
			}
		})
	})
}

// The user's PATH in Windows' registry, see userpath_windows.go. Elsewhere
// it's in the shell's profile, the user's to change.
var (
	userPathHas = func(dir string) bool { return true }
	setUserPath = func(dir string, on bool) error { return nil }
)

// bundledCLI is the mcc CLI the packages carry, and where it goes on PATH:
// on macOS a link in /usr/local/bin to the app in Applications, after an
// admin prompt; on Linux a copy in ~/.local/bin, since the AppImage is only
// mounted while it runs; on Windows a copy in a folder of its own, added to
// the user's PATH, since a portable app's folder can be Downloads.
type bundledCLI struct{ src, dest string }

const cliTitle = "Command line tool"

// cliButtons are the button's texts, by action.
var cliButtons = map[string]string{"Install": "Install mcc in PATH", "Update": "Update mcc", "Remove": "Remove mcc"}

// newBundledCLI is false without a bundled CLI, as in development builds.
func newBundledCLI() (bundledCLI, bool) {
	exe, _ := os.Executable()
	c := bundledCLI{src: filepath.Join(filepath.Dir(exe), "mcc")}
	home, _ := os.UserHomeDir()
	switch runtime.GOOS {
	case "darwin":
		c.dest = "/usr/local/bin/mcc"
	case "linux":
		c.dest = filepath.Join(home, ".local", "bin", "mcc")
	case "windows":
		c.src += ".exe"
		c.dest = filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "mcc", "mcc.exe")
	}
	_, err := os.Stat(c.src)
	return c, err == nil && c.dest != ""
}

// installerCLI is the mcc the Windows installer put on PATH, "" without
// one. It's the installer's to update and remove.
func installerCLI() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	p := filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "MeshCentral Client", "mcc.exe") // INSTALLDIR in package/mcc-gui.wxs
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

// action is "Remove" when dest is this app's mcc, "Update" when it's another
// version or copy of it, "Install" otherwise.
func (c bundledCLI) action() string {
	if runtime.GOOS == "darwin" {
		t, _ := os.Readlink(c.dest)
		if t == c.src {
			return "Remove"
		}
		if strings.HasSuffix(t, ".app/Contents/MacOS/mcc") { // possibly moved since
			return "Update"
		}
	} else if a, err := os.ReadFile(c.dest); err == nil {
		if b, _ := os.ReadFile(c.src); bytes.Equal(a, b) && userPathHas(filepath.Dir(c.dest)) {
			return "Remove"
		}
	}
	// Go's build info names the module, without running the file.
	if bi, err := buildinfo.ReadFile(c.dest); err == nil && bi.Main.Path == "github.com/lexpaval/mesh-central-client-go" {
		return "Update"
	}
	return "Install"
}

// taken says whether another program is at dest, when action is "Install".
func (c bundledCLI) taken() bool {
	_, err := os.Lstat(c.dest)
	return err == nil
}

func (c bundledCLI) do(action string) error {
	if runtime.GOOS == "darwin" {
		q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
		sh := "mkdir -p /usr/local/bin && ln -sf " + q(c.src) + " " + c.dest
		if action == "Remove" {
			sh = "rm -f " + c.dest
		}
		script := `do shell script "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(sh) + `" with administrator privileges`
		out, err := exec.Command("osascript", "-e", script).CombinedOutput()
		if err != nil && !bytes.Contains(out, []byte("-128")) { // not the password prompt cancelled
			return fmt.Errorf("%s: %s", err, bytes.TrimSpace(out))
		}
		return nil
	}
	dir := filepath.Dir(c.dest)
	if action == "Remove" {
		if err := os.Remove(c.dest); err != nil {
			return err
		}
		if runtime.GOOS == "windows" { // the folder is its own
			os.Remove(c.dest + ".old")
			os.Remove(dir)
		}
		return setUserPath(dir, false)
	}
	b, err := os.ReadFile(c.src)
	if err == nil {
		err = os.MkdirAll(dir, 0o755)
	}
	// Through a rename, a running mcc keeps its old file. Windows doesn't
	// replace one that runs, but lets it be renamed.
	if err == nil {
		err = os.WriteFile(c.dest+".new", b, 0o755)
	}
	if err == nil && runtime.GOOS == "windows" {
		os.Remove(c.dest + ".old")
		os.Rename(c.dest, c.dest+".old")
	}
	if err == nil {
		err = os.Rename(c.dest+".new", c.dest)
	}
	if err == nil {
		err = setUserPath(dir, true)
	}
	return err
}

// cliRow is nil without a bundled CLI.
func (sp *settingsPage) cliRow() *systemRow {
	c, ok := newBundledCLI()
	if !ok {
		return nil
	}
	return sp.systemRow("Use mcc from any terminal: shells, files and routes with this app's profiles. Goes to "+c.dest, func() (string, string, string) {
		if p := installerCLI(); p != "" && !c.taken() {
			return "Installed at " + p, "", ""
		}
		switch a := c.action(); {
		case a == "Remove":
			return "Installed at " + c.dest, cliButtons[a], "trash-can"
		case a == "Update" && !userPathHas(filepath.Dir(c.dest)):
			return "Not in PATH, at " + c.dest, cliButtons[a], "rotate"
		case a == "Update":
			return "Another version is at " + c.dest, cliButtons[a], "rotate"
		case c.taken():
			return "Another program is at " + c.dest, cliButtons[a], "download"
		default:
			return "Not installed", cliButtons[a], "download"
		}
	}, func() { sp.changeCLI(c) })
}

func (sp *settingsPage) changeCLI(c bundledCLI) {
	if !macInstalled(cliTitle) {
		return
	}
	action := c.action()
	done := map[string]string{"Install": "Installed", "Update": "Updated", "Remove": "Removed"}[action] + " the mcc command line tool."
	if action != "Remove" {
		done += " Open a new terminal to use it."
		// macOS has it on every shell's, not on the app's own.
		if dir := filepath.Dir(c.dest); runtime.GOOS == "linux" && !slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir) {
			done += " " + dir + " isn't in your PATH yet, add it in your shell's profile."
		}
	}
	run := func() {
		sp.cli.btn.SetEnabled(false)
		go func() {
			err := c.do(action)
			mainthread.Start(func() {
				if settingsTab == sp { // the password prompt can outlive the tab
					sp.cli.btn.SetEnabled(true)
					sp.cli.refresh()
				}
				switch {
				case err != nil:
					showError(err)
				case c.action() != action: // not cancelled
					logf("%s", done)
					showInfo(cliTitle, done)
				}
			})
		}()
	}
	if action == "Install" && c.taken() {
		confirm(cliTitle, c.dest+" is another program called mcc. Replace it with this app's?", func() {
			if settingsTab == sp {
				run()
			}
		})
		return
	}
	run()
}
