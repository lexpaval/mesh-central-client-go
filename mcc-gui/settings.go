package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	qt "github.com/mappu/miqt/qt6"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// A setting's choices, by pref value, label and icon (none if ""). The
// first, value "", is the default.
type choice struct{ value, label, icon string }

var (
	themes        = []choice{{"", "System", ""}, {"light", "Light", ""}, {"dark", "Dark", ""}}
	deviceActions = []choice{{"", "Shell", "terminal"}, {"files", "Files", "folder"}, {"desktop", "Desktop", "display"},
		{"ssh", "SSH in a terminal", "terminal"}, {"details", "Details", "circle-info"}}
	desktopInputs = []choice{{"", "Input on", ""}, {"off", "View only", ""}, {"last", "Input as last left", ""}}
	windowsShells = []choice{{"", "Command prompt", ""}, {"powershell", "PowerShell", ""}}
)

// defaultShell is the protocol the Shell action opens on d: PowerShell on
// a Windows device if the "windowsShell" pref says so, else its default.
func defaultShell(d meshcentral.Device) int {
	if pref("windowsShell") == "powershell" && strings.Contains(strings.ToLower(d.OS), "windows") {
		return 6
	}
	return 1
}

// desktopInputStart is whether a new desktop tab starts with Input on, by
// the "desktopInput" pref. Input as last left goes by "desktopInputLast", which the
// Input button of any tab sets.
func desktopInputStart() bool {
	switch pref("desktopInput") {
	case "off":
		return false
	case "last":
		return pref("desktopInputLast") != "off"
	}
	return true
}

// systemStyle is the style Qt picked at start, the System theme goes back
// to it once forced is set.
var (
	systemStyle string
	forced      bool
)

// applyTheme sets the "theme" pref. Qt 6.8 and later switch the native
// style through the color scheme, where the platform theme supports that.
// Otherwise (Qt 6.4, the oldest supported, or the xdg portal theme) Light
// and Dark use Fusion with a palette of its own.
func applyTheme() {
	if systemStyle == "" {
		systemStyle = qt.QApplication_Style().Name()
	}
	t := pref("theme")
	if t != "light" && t != "dark" {
		t = ""
	}
	setColorScheme(t)
	switch {
	case t == "" && forced:
		forced = false
		qt.QApplication_SetStyleWithStyle(systemStyle)
		qt.QApplication_SetPalette(qt.NewQPalette()) // no roles set, all from the system
	case t != "" && (forced || isDark() != (t == "dark")):
		setColorScheme("")
		forced = true
		qt.QApplication_SetStyleWithStyle("Fusion")
		qt.QApplication_SetPalette(fusionPalette(t == "dark"))
	}
	resetIcons() // the window does this on palette changes, but may not exist yet
}

// setColorScheme asks the platform theme for "light", "dark" or "" for the
// system's. It's QStyleHints.colorScheme from Qt 6.8, past the 6.4 the
// bindings are made for, so it goes by the property's name. The palette
// changes before it returns, if the theme does it at all.
func setColorScheme(t string) {
	hints := qt.QGuiApplication_StyleHints()
	if hints.MetaObject().IndexOfProperty("colorScheme") >= 0 {
		hints.SetProperty("colorScheme", qt.NewQVariant4(map[string]int{"light": 1, "dark": 2}[t])) // Qt::ColorScheme
	}
}

// isDark is how the terminal tells, by the palette's base color.
func isDark() bool {
	return qt.QGuiApplication_Palette().ColorWithCr(qt.QPalette__Base).Lightness() < 128
}

// fusionPalette is a light or dark palette for Fusion. Not its standard
// palette, from Qt 6.5 that follows the system's color scheme.
func fusionPalette(dark bool) *qt.QPalette {
	colors, disabled := map[qt.QPalette__ColorRole]string{ // Fusion's own light colors
		qt.QPalette__Window: "#efefef", qt.QPalette__WindowText: "#000000", qt.QPalette__Base: "#ffffff",
		qt.QPalette__AlternateBase: "#f7f7f7", qt.QPalette__Text: "#000000", qt.QPalette__Button: "#efefef",
		qt.QPalette__ButtonText: "#000000", qt.QPalette__Highlight: "#308cc6", qt.QPalette__HighlightedText: "#ffffff",
		qt.QPalette__PlaceholderText: "#808080", qt.QPalette__Link: "#0000ff", qt.QPalette__ToolTipBase: "#ffffdc",
		qt.QPalette__ToolTipText: "#000000", qt.QPalette__Light: "#ffffff", qt.QPalette__Mid: "#b8b8b8", qt.QPalette__Dark: "#9f9f9f",
	}, "#bebebe"
	if dark {
		colors, disabled = map[qt.QPalette__ColorRole]string{
			qt.QPalette__Window: "#202124", qt.QPalette__WindowText: "#e8e8e8", qt.QPalette__Base: "#17171a",
			qt.QPalette__AlternateBase: "#26262a", qt.QPalette__Text: "#e8e8e8", qt.QPalette__Button: "#2b2b30",
			qt.QPalette__ButtonText: "#e8e8e8", qt.QPalette__Highlight: "#3d6fd9", qt.QPalette__HighlightedText: "#ffffff",
			qt.QPalette__PlaceholderText: "#8c8c94", qt.QPalette__Link: "#8ab4f8", qt.QPalette__ToolTipBase: "#2b2b30",
			qt.QPalette__ToolTipText: "#e8e8e8", qt.QPalette__Light: "#3a3a40", qt.QPalette__Mid: "#2e2e33", qt.QPalette__Dark: "#101012",
		}, "#74747a"
	}
	c := func(hex string) *qt.QColor { return qt.NewQColor6(hex) }
	// Every role set, the ones not listed derived from the button and window.
	pal := qt.NewQPalette4(c(colors[qt.QPalette__Button]), c(colors[qt.QPalette__Window]))
	for role, hex := range colors {
		pal.SetColor2(role, c(hex))
	}
	for _, role := range []qt.QPalette__ColorRole{qt.QPalette__WindowText, qt.QPalette__Text, qt.QPalette__ButtonText} {
		pal.SetColor(qt.QPalette__Disabled, role, c(disabled))
	}
	return pal
}

// openDefault runs the double-click (and Enter) action on d.
func openDefault(d meshcentral.Device) {
	if d.Local && pref("deviceAction") != "details" { // SSH is all it has
		openWebSSH(d, false)
		return
	}
	switch pref("deviceAction") {
	case "files":
		openFilesTab(d, consent{})
	case "desktop":
		openDesktop(d, consent{})
	case "details":
		openDetails(d)
	case "ssh":
		useRoute(deviceName(d), &meshcentral.Route{NodeID: d.Id, RemotePort: 22}, lastSSHUser(d.Id), true)
		tabs.SetCurrentWidget(routesTab)
	default:
		openShell(d, defaultShell(d), consent{})
	}
}

// routePreset is a remote port the Add route dialog offers, the user's own
// besides the built-in ones. Routes to its port and protocol take its name,
// and Open starts its client.
type routePreset struct {
	Name    string
	Port    int
	UDP     bool   `json:",omitempty"`
	Target  string `json:",omitempty"` // "" for the device itself
	Open    string // an openKinds value
	Scheme  string `json:",omitempty"` // Open "link": scheme://address:port in its default app
	Program string `json:",omitempty"` // Open "program": a path, or a name looked up in PATH
	Args    string `json:",omitempty"` // the program's arguments, see programArgs
}

// openKinds are the clients a route can open with.
var openKinds = []choice{{"http", "Browser (http://)", "globe"}, {"https", "Browser (https://)", "globe"},
	{"ssh", "SSH in a terminal", "terminal"}, {"rdp", "RDP client", "desktop"},
	{"link", "Link (scheme://)", "arrow-up-right-from-square"}, {"program", "Program", "window-restore"},
	{"none", "Nothing, Copy gives the address", "copy"}}

// protocolCombo picks TCP or UDP, for Add route and presets.
func protocolCombo(udp bool) *qt.QComboBox {
	c := qt.NewQComboBox2()
	c.AddItem("TCP")
	c.AddItem("UDP")
	if udp {
		c.SetCurrentIndex(1)
	}
	c.SetToolTip("The agent sends UDP to IPv4 targets only, and replies must come from the port they were sent to")
	return c
}

// opensWith says whether a route of that protocol can open with kind: a UDP
// one only with a link, a program or nothing.
func opensWith(kind string, udp bool) bool {
	return !udp || kind == "link" || kind == "program" || kind == "none"
}

// portLabel is a remote port as routes show it, 53/udp for UDP.
func portLabel(port int, udp bool) string {
	if udp {
		return strconv.Itoa(port) + "/udp"
	}
	return strconv.Itoa(port)
}

// openLabel says what a preset opens with, in the Settings list.
func openLabel(p routePreset) string {
	switch p.Open {
	case "link":
		return "Link (" + p.Scheme + "://)"
	case "program":
		return strings.TrimSpace(filepath.Base(p.Program) + " " + p.Args)
	}
	if i := slices.IndexFunc(openKinds, func(c choice) bool { return c.value == p.Open }); i >= 0 {
		return openKinds[i].label
	}
	return p.Open
}

// schemeRe is a URL scheme as RFC 3986 has it.
var schemeRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*$`)

// argsHelp is how the Arguments field says what it takes.
const argsHelp = "%L local address, %P local port, %N device name. Quote an argument with spaces in \"\"."

// programArgs splits a program's arguments on spaces, "" quotes one with
// spaces (no escapes, Windows paths keep their \), then puts the route in
// each: %L its local address, %P its local port, %N the device's name and
// %% a %. No shell runs it, a name with spaces stays one argument.
func programArgs(s, host, port, device string) []string {
	var args []string
	var cur strings.Builder
	in, started := false, false
	for _, c := range s {
		switch {
		case c == '"':
			in, started = !in, true
		case !in && unicode.IsSpace(c):
			if started {
				args = append(args, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(c)
			started = true
		}
	}
	if started {
		args = append(args, cur.String())
	}
	rep := strings.NewReplacer("%%", "%", "%L", host, "%P", port, "%N", device)
	for i, a := range args {
		args[i] = rep.Replace(a)
	}
	return args
}

// programCmd runs a preset's program for a route on device. A macOS app
// bundle starts through open, a new instance so it gets the arguments.
func programCmd(p routePreset, r *meshcentral.Route, device, goos string) *exec.Cmd {
	host, port, _ := net.SplitHostPort(localAddr(r))
	args := programArgs(p.Args, host, port, device)
	if goos == "darwin" && strings.HasSuffix(strings.TrimRight(p.Program, "/"), ".app") {
		return exec.Command("open", append([]string{"-n", "-a", p.Program, "--args"}, args...)...)
	}
	return exec.Command(p.Program, args...)
}

// The user's presets, parsed again when the pref changes.
var presetCache struct {
	raw     string
	presets []routePreset
}

// customPresets are the user's route presets, in the "routePresets" pref.
func customPresets() []routePreset {
	if raw := pref("routePresets"); raw != presetCache.raw {
		presetCache.raw, presetCache.presets = raw, nil
		json.Unmarshal([]byte(raw), &presetCache.presets)
	}
	return presetCache.presets
}

// saveCustomPresets stores the user's presets, routes and Recent then show
// their names.
func saveCustomPresets(p []routePreset) {
	b := []byte(nil)
	if len(p) > 0 {
		b, _ = json.Marshal(p)
	}
	setPref("routePresets", string(b))
	refreshRows()
}

// presetFor is the user's preset for port and protocol, if any.
func presetFor(port int, udp bool) (routePreset, bool) {
	i := slices.IndexFunc(customPresets(), func(p routePreset) bool { return p.Port == port && p.UDP == udp })
	if i < 0 {
		return routePreset{}, false
	}
	return customPresets()[i], true
}

// openKind is how a route to port opens: a preset's choice, or by the
// well-known ports. "" opens the browser over HTTP, Copy then copies the
// address alone. UDP opens nothing unless a preset says so.
func openKind(port int, udp bool) string {
	if p, ok := presetFor(port, udp); ok && opensWith(p.Open, udp) {
		return p.Open
	}
	if udp {
		return "none"
	}
	switch port {
	case 22:
		return "ssh"
	case 3389:
		return "rdp"
	case 80, 8080:
		return "http"
	case 443, 8443, 9090: // Cockpit serves TLS on 9090
		return "https"
	}
	return ""
}

// settingsPage is the Settings tab, one at most.
type settingsPage struct {
	w       *qt.QWidget
	icons   []func() // set again on a palette change
	syncs   []func() // show another profile's settings
	presets *qt.QTreeWidget
	remove  *qt.QPushButton

	connectOnStart *qt.QCheckBox
}

var settingsTab *settingsPage

// openSettings shows the Settings tab, opening it if needed. Changes apply
// as they're made.
func openSettings() {
	if settingsTab == nil {
		settingsTab = &settingsPage{}
		settingsTab.build()
		tabs.AddTab2(settingsTab.w, icon("gear"), "Settings")
	}
	tabs.SetCurrentWidget(settingsTab.w)
}

func settingsAt(i int) *settingsPage {
	if w := tabs.Widget(i); settingsTab != nil && w != nil && w.UnsafePointer() == settingsTab.w.UnsafePointer() {
		return settingsTab
	}
	return nil
}

func (sp *settingsPage) close() {
	tabs.RemoveTab(tabs.IndexOf(sp.w))
	sp.w.DeleteLater()
	settingsTab = nil
}

// sync shows the current profile's settings, after another was picked.
func (sp *settingsPage) sync() {
	for _, f := range sp.syncs {
		f()
	}
}

func (sp *settingsPage) retheme() {
	for _, set := range sp.icons {
		set()
	}
}

func (sp *settingsPage) build() {
	page := qt.NewQWidget2()
	v := qt.NewQVBoxLayout(page)
	section := func(title string) *qt.QFormLayout {
		box := qt.NewQGroupBox3(title)
		fl := qt.NewQFormLayout(box.QWidget)
		v.AddWidget(box.QWidget)
		return fl
	}
	// combo shows a pref's choices, apply runs after one is picked.
	combo := func(key string, choices []choice, apply func()) *qt.QComboBox {
		c := qt.NewQComboBox2()
		for _, ch := range choices {
			c.AddItem(ch.label)
		}
		show := func() {
			c.SetCurrentIndex(max(0, slices.IndexFunc(choices, func(ch choice) bool { return ch.value == pref(key) })))
		}
		show()
		sp.syncs = append(sp.syncs, show)
		sp.icons = append(sp.icons, func() { setChoiceIcons(c, choices) })
		setChoiceIcons(c, choices)
		c.OnActivated(func(i int) {
			setPref(key, choices[i].value)
			if apply != nil {
				apply()
			}
		})
		return c
	}
	section("Appearance").AddRow3("Theme", combo("theme", themes, applyTheme).QWidget)
	devices := section("Devices")
	devices.AddRow3("Double-click a device", combo("deviceAction", deviceActions, nil).QWidget)
	devices.AddRow3("Shell on Windows", combo("windowsShell", windowsShells, nil).QWidget)
	devices.AddRow3("Start desktops with", combo("desktopInput", desktopInputs, nil).QWidget)
	updates := qt.NewQCheckBox3("Check for new releases once a day")
	updates.SetToolTip("Asks GitHub for the latest release and shows a newer one beside the Settings button")
	updates.SetChecked(updatesOn())
	sp.syncs = append(sp.syncs, func() {
		updates.BlockSignals(true)
		updates.SetChecked(updatesOn())
		updates.BlockSignals(false)
	})
	updates.OnToggled(func(on bool) {
		setPref("updateCheck", map[bool]string{true: "", false: "off"}[on])
		checkUpdates(false)
	})
	section("Updates").AddRowWithWidget(updates.QWidget)

	// The app's, not the profile's: it opens on the last profile.
	connectStart := qt.NewQCheckBox3("Connect to the last profile when the app opens")
	connectStart.SetToolTip("Logs in as Connect does, its routes from the last session open again")
	connectStart.SetChecked(pref("connectOnStart") != "")
	connectStart.OnToggled(func(on bool) { setPref("connectOnStart", map[bool]string{true: "1", false: ""}[on]) })
	section("Startup").AddRowWithWidget(connectStart.QWidget)
	sp.connectOnStart = connectStart

	box := qt.NewQGroupBox3("Route presets")
	bl := qt.NewQVBoxLayout(box.QWidget)
	hint := qt.NewQLabel3("Your own ports for Add route, after the built-in ones. Routes to a preset's port and protocol take its name and open with its client.")
	hint.SetWordWrap(true)
	hint.SetForegroundRole(qt.QPalette__PlaceholderText)
	bl.AddWidget(hint.QWidget)
	sp.presets = qt.NewQTreeWidget2()
	sp.presets.SetHeaderLabels([]string{"Name", "Port", "Target", "Open with"})
	sp.presets.SetRootIsDecorated(false)
	sp.presets.SetSelectionMode(qt.QAbstractItemView__SingleSelection)
	sp.presets.SetMinimumHeight(80)
	button := func(text, iconName, tip string) *qt.QPushButton { return tabButton(&sp.icons, text, iconName, tip) }
	add := button("Add…", "plus", "Add a route preset")
	edit := button("Edit…", "pen", "Edit the selected preset")
	remove := button("Remove", "trash-can", "Remove the selected preset")
	sp.remove = remove
	add.OnClicked(func() { sp.editPreset(-1) })
	edit.OnClicked(func() { sp.editPreset(sp.selected()) })
	remove.OnClicked(func() {
		if i := sp.selected(); i >= 0 {
			saveCustomPresets(slices.Delete(slices.Clone(customPresets()), i, i+1))
			sp.fill()
		}
	})
	sp.presets.OnItemDoubleClicked(func(*qt.QTreeWidgetItem, int) { sp.editPreset(sp.selected()) })
	sp.presets.OnItemSelectionChanged(func() {
		edit.SetEnabled(sp.selected() >= 0)
		remove.SetEnabled(sp.selected() >= 0)
	})
	// The buttons above the list, in view however short the tab is.
	row := hbox(false, add.QWidget, edit.QWidget, remove.QWidget)
	row.AddStretch()
	bl.AddLayout(row.QLayout)
	bl.AddWidget2(sp.presets.QWidget, 1)
	v.AddWidget2(box.QWidget, 1) // the list takes the room left
	sp.fill()
	sp.syncs = append(sp.syncs, sp.fill)

	scroll := qt.NewQScrollArea2()
	scroll.SetWidgetResizable(true)
	scroll.SetWidget(page)
	scroll.SetFrameShape(qt.QFrame__NoFrame)
	sp.w = scroll.QWidget
}

// setChoiceIcons tints a combo's choice icons for the palette.
func setChoiceIcons(c *qt.QComboBox, choices []choice) {
	for i, ch := range choices {
		if ch.icon != "" {
			c.SetItemIcon(i, icon(ch.icon))
		}
	}
}

func (sp *settingsPage) selected() int {
	if sel := sp.presets.SelectedItems(); len(sel) > 0 {
		return sp.presets.IndexOfTopLevelItem(sel[0])
	}
	return -1
}

// fill lists the presets, in the order they're offered.
func (sp *settingsPage) fill() {
	sp.presets.Clear()
	for _, p := range customPresets() {
		sp.presets.AddTopLevelItem(qt.NewQTreeWidgetItem2([]string{p.Name, portLabel(p.Port, p.UDP), cmp.Or(p.Target, "device"), openLabel(p)}))
	}
	for i := range 4 {
		sp.presets.ResizeColumnToContents(i)
	}
	sp.presets.ItemSelectionChanged()
}

// editPreset edits the preset at i, or adds one for -1.
func (sp *settingsPage) editPreset(i int) {
	presets := slices.Clone(customPresets())
	p := routePreset{Open: "http"}
	title := "Add route preset"
	if i >= 0 {
		p, title = presets[i], "Edit route preset"
	}
	f := newForm(title, "Save")
	name := f.entry("Name", p.Name, "e.g. Grafana", func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("required")
		}
		return nil
	})
	portText := ""
	if p.Port > 0 {
		portText = strconv.Itoa(p.Port)
	}
	proto := protocolCombo(p.UDP)
	isUDP := func() bool { return proto.CurrentIndex() == 1 }
	port := f.entry("Remote port", portText, "", func(s string) error {
		if err := portValidator(false)(s); err != nil {
			return err
		}
		n, _ := strconv.Atoi(s)
		for j, o := range presets {
			if j != i && o.Port == n && o.UDP == isUDP() {
				return fmt.Errorf("%s already uses port %s", o.Name, portLabel(n, o.UDP))
			}
		}
		return nil
	})
	f.add("Protocol", proto.QWidget)
	target := f.entry("Target host", p.Target, "the device itself", nil)
	// Open with lists what the protocol can open with, a UDP route has no
	// browser, SSH or RDP client.
	open := qt.NewQComboBox2()
	var kinds []choice
	kind := func() string {
		if j := open.CurrentIndex(); j >= 0 && j < len(kinds) {
			return kinds[j].value
		}
		return "none"
	}
	fillOpen := func(want string) {
		kinds = slices.DeleteFunc(slices.Clone(openKinds), func(c choice) bool { return !opensWith(c.value, isUDP()) })
		open.Clear()
		for _, k := range kinds {
			open.AddItem2(icon(k.icon), k.label)
		}
		j := slices.IndexFunc(kinds, func(c choice) bool { return c.value == want })
		if j < 0 {
			j = slices.IndexFunc(kinds, func(c choice) bool { return c.value == "none" })
		}
		open.SetCurrentIndex(j)
	}
	fillOpen(p.Open)
	f.add("Open with", open.QWidget)
	// Scheme for a link, Program and Arguments for a program, shown while
	// Open with is one.
	scheme := f.entry("Scheme", p.Scheme, "e.g. sftp, vnc, ftp, smb", func(s string) error {
		if kind() == "link" && !schemeRe.MatchString(strings.TrimSuffix(strings.TrimSpace(s), "://")) {
			return errors.New("a letter, then letters, digits, +, - or .")
		}
		return nil
	})
	scheme.SetToolTip("Opens scheme://address:port in the app your system has for it, on any OS")
	program := f.lineEdit("Program", p.Program, "path, or a name found in PATH", func(s string) error {
		if kind() == "program" && strings.TrimSpace(s) == "" {
			return errors.New("required")
		}
		return nil
	})
	browse := qt.NewQPushButton4(icon("folder"), "Browse…")
	browse.OnClicked(func() {
		if path := qt.QFileDialog_GetOpenFileName3(f.d.QWidget, "Program", program.Text()); path != "" {
			program.SetText(path)
		}
	})
	programRow := qt.NewQWidget2()
	pl := hbox(false, program.QWidget, browse.QWidget)
	pl.SetContentsMargins(0, 0, 0, 0)
	programRow.SetLayout(pl.QLayout)
	f.add("Program", programRow)
	args := f.entry("Arguments", p.Args, "e.g. sftp://%L:%P/", nil)
	args.SetToolTip(argsHelp)
	argsHint := qt.NewQLabel3(argsHelp)
	argsHint.SetWordWrap(true)
	argsHint.SetForegroundRole(qt.QPalette__PlaceholderText)
	f.add("", argsHint.QWidget)
	showRows := func() {
		f.fl.SetRowVisible2(scheme.QWidget, kind() == "link")
		for _, w := range []*qt.QWidget{programRow, args.QWidget, argsHint.QWidget} {
			f.fl.SetRowVisible2(w, kind() == "program")
		}
		f.validate()
	}
	open.OnCurrentIndexChanged(func(int) { showRows() })
	proto.OnCurrentIndexChanged(func(int) {
		fillOpen(kind())
		showRows()
	})
	showRows()
	name.SetMinimumWidth(240)
	f.show(0, func() {
		p.Name, p.Target, p.Open = strings.TrimSpace(name.Text()), strings.TrimSpace(target.Text()), kind()
		p.Scheme, p.Program, p.Args = "", "", ""
		switch p.Open {
		case "link":
			p.Scheme = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(scheme.Text()), "://"))
		case "program":
			p.Program, p.Args = strings.TrimSpace(program.Text()), strings.TrimSpace(args.Text())
		}
		p.Port, _ = strconv.Atoi(port.Text())
		p.UDP = isUDP()
		if p.Target == "127.0.0.1" { // the device itself, as Add route takes it
			p.Target = ""
		}
		if i >= 0 {
			presets[i] = p
		} else {
			presets = append(presets, p)
		}
		saveCustomPresets(presets)
		if settingsTab == sp {
			sp.fill()
		}
	})
}
