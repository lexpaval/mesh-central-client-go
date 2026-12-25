package main

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
	"github.com/spf13/viper"
	"github.com/zalando/go-keyring"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// TestMain runs Qt on the main thread, offscreen, and the tests beside it.
// They reach the UI through ui, Qt objects belong to its thread.
func TestMain(m *testing.M) {
	os.Setenv("QT_QPA_PLATFORM", "offscreen")
	qt.NewQApplication([]string{"mcc-gui-test"})
	qt.QApplication_SetStyleWithStyle("Fusion")
	qt.QGuiApplication_SetQuitOnLastWindowClosed(false) // screenshots close their windows
	code := 0
	go func() {
		code = m.Run()
		mainthread.Start(qt.QCoreApplication_Quit)
	}()
	qt.QApplication_Exec()
	os.Exit(code)
}

// ui runs f on the Qt thread with a fresh UI, state and preferences.
// Failures inside use t.Errorf, t.Fatal would end the Qt thread.
func ui(t *testing.T, f func()) {
	t.Helper()
	loadPrefs(filepath.Join(t.TempDir(), "prefs.json"))
	mainthread.Wait(func() {
		win, devices, routes, logLines, selectedID, connected = nil, nil, nil, nil, "", false
		session.profile, session.insecure, session.loading = "", false, false
		buildUI()
		setDevices(nil)
		f()
	})
}

// settle runs work queued for the Qt thread, such as logf's.
func settle() { qt.QCoreApplication_ProcessEvents() }

// event delivers a node event the way the socket reader does and flushes it.
func event(action, id string, pwr int) {
	onNodeEvent(meshcentral.NodeEvent{Action: action, NodeID: id, Pwr: pwr})
	flushNodeEvents()
}

// The device toolbar names its buttons from the left as far as they fit,
// then moves the rightmost to its ⋮ menu, so it never holds the device list
// wider.
func TestDeviceBarFits(t *testing.T) {
	ui(t, func() {
		tabs.Window().Resize(1300, 700)
		tabs.Window().Show()
	})
	t.Cleanup(func() { mainthread.Wait(func() { tabs.Window().Hide() }) })
	// at lays the bar out width px wide and says which actions it names and
	// which it shows.
	at := func(width int) (named, shown []string) {
		mainthread.Wait(func() {
			qt.UnsafeNewQSplitter(devicePane.ParentWidget().UnsafePointer()).SetSizes([]int{width, 1300 - width})
			settle()
			if deviceBar.SizeHint().Width() > deviceBar.Width() {
				t.Errorf("at %d px the toolbar wants %d", width, deviceBar.SizeHint().Width())
			}
			for _, a := range deviceBar.Actions() {
				if !a.IsVisible() {
					continue
				}
				shown = append(shown, a.Text())
				if qt.UnsafeNewQToolButton(deviceBar.WidgetForAction(a).UnsafePointer()).ToolButtonStyle() != qt.ToolButtonIconOnly {
					named = append(named, a.Text())
				}
			}
		})
		return named, shown
	}
	if named, shown := at(700); len(named) != 7 || len(shown) != 8 {
		t.Errorf("wide, named %v, shown %v", named, shown)
	}
	if named, shown := at(350); len(named) == 0 || len(named) == 7 || named[0] != "Shell" || len(shown) != 8 {
		t.Errorf("narrower, named %v, shown %v", named, shown)
	}
	mainthread.Wait(func() {
		// Narrower than the pane goes, as with more actions than fit.
		deviceBar.Resize(120, deviceBar.Height())
		var shown []string
		for _, a := range deviceBar.Actions() {
			if a.IsVisible() {
				shown = append(shown, a.Text())
			}
		}
		if deviceBar.SizeHint().Width() > 120 || len(shown) == 8 || shown[0] != "Shell" || shown[len(shown)-1] != "More" {
			t.Errorf("at 120 px the toolbar wants %d, shows %v", deviceBar.SizeHint().Width(), shown)
		}
		if w := devicePane.MinimumSizeHint().Width(); w > 300 {
			t.Errorf("the device list is at least %d px wide", w)
		}
	})
}

// The ⋮ menu offers what the device bar doesn't show, then what is never
// on it.
func TestMoreMenu(t *testing.T) {
	ui(t, func() {
		d := meshcentral.Device{Id: "a", MeshID: "m", Group: "G", Name: "a", Conn: 1, Pwr: 1, OS: "Ubuntu 24.04"}
		setDevices([]meshcentral.Device{d})
		setConnected(true)
		selectedID = "a"
		texts := func() (ts []string) {
			m := moreMenu()
			defer m.Delete()
			for _, a := range m.Actions() {
				if !a.IsSeparator() {
					ts = append(ts, a.Text())
				}
			}
			return ts
		}
		never := []string{"Open", "Notes…", "Power", "Copy node ID", "Copy SSH config…"}
		if got := texts(); !slices.Equal(got, never) {
			t.Errorf("with the whole bar showing, %v", got)
		}
		barActs["route"].SetVisible(false)
		barActs["consent"].SetVisible(false)
		if got, want := texts(), []string{"User consent", "Open", "Add route…", "Notes…", "Power", "Copy node ID", "Copy SSH config…"}; !slices.Equal(got, want) {
			t.Errorf("without consent and route, %v, want %v", got, want)
		}
		m := qt.NewQMenu2()
		defer m.Delete()
		deviceMenu(m, meshcentral.Device{Id: "a", Name: "a", Conn: 1}, nil)
		if n := len(m.Actions()); n != 13 { // the right-click menu has it all, a separator too
			t.Errorf("the right-click menu has %d entries", n)
		}
	})
}

// Sessions follow their events, survive device edits, end with the agent
// and show in the row and an open details tab.
func TestSessionEvents(t *testing.T) {
	ui(t, func() {
		d := meshcentral.Device{Id: "a", MeshID: "m", Group: "G", Name: "a", Conn: 1, Pwr: 1}
		setDevices([]meshcentral.Device{d})
		setConnected(true)
		dv := &detailsTab{d: d}
		dv.build()
		dv.info = &meshcentral.DeviceInfo{Node: map[string]interface{}{"_id": "a", "name": "a"}}
		detailsTabs = append(detailsTabs, dv)
		defer func() { detailsTabs = nil }()

		bob := []meshcentral.Session{{Kind: "Terminal", User: "user//bob", Count: 2}}
		onNodeEvent(meshcentral.NodeEvent{Action: "devicesessions", NodeID: "a", Sessions: bob})
		flushNodeEvents()
		if rd := treeRowData("a"); rd.badge != "bob" || strings.Contains(rd.sub, "bob") {
			t.Errorf("row: %+v", rd)
		}
		if tip := sessionsTip("a"); !strings.Contains(tip, "Terminal: bob ×2") {
			t.Errorf("tooltip: %q", tip)
		}
		if text := dv.view.ToPlainText(); !strings.Contains(text, "Terminal") || !strings.Contains(text, "bob ×2") {
			t.Errorf("details: %q", text)
		}

		edited := d
		edited.DisplayName = "Renamed"
		onNodeEvent(meshcentral.NodeEvent{Action: "changenode", NodeID: "a", Device: &edited})
		flushNodeEvents()
		if len(devices[0].Sessions) != 1 {
			t.Error("an edit dropped the sessions")
		}

		onNodeEvent(meshcentral.NodeEvent{Action: "nodeconnect", NodeID: "a", Conn: 0, Pwr: 0})
		flushNodeEvents()
		if devices[0].Sessions != nil || dv.info.Sessions != nil {
			t.Errorf("sessions outlived the agent: %+v %+v", devices[0].Sessions, dv.info.Sessions)
		}
	})
}

func TestNodeEventsNeedConnection(t *testing.T) {
	ui(t, func() {
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "G", Name: "a", Pwr: 1}})
		settle()
		logLines = nil

		// Events the server pushes while connect is still loading are ignored.
		event("nodeconnect", "a", 0)
		event("changenode", "a", 0)
		settle()
		if devices[0].Pwr != 1 || len(logLines) != 0 || reloadTimer != nil {
			t.Errorf("event applied while disconnected: pwr=%d log=%v reload=%v", devices[0].Pwr, logLines, reloadTimer != nil)
			return
		}

		// Connected but the first list is still loading, which reflects them.
		setConnected(true)
		session.loading = true
		event("nodeconnect", "a", 0)
		if devices[0].Pwr != 1 {
			t.Error("event applied while the device list was loading")
			return
		}

		session.loading = false
		event("nodeconnect", "a", 0)
		if devices[0].Pwr != 0 {
			t.Error("event not applied once loaded")
			return
		}

		// A reload scheduled before a disconnect doesn't fire after it.
		event("changenode", "a", 0)
		if reloadTimer == nil {
			t.Error("change event scheduled no reload")
			return
		}
		disconnect()
		if reloadTimer != nil {
			t.Error("disconnect left the reload scheduled")
		}
	})
}

func TestDisconnectDiscardsPendingNodeEvents(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "Old", Name: "old", Pwr: 1}})
		onNodeEvent(meshcentral.NodeEvent{Action: "nodeconnect", NodeID: "a", Pwr: 0})
		onNodeEvent(meshcentral.NodeEvent{Action: "meshchange"})
		disconnect()

		// The old batch can reach the UI after a different profile has connected.
		setConnected(true)
		defer disconnect()
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "New", Name: "new", Pwr: 1}})
		flushNodeEvents()
		if devices[0].Pwr != 1 || reloadTimer != nil {
			t.Error("events from the old session changed the new session or scheduled a reload")
		}

		// Discarding the old batch must leave delivery working for the new session.
		event("nodeconnect", "a", 0)
		if devices[0].Pwr != 0 {
			t.Error("new session's node event was discarded")
		}
	})
}

func TestQueuedReloadDoesNotAffectNewSession(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		defer disconnect()
		scheduleReload()
		reloadTimer.Reset(0)
		// Keep Qt busy while the Go timer queues its callback.
		time.Sleep(100 * time.Millisecond)
		if reloadTimer.Stop() {
			t.Error("reload timer did not fire")
			return
		}
		disconnect()
		setConnected(true)
		reloading = true // an extra refresh would set reloadAgain
		scheduleReload()
		current := reloadTimer
		settle()
		if reloadTimer != current || reloadAgain {
			t.Error("old callback changed the new session's timer or requested a refresh")
		}
	})
}

func TestNodeEventsUpdateInPlace(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		offlineChk.SetChecked(true)
		setDevices([]meshcentral.Device{
			{Id: "a", MeshID: "m", Group: "G", Name: "b-host", Conn: 1, Pwr: 1},
			{Id: "b", MeshID: "m", Group: "G", Name: "c-host", Conn: 1, Pwr: 1},
		})
		selectDevice("b")
		if selectedID != "b" {
			t.Errorf("selected %q, want b", selectedID)
			return
		}

		// Going offline with offline devices shown keeps the rows.
		item := treeItems["b"]
		event("nodeconnect", "b", 0)
		if devices[deviceIdx["b"]].Pwr != 0 {
			t.Error("offline event not applied")
			return
		}
		if treeItems["b"] != item || !treeRowData("b").muted {
			t.Error("offline device rebuilt the tree or isn't shown offline")
			return
		}
		event("nodeconnect", "b", 1)

		// A rename keeps the live state and moves the device, an add inserts one,
		// neither reloads the list.
		onNodeEvent(meshcentral.NodeEvent{Action: "changenode", NodeID: "a", Device: &meshcentral.Device{Id: "a", MeshID: "m", Group: "G", Name: "d-host"}})
		onNodeEvent(meshcentral.NodeEvent{Action: "addnode", NodeID: "c", Device: &meshcentral.Device{Id: "c", MeshID: "m", Group: "G", Name: "a-host"}})
		flushNodeEvents()
		if got := groupChildren["m"]; !slices.Equal(got, []string{"c", "b", "a"}) {
			t.Errorf("tree order %v after rename and add", got)
			return
		}
		if g := treeItems["m"]; g == nil || g.ChildCount() != 3 || g.Child(0).Data(0, int(qt.UserRole)).ToString() != "c" {
			t.Error("tree rows don't follow the order")
			return
		}
		if d := devices[deviceIdx["a"]]; d.Conn != 1 || d.Pwr != 1 {
			t.Errorf("change event reset the connection state: %+v", d)
			return
		}
		if reloadTimer != nil {
			t.Error("event carrying the device scheduled a reload")
			return
		}
		if groupLabels["m"][1] != "2 of 3 online" {
			t.Errorf("group label %q", groupLabels["m"][1])
			return
		}
		if selectedID != "b" {
			t.Error("update dropped the selection")
			return
		}

		event("removenode", "c", 0)
		if got := groupChildren["m"]; !slices.Equal(got, []string{"b", "a"}) || devices[deviceIdx["a"]].Id != "a" {
			t.Errorf("tree %v after remove", got)
			return
		}
		event("removenode", "b", 0)
		if selectedID != "" || len(deviceTree.SelectedItems()) != 0 {
			t.Error("removed device still selected")
		}
	})
}

func TestLogKeepsNewestLines(t *testing.T) {
	ui(t, func() {
		settle()
		logLines = nil
		logView.SetPlainText("")
		for i := range logMax + 10 {
			logf("line %d", i)
		}
		settle()
		if len(logLines) != logMax || !strings.HasSuffix(logLines[0], "line 10") {
			t.Errorf("%d lines, first %q", len(logLines), logLines[0])
			return
		}
		logf("newest")
		settle()
		shown := strings.Split(logView.ToPlainText(), "\n")
		if len(shown) != logMax || !strings.HasSuffix(shown[len(shown)-1], "newest") || !strings.HasSuffix(shown[0], "line 11") {
			t.Errorf("log view shows %d lines, %q to %q", len(shown), shown[0], shown[len(shown)-1])
		}
	})
}

func TestSearchKeepsCollapsedGroups(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		var devs []meshcentral.Device
		for i := range 60 {
			devs = append(devs, meshcentral.Device{Id: fmt.Sprintf("node//%d", i), MeshID: fmt.Sprintf("mesh//%d", i%2), Group: fmt.Sprintf("G%d", i%2), Name: fmt.Sprintf("host-%02d", i), Pwr: 1})
		}
		offlineChk.SetChecked(true)
		collapsed["mesh//0"] = true
		setDevices(slices.Clone(devs))
		searchEntry.SetText("host")
		if !treeItems["mesh//0"].IsExpanded() {
			t.Error("search didn't open the matching groups")
			return
		}
		treeItems["mesh//0"].SetExpanded(false)

		// An event burst, then a reload, keep it collapsed.
		for i := range 60 {
			onNodeEvent(meshcentral.NodeEvent{Action: "nodeconnect", NodeID: fmt.Sprintf("node//%d", i), Pwr: 0})
		}
		flushNodeEvents()
		if treeItems["mesh//0"].IsExpanded() {
			t.Error("collapsed group reopened by an event burst")
			return
		}
		setDevices(slices.Clone(devs))
		if treeItems["mesh//0"].IsExpanded() || !treeItems["mesh//1"].IsExpanded() {
			t.Error("reload changed which groups are open")
		}
	})
}

func TestSearchPrefixes(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		setDevices([]meshcentral.Device{
			{Id: "a", MeshID: "m", Group: "G", Name: "front", Users: []string{"alice"}, Tags: []string{"desk"}, Pwr: 1},
			{Id: "b", MeshID: "m", Group: "G", Name: "back", Pwr: 1},
		})
		shownIDs := func() (ids []string) {
			for i, d := range devices {
				if shown[i] {
					ids = append(ids, d.Id)
				}
			}
			return ids
		}
		searchEntry.SetText("user:alice")
		if got := shownIDs(); !slices.Equal(got, []string{"a"}) {
			t.Errorf("user:alice shows %v", got)
		}
		// Someone logging in on b shows it.
		onNodeEvent(meshcentral.NodeEvent{Action: "changenode", NodeID: "b", Device: &meshcentral.Device{Id: "b", MeshID: "m", Group: "G", Name: "back", Users: []string{"alice"}}})
		flushNodeEvents()
		if got := shownIDs(); !slices.Equal(got, []string{"b", "a"}) { // by name
			t.Errorf("after the login user:alice shows %v", got)
		}
		searchEntry.SetText("user:alice and !tag:desk")
		if got := shownIDs(); !slices.Equal(got, []string{"b"}) {
			t.Errorf("user:alice and !tag:desk shows %v", got)
		}
	})
}

func TestExpandCollapseAll(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		var devs []meshcentral.Device
		for i := range 9 {
			devs = append(devs, meshcentral.Device{Id: fmt.Sprintf("node//%d", i), MeshID: fmt.Sprintf("mesh//%d", i%3), Group: fmt.Sprintf("G%d", i%3), Name: fmt.Sprintf("host-%d", i%3), Pwr: 1})
		}
		setDevices(devs)
		searchEntry.SetText("host-0") // hides mesh//1 and mesh//2
		expandGroups(false)
		if treeItems["mesh//0"].IsExpanded() {
			t.Error("collapse all left a group open")
		}
		searchEntry.SetText("")
		for _, id := range []string{"mesh//0", "mesh//1", "mesh//2"} {
			if treeItems[id].IsExpanded() {
				t.Errorf("%s open after collapse all and clearing the search", id)
			}
		}
		expandGroups(true)
		for _, id := range []string{"mesh//0", "mesh//1", "mesh//2"} {
			if !treeItems[id].IsExpanded() {
				t.Errorf("%s closed after expand all", id)
			}
		}
	})
}

func TestProfileSelection(t *testing.T) {
	keyring.MockInit()
	viper.Set("profiles", []map[string]any{{"name": "cli"}, {"name": "gui"}})
	viper.Set("default_profile", "cli")
	t.Cleanup(viper.Reset)
	ui(t, func() {
		refreshProfiles()
		if got := profileSel.CurrentText(); got != "cli" {
			t.Errorf("selected %q with nothing remembered, want the CLI default", got)
		}
		setPref("lastProfile", "gui")
		refreshProfiles()
		if got := profileSel.CurrentText(); got != "gui" {
			t.Errorf("selected %q, want the last connected profile", got)
		}
		setPref("lastProfile", "removed")
		refreshProfiles()
		if got := profileSel.CurrentText(); got != "cli" {
			t.Errorf("selected %q for a removed last profile, want the CLI default", got)
		}
	})
	if p, ok := config.GetProfile("gui"); !ok || p.Name != "gui" || config.GetDefaultProfileName() != "cli" {
		t.Fatalf("GetProfile = %+v %v, default %q", p, ok, config.GetDefaultProfileName())
	}
}

// Edit profile shows the login key, masked, and saves or removes it.
func TestProfileLoginKey(t *testing.T) {
	keyring.MockInit()
	viper.SetConfigFile(filepath.Join(t.TempDir(), "config.json"))
	t.Cleanup(viper.Reset)
	if err := config.CreateConfig(config.Profile{Name: "work", Server: "mesh.example.com", Username: "alice", LoginKey: "old1"}, "pw1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ shown, typed string }{{"old1", " abc123 "}, {"abc123", ""}} {
		ui(t, func() {
			refreshProfiles()
			p, _ := config.GetProfile("work")
			showProfileDialog(false, &p)
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if !w.IsVisible() || w.WindowTitle() != "Edit profile" {
					continue
				}
				var edits []*qt.QLineEdit
				for _, o := range w.Children() {
					if o.Inherits("QLineEdit") {
						edits = append(edits, qt.UnsafeNewQLineEdit(o.UnsafePointer()))
					}
				}
				key := edits[len(edits)-1]
				if key.Text() != c.shown || key.EchoMode() != qt.QLineEdit__Password {
					t.Errorf("login key field shows %q in echo mode %d, want %q masked", key.Text(), key.EchoMode(), c.shown)
				}
				key.SetText(c.typed)
				qt.UnsafeNewQDialog(w.UnsafePointer()).Accept()
			}
		})
		if p, _ := config.GetProfile("work"); p.LoginKey != strings.TrimSpace(c.typed) || p.Password != "pw1" {
			t.Errorf("saved login key %q, password %q, want %q and the password kept", p.LoginKey, p.Password, strings.TrimSpace(c.typed))
		}
	}
}

func TestPrefsPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "prefs.json")
	loadPrefs(path)
	setPref("lastProfile", "work")
	setProfilePref("work", "routes", `[{"Device":"d"}]`)
	setProfilePref("work", "routes", "")
	setProfilePref("work", "deviceAction", "files")
	loadPrefs(path)
	if pref("lastProfile") != "work" || profilePref("work", "routes") != "" || profilePref("work", "deviceAction") != "files" ||
		len(prefs.m) != 1 || len(prefs.profiles) != 1 || len(prefs.profiles["work"]) != 1 {
		t.Fatalf("reloaded %v %v", prefs.m, prefs.profiles)
	}
}

// Each profile has its own settings, those of the profile picked apply.
func TestProfilePrefs(t *testing.T) {
	keyring.MockInit()
	viper.Set("profiles", []map[string]any{{"name": "cli"}, {"name": "gui"}})
	viper.Set("default_profile", "cli")
	t.Cleanup(viper.Reset)
	ui(t, func() {
		refreshProfiles()
		setPref("deviceAction", "files")
		showLog(false)
		openSettings()
		// The Settings tab's double-click choice.
		action := func() string {
			for _, w := range qt.QApplication_AllWidgets() {
				if w.Inherits("QComboBox") && settingsTab.w.IsAncestorOf(w) {
					if c := qt.UnsafeNewQComboBox(w.UnsafePointer()); c.FindText("Details") >= 0 {
						return c.CurrentText()
					}
				}
			}
			return ""
		}
		if action() != "Files" {
			t.Errorf("Settings show %q", action())
		}

		profileSel.SetCurrentIndex(profileSel.FindText("gui"))
		if pref("deviceAction") != "" || logView.IsHidden() || action() != "Shell" {
			t.Errorf("gui has action %q, Settings %q, log hidden %v", pref("deviceAction"), action(), logView.IsHidden())
		}
		profileSel.SetCurrentIndex(profileSel.FindText("cli"))
		if pref("deviceAction") != "files" || !logView.IsHidden() || action() != "Files" {
			t.Errorf("cli back with action %q, Settings %q, log hidden %v", pref("deviceAction"), action(), logView.IsHidden())
		}

		renameProfilePrefs("cli", "cli2")
		if profilePref("cli2", "deviceAction") != "files" || profilePref("cli", "deviceAction") != "" {
			t.Errorf("rename left %v", prefs.profiles)
		}
		removeProfilePrefs("cli2")
		if profilePref("cli2", "deviceAction") != "" {
			t.Errorf("remove left %v", prefs.profiles)
		}
	})
}

// A file from before profiles had their own settings gives them to every
// profile, routes and Recent to their own.
func TestLegacyPrefs(t *testing.T) {
	keyring.MockInit()
	viper.Set("profiles", []map[string]any{{"name": "cli"}, {"name": "gui"}})
	viper.Set("default_profile", "cli")
	t.Cleanup(viper.Reset)
	path := filepath.Join(t.TempDir(), "prefs.json")
	os.WriteFile(path, []byte(`{"lastProfile": "gui", "deviceAction": "files", "hideLog": "1", "updateChecked": "5",
		"routes/gui": "[r]", "recent/cli": "[c]"}`), 0o600)
	ui(t, func() {
		loadPrefs(path)
		refreshProfiles()
		loadPrefs(path) // as saved
		for _, p := range []string{"cli", "gui"} {
			if profilePref(p, "deviceAction") != "files" || profilePref(p, "hideLog") != "1" {
				t.Errorf("%s got %v", p, prefs.profiles[p])
			}
		}
		if profilePref("gui", "routes") != "[r]" || profilePref("cli", "recent") != "[c]" || profilePref("cli", "routes") != "" {
			t.Errorf("routes and Recent moved to %v", prefs.profiles)
		}
		if len(prefs.legacy) != 0 || pref("updateChecked") != "5" || pref("lastProfile") != "gui" {
			t.Errorf("left %v, app's %v", prefs.legacy, prefs.m)
		}
		if profileSel.CurrentText() != "gui" || !logView.IsHidden() {
			t.Error("the last profile's settings didn't apply")
		}
	})
}

func TestRefreshFailureKeepsDevices(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		reloading, reloadAgain = false, false
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "G", Name: "a", Pwr: 1}})
		selectDevice("a")
		settle()
		logLines = nil
		// No control socket: the request fails instead of returning an empty list.
		refreshDevices()
	})
	defer mainthread.Wait(func() {
		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.WindowTitle() == "Error" {
				w.Close()
			}
		}
		setConnected(false)
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		done := false
		mainthread.Wait(func() {
			if reloading {
				return
			}
			done = true
			flushLog()
			if len(devices) != 1 || devices[0].Id != "a" || selectedID != "a" || treeItems["a"] == nil {
				t.Errorf("failed refresh changed devices or selection: %v, %q", devices, selectedID)
			}
			if !strings.Contains(strings.Join(logLines, "\n"), "Device refresh failed:") {
				t.Error("refresh failure was not logged")
			}
			shownError := false
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.WindowTitle() == "Error" && w.IsVisible() {
					shownError = true
				}
			}
			if !shownError {
				t.Error("refresh failure was not shown")
			}
		})
		if done {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("device refresh did not finish")
}

func TestRoutesReopen(t *testing.T) {
	ui(t, func() {
		session.profile = "p"
		closeAll := func() {
			for _, ar := range routes {
				ar.route.Close()
			}
			routes = nil
		}
		defer closeAll()

		// An automatic local port is remembered as the one it got.
		if err := startRoute(&activeRoute{device: "dev", user: "root", route: &meshcentral.Route{NodeID: "node//1", RemotePort: 22}}); err != nil {
			t.Error(err)
			return
		}
		saveRoutes()
		port := routes[0].route.LocalPort
		closeAll() // as disconnect does, without saving
		restoreRoutes()
		if len(routes) != 1 || routes[0].route.LocalPort != port || routes[0].device != "dev" || routes[0].route.NodeID != "node//1" || routes[0].user != "root" || len(routeRows) != 1 {
			t.Errorf("reopened %+v, %d rows", routes, len(routeRows))
			return
		}

		// A port taken meanwhile fails that route, which is then forgotten.
		closeAll()
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Error(err)
			return
		}
		defer l.Close()
		restoreRoutes()
		if len(routes) != 0 || profilePref("p", "routes") != "" {
			t.Errorf("routes %d, saved %q", len(routes), profilePref("p", "routes"))
		}
	})
}

// A UDP route reopens as UDP, on the port it got, and has no Open button.
func TestUDPRouteReopens(t *testing.T) {
	ui(t, func() {
		session.profile = "p"
		defer func() {
			for _, ar := range routes {
				ar.route.Close()
			}
			routes = nil
			setProfilePref("p", "routes", "")
		}()
		if err := startRoute(&activeRoute{device: "dev", user: "", route: &meshcentral.Route{NodeID: "node//1", RemotePort: 53, UDP: true}}); err != nil {
			t.Error(err)
			return
		}
		saveRoutes()
		port := routes[0].route.LocalPort
		routes[0].route.Close()
		routes = nil
		restoreRoutes()
		if len(routes) != 1 || !routes[0].route.UDP || routes[0].route.LocalPort != port || len(routeRows) != 1 {
			t.Errorf("reopened %+v", routes)
			return
		}
		if !routeRows[0].open.IsHidden() {
			t.Error("a UDP route without a preset shows Open")
		}
	})
}

func TestRDPURL(t *testing.T) {
	r := &meshcentral.Route{LocalPort: 40123, RemotePort: 3389}
	if got := rdpURL(r, "linux").String(); got != "rdp://127.0.0.1:40123" {
		t.Errorf("linux: %s", got)
	}
	if got := rdpURL(r, "darwin").String(); got != "rdp://full%20address=s:127.0.0.1:40123" {
		t.Errorf("darwin: %s", got)
	}
	if !(&activeRoute{route: r}).opens() {
		t.Error("RDP route has no Open action")
	}
}

func TestWebURL(t *testing.T) {
	for port, want := range map[int]string{
		80:   "http://127.0.0.1:40123",
		5000: "http://127.0.0.1:40123",
		8443: "https://127.0.0.1:40123",
	} {
		r := &meshcentral.Route{LocalPort: 40123, RemotePort: port}
		if got := webURL(r, opener(port, false, "").Open).String(); got != want {
			t.Errorf("port %d: %s, want %s", port, got, want)
		}
	}
}

func TestRouteClientAddresses(t *testing.T) {
	for _, tc := range []struct {
		bind, host, addr string
	}{
		{"", "127.0.0.1", "127.0.0.1:40123"},
		{"0.0.0.0", "127.0.0.1", "127.0.0.1:40123"},
		{"127.0.0.2", "127.0.0.2", "127.0.0.2:40123"},
		{"localhost", "localhost", "localhost:40123"},
		{"::", "::1", "[::1]:40123"},
		{"0:0:0:0:0:0:0:0", "::1", "[::1]:40123"},
		{"::ffff:0.0.0.0", "127.0.0.1", "127.0.0.1:40123"},
		{"::1", "::1", "[::1]:40123"},
		{"2001:db8::1", "2001:db8::1", "[2001:db8::1]:40123"},
		{"fe80::1%eth0", "fe80::1%eth0", "[fe80::1%eth0]:40123"},
	} {
		t.Run(tc.bind, func(t *testing.T) {
			r := &meshcentral.Route{NodeID: "address-test", BindAddress: tc.bind, LocalPort: 40123, RemotePort: 22}
			if got := localAddr(r); got != tc.addr {
				t.Errorf("local address = %q, want %q", got, tc.addr)
			}
			wantSSH := "ssh -p 40123 " + tc.host
			if got := (&activeRoute{route: r}).copyText(); got != wantSSH {
				t.Errorf("SSH command = %q, want %q", got, wantSSH)
			}
			for _, port := range []int{80, 443, 3389} {
				r.RemotePort = port
				link := (&activeRoute{route: r}).copyText()
				scheme := "http"
				if port == 443 {
					scheme = "https"
				} else if port == 3389 {
					scheme = "rdp"
					link = rdpURL(r, "linux").String()
				}
				u, err := url.Parse(link)
				if err != nil {
					t.Errorf("invalid %s URL %q: %v", scheme, link, err)
				} else if u.Scheme != scheme || u.Hostname() != tc.host || u.Port() != "40123" {
					t.Errorf("%s URL = %q, want host %q and port 40123", scheme, link, tc.host)
				}
			}
		})
	}
}

func TestSSHOpen(t *testing.T) {
	ui(t, func() {
		setDevices([]meshcentral.Device{{Id: "node//1", MeshID: "m", Name: "Lab-Bench_1", Pwr: 1}})
	})
	r := &meshcentral.Route{NodeID: "node//1", LocalPort: 40123, RemotePort: 22}
	want := "ssh -p 40123 -l root -o HostKeyAlias=lab-bench-1 127.0.0.1"
	if got := (&activeRoute{route: r, user: "root"}).copyText(); got != want {
		t.Fatalf("copy %q, want %q", got, want)
	}
	if runtime.GOOS != "linux" {
		return
	}
	// The first terminal found runs ssh with the same arguments.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ptyxis"), []byte("#!/bin/sh\necho \"$@\" > \"$0.args\"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", dir)
	if err := (&activeRoute{route: r, user: "root"}).open(); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for range 50 {
		if got, _ = os.ReadFile(filepath.Join(dir, "ptyxis.args")); len(got) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if string(got) != "-- "+want+"\n" {
		t.Fatalf("terminal got %q", got)
	}
	os.Remove(filepath.Join(dir, "ptyxis"))
	if err := (&activeRoute{route: r, user: "root"}).open(); err == nil || !strings.Contains(err.Error(), "No terminal") {
		t.Fatalf("without a terminal: %v", err)
	}
}

func TestShellTabs(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "G", Name: "a", Pwr: 1}, {Id: "b", MeshID: "m", Group: "G", Name: "b", Pwr: 1}})
		// No server, the sessions fail and say so in their tabs.
		openShell(devices[0], 1, consent{})
		openShell(devices[1], 6, consent{})
		if tabs.Count() != 4 || tabs.TabText(3) != "b · PowerShell" || tabs.CurrentIndex() != 3 {
			t.Errorf("%d tabs, last %q, current %d", tabs.Count(), tabs.TabText(3), tabs.CurrentIndex())
			return
		}
		if shellAt(0) != nil || shellAt(1) != nil || shellAt(2) != shells[0] {
			t.Error("shellAt maps tabs wrong")
			return
		}
		// Dragged to the front, the tab still maps to its shell and closes it.
		tabs.TabBar().MoveTab(2, 0)
		if shellAt(0) != shells[0] || shellAt(3) != shells[1] {
			t.Error("shellAt maps moved tabs wrong")
			return
		}
		tabs.TabCloseRequested(0)
		if tabs.Count() != 3 || len(shells) != 1 || tabs.TabText(2) != "b · PowerShell" {
			t.Errorf("after close: %d tabs, %d shells", tabs.Count(), len(shells))
			return
		}
		disconnect()
		if tabs.Count() != 2 || len(shells) != 0 {
			t.Errorf("disconnect left %d tabs", tabs.Count()-2)
		}
	})
}

func TestFailedShellMarksTabClosed(t *testing.T) {
	var st *shellTab
	ui(t, func() {
		// No control socket is connected, so the shell fails immediately.
		openShell(meshcentral.Device{Id: "n", Name: "unavailable"}, 1, consent{})
		st = shells[len(shells)-1]
	})
	t.Cleanup(func() { mainthread.Wait(func() { closeShell(st) }) })
	deadline := time.Now().Add(time.Second)
	for {
		var title string
		mainthread.Wait(func() { title = tabs.TabText(tabs.IndexOf(st.t.w)) })
		if title == "unavailable · closed" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("failed shell still looks active: %q", title)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTreeRetainsItemsAcrossMoves(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		offlineChk.SetChecked(true)
		setDevices([]meshcentral.Device{
			{Id: "a", MeshID: "one", Group: "One", Name: "a", Pwr: 1},
			{Id: "b", MeshID: "two", Group: "Two", Name: "b", Pwr: 1},
			{Id: "c", MeshID: "two", Group: "Two", Name: "c", Pwr: 1},
		})
		a, b, c, group := treeItems["a"], treeItems["b"], treeItems["c"], treeItems["two"]
		selectDevice("a")
		// Remove the old group, insert into an existing group, and reorder siblings.
		setDevices([]meshcentral.Device{
			{Id: "a", MeshID: "two", Group: "Two", Name: "z", Pwr: 1},
			{Id: "b", MeshID: "two", Group: "Two", Name: "b", Pwr: 1},
			{Id: "c", MeshID: "two", Group: "Two", Name: "a", Pwr: 1},
		})
		if treeItems["a"] != a || treeItems["b"] != b || treeItems["c"] != c || treeItems["two"] != group {
			t.Error("moving devices replaced native items")
		}
		if deviceTree.TopLevelItemCount() != 1 || group.ChildCount() != 3 {
			t.Error("incorrect group or child count")
		}
		for i, id := range []string{"c", "b", "a"} {
			if got := group.Child(i).Data(0, int(qt.UserRole)).ToString(); got != id {
				t.Errorf("child %d = %q, want %q", i, got, id)
			}
		}
		if selectedID != "a" || !a.IsSelected() {
			t.Error("group move lost selection")
		}
	})
}

func TestHiddenTreeDefersChanges(t *testing.T) {
	ui(t, func() {
		win = qt.NewQMainWindow2()
		defer func() { win.DeleteLater(); win = nil }()
		win.Hide()
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Name: "a", Pwr: 1}})
		setDevices([]meshcentral.Device{{Id: "b", MeshID: "m", Name: "b", Pwr: 1}})
		if !treeDirty || treeItems["b"] != nil {
			t.Error("hidden tree was updated eagerly")
		}
		win.Show()
		rebuildTree() // the main window show handler flushes deferred changes
		if treeDirty || treeItems["a"] != nil || treeItems["b"] == nil {
			t.Error("show did not reconcile the latest device list")
		}
		win.Hide()
	})
}

func TestRecentRanking(t *testing.T) {
	ui(t, func() {
		session.profile = "p"
		start := time.Unix(1_700_000_000, 0)
		clock := start
		timeNow = func() time.Time { return clock }
		defer func() { timeNow = time.Now }()

		// Three uses two weeks old count less than two today.
		shell := recentAction{Kind: "shell", NodeID: "a", Device: "a", Protocol: 1}
		cmd := recentAction{Kind: "command", NodeID: "b", Device: "b", Command: "uptime"}
		for range 3 {
			recordRecent(shell)
		}
		clock = start.Add(14 * 24 * time.Hour)
		recordRecent(cmd)
		recordRecent(cmd)
		if len(recent) != 2 || recent[0].Kind != "command" || recent[0].Uses != 2 || recent[1].Uses != 3 || len(recentRows) != 2 {
			t.Errorf("ranked %+v, %d rows", recent, len(recentRows))
			return
		}

		// Pinned comes first, and past recentKeep only unpinned ones drop,
		// never the one just used.
		recent[1].Pinned = true
		sortRecent()
		var last recentAction
		for i := range recentKeep + 5 {
			last = recentAction{Kind: "shell", NodeID: fmt.Sprint("n", i), Protocol: 1}
			recordRecent(last)
		}
		if len(recent) != recentKeep+1 || recent[0].id() != shell.id() ||
			!slices.ContainsFunc(recent, func(a *recentAction) bool { return a.id() == last.id() }) {
			t.Errorf("kept %d, first %+v", len(recent), recent[0])
			return
		}

		// Saved per profile.
		loadRecent()
		if len(recent) != recentKeep+1 || !recent[0].Pinned {
			t.Errorf("reloaded %d", len(recent))
		}
		session.profile = "q"
		loadRecent()
		if len(recent) != 0 {
			t.Errorf("profile q has %d", len(recent))
		}
	})
}

func TestRecentRouteReplay(t *testing.T) {
	ui(t, func() {
		session.profile = "p"
		setConnected(true)
		setDevices([]meshcentral.Device{{Id: "a", MeshID: "m", Group: "G", Name: "a", Pwr: 1}})
		closeAll := func() {
			for _, ar := range routes {
				ar.route.Close()
			}
			routes = nil
		}
		defer closeAll()

		// A running route is reused, the automatic local port stays automatic.
		useRoute(&activeRoute{device: "a", route: &meshcentral.Route{NodeID: "a", RemotePort: 5900}}, false)
		replayRecent(recent[0])
		if len(routes) != 1 || len(recent) != 1 || recent[0].Uses != 2 || recent[0].LocalPort != 0 {
			t.Errorf("%d routes, recent %+v", len(routes), recent)
			return
		}
		// Once stopped, replaying starts it again.
		closeAll()
		replayRecent(recent[0])
		if len(routes) != 1 || routes[0].route.RemotePort != 5900 || recent[0].Uses != 3 {
			t.Errorf("%d routes after replay, recent %+v", len(routes), recent)
		}
	})
}

// The About dialog puts the bundled mcc on PATH: installs a copy into
// ~/.local/bin, offers another build of it as an update, and removes it.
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

	// button finds the dialog's mcc button, closing the messages before it.
	button := func() (b *qt.QPushButton) {
		for _, w := range qt.QApplication_AllWidgets() {
			switch {
			case w.WindowTitle() == "mcc command" && w.IsWindow():
				w.Close()
			case w.MetaObject().ClassName() == "QPushButton" && w.IsVisible():
				if pb := qt.UnsafeNewQPushButton(w.UnsafePointer()); strings.HasSuffix(pb.Text(), "mcc command") {
					b = pb
				}
			}
		}
		return b
	}
	// click presses it and waits for the label to change.
	click := func(want string) {
		t.Helper()
		var before string
		mainthread.Wait(func() { b := button(); before = b.Text(); b.Click() })
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var got string
			mainthread.Wait(func() { settle(); got = button().Text() })
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("after %q the button says %q, want %q", before, got, want)
			}
		}
	}
	label := func() (s string) { mainthread.Wait(func() { s = button().Text() }); return s }

	closeAbout := func() {
		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.WindowTitle() == "About" {
				w.Close()
			}
		}
	}
	ui(t, showAbout)
	defer mainthread.Wait(closeAbout)
	if got := label(); got != "Install mcc command" {
		t.Fatalf("button says %q without a copy", got)
	}
	click("Remove mcc command")
	if b, _ := os.ReadFile(dest); !bytes.Equal(b, self) {
		t.Fatal("installed copy differs from the bundled mcc")
	}

	// Another build of the CLI, as left by an older AppImage.
	os.WriteFile(dest, append(slices.Clone(self), 0), 0o755)
	mainthread.Wait(func() { closeAbout(); settle(); showAbout() })
	if got := label(); got != "Update mcc command" {
		t.Fatalf("button says %q for another build", got)
	}
	click("Remove mcc command")
	click("Install mcc command")
	if _, err := os.Stat(dest); err == nil {
		t.Fatal("remove left the copy")
	}
}

func TestHideDevices(t *testing.T) {
	ui(t, func() {
		hideListBtn.Click()
		if !devicePane.IsHidden() || showListBtn.IsHidden() || pref("hideDevices") == "" {
			t.Error("the device list did not hide")
		}
		buildUI()
		if !devicePane.IsHidden() || showListBtn.IsHidden() {
			t.Error("a rebuild showed the hidden device list")
		}
		showListBtn.Click()
		if devicePane.IsHidden() || !showListBtn.IsHidden() || pref("hideDevices") != "" {
			t.Error("the device list did not come back")
		}
	})
}

func TestShowOfflineKept(t *testing.T) {
	ui(t, func() {
		if offlineChk.IsChecked() {
			t.Error("Show offline started on")
		}
		offlineChk.Click()
		loadPrefs(prefs.path) // as the next start does
		buildUI()
		if !offlineChk.IsChecked() {
			t.Error("the next start forgot Show offline")
		}
		offlineChk.Click()
		if pref("showOffline") != "" {
			t.Error("turning Show offline off wasn't kept")
		}
	})
}

func TestHideLog(t *testing.T) {
	ui(t, func() {
		if logView.IsHidden() || !logBtn.IsChecked() {
			t.Error("the log started hidden")
		}
		logBtn.Click()
		if !logView.IsHidden() || logBtn.IsChecked() || pref("hideLog") == "" {
			t.Error("the log did not hide")
		}
		loadPrefs(prefs.path) // as the next start does
		buildUI()
		if !logView.IsHidden() || logBtn.IsChecked() {
			t.Error("the next start showed the hidden log")
		}
		logBtn.Click()
		if logView.IsHidden() || !logBtn.IsChecked() || pref("hideLog") != "" {
			t.Error("the log did not come back")
		}
	})
}

// About shows the app icon, and links a release's own notes, other builds
// the list of releases.
func TestAbout(t *testing.T) {
	ui(t, func() {})
	saved := version
	t.Cleanup(func() { version = saved })
	for v, want := range map[string]string{
		"v1.10.0":            `/releases/tag/v1.10.0"`,
		"v1.10.0-2-g7010538": `/releases"`,
		"":                   `/releases"`,
	} {
		mainthread.Wait(func() {
			version = v
			showAbout()
			var about *qt.QWidget
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.WindowTitle() == "About" && w.IsVisible() {
					about = w
				}
			}
			if about == nil {
				t.Fatal("no About dialog")
			}
			defer about.Close()
			icon, link := false, ""
			for _, o := range about.Children() {
				if !o.Inherits("QLabel") {
					continue
				}
				l := qt.UnsafeNewQLabel(o.UnsafePointer())
				if pm := l.Pixmap(qt.ReturnByValue); !pm.IsNull() {
					icon = true
				}
				if strings.Contains(l.Text(), "Release notes") {
					link = l.Text()
				}
			}
			if !icon {
				t.Error("About has no icon")
			}
			if !strings.Contains(link, want) {
				t.Errorf("version %q links %s, want %s", v, link, want)
			}
		})
	}
}

// Add route opens on the preset of the last route started.
func TestAddRouteRemembersPreset(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		setDevices([]meshcentral.Device{{Id: "n", MeshID: "m", Group: "G", Name: "dev", Pwr: 1}})
		defer disconnect()
		selectDevice("n")
		defer func() {
			for _, ar := range routes {
				ar.route.Close()
			}
			routes = nil
		}()
		// open shows the dialog, its preset combo and remote port.
		open := func() (*qt.QDialog, *qt.QComboBox, *qt.QLineEdit) {
			showAddRoute()
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.WindowTitle() != "Route to dev" || !w.IsVisible() {
					continue
				}
				var c *qt.QComboBox
				var edits []*qt.QLineEdit
				for _, o := range w.Children() {
					if o.Inherits("QComboBox") && c == nil { // Preset, then Protocol
						c = qt.UnsafeNewQComboBox(o.UnsafePointer())
					} else if o.Inherits("QLineEdit") {
						edits = append(edits, qt.UnsafeNewQLineEdit(o.UnsafePointer()))
					}
				}
				return qt.UnsafeNewQDialog(w.UnsafePointer()), c, edits[0]
			}
			t.Fatal("no Add route dialog")
			return nil, nil, nil
		}

		d, c, port := open()
		if c.CurrentText() != "SSH (22)" || port.Text() != "22" {
			t.Errorf("first opened on %q, port %q", c.CurrentText(), port.Text())
		}
		c.SetCurrentIndex(c.FindText("RDP (3389)"))
		c.Activated(c.CurrentIndex())
		d.Accept()
		if pref("routePreset") != "3389" {
			t.Errorf("remembered %q", pref("routePreset"))
		}

		d, c, port = open()
		if c.CurrentText() != "RDP (3389)" || port.Text() != "3389" {
			t.Errorf("reopened on %q, port %q", c.CurrentText(), port.Text())
		}
		d.Reject()

		// A UDP preset is remembered with its protocol and starts a UDP route.
		saveCustomPresets([]routePreset{{Name: "Resolver", Port: 53, UDP: true, Open: "none"}})
		defer saveCustomPresets(nil)
		d, c, _ = open()
		c.SetCurrentIndex(c.FindText("Resolver (53/udp)"))
		c.Activated(c.CurrentIndex())
		d.Accept()
		if pref("routePreset") != "53/udp" || len(routes) == 0 || !routes[len(routes)-1].route.UDP {
			t.Errorf("remembered %q, last route %+v", pref("routePreset"), routes)
		}
		d, c, _ = open()
		if c.CurrentText() != "Resolver (53/udp)" {
			t.Errorf("reopened on %q", c.CurrentText())
		}
		d.Reject()
	})
}

// Add route asks for the user only for SSH, Recent remembers it for the
// device's next SSH route and a reused route takes the new one.
func TestAddRouteSSHUser(t *testing.T) {
	ui(t, func() {
		session.profile = "p"
		setConnected(true)
		setDevices([]meshcentral.Device{{Id: "n", MeshID: "m", Group: "G", Name: "dev", Pwr: 1}})
		defer disconnect()
		selectDevice("n")
		defer func() {
			for _, ar := range routes {
				ar.route.Close()
			}
			routes = nil
		}()
		// open shows the dialog with its Start button, remote port, target
		// host and user.
		open := func() (*qt.QDialog, *qt.QPushButton, *qt.QLineEdit, *qt.QLineEdit, *qt.QLineEdit) {
			showAddRoute()
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.WindowTitle() != "Route to dev" || !w.IsVisible() {
					continue
				}
				var start *qt.QPushButton
				var edits []*qt.QLineEdit
				for _, o := range w.Children() {
					if o.Inherits("QDialogButtonBox") {
						start = qt.UnsafeNewQDialogButtonBox(o.UnsafePointer()).Button(qt.QDialogButtonBox__Ok)
					} else if o.Inherits("QLineEdit") {
						edits = append(edits, qt.UnsafeNewQLineEdit(o.UnsafePointer()))
					}
				}
				return qt.UnsafeNewQDialog(w.UnsafePointer()), start, edits[0], edits[1], edits[2]
			}
			t.Fatal("no Add route dialog")
			return nil, nil, nil, nil, nil
		}

		setPref("routePreset", "22")
		d, start, port, target, user := open()
		// user@host in Target host, as mcc ssh takes it, doesn't start.
		target.SetText("root@10.0.0.5")
		if start.IsEnabled() {
			t.Error("Start enabled with a user in Target host")
		}
		target.SetText("")
		if user.IsHidden() || user.Text() != "" {
			t.Errorf("SSH: user hidden %v, %q", user.IsHidden(), user.Text())
		}
		port.SetText("3389")
		if !user.IsHidden() {
			t.Error("user shown for RDP")
		}
		user.SetText("-oProxyCommand=x")
		if !start.IsEnabled() {
			t.Error("a hidden user blocks Start")
		}
		port.SetText("22")
		if start.IsEnabled() {
			t.Error("Start enabled with an invalid user")
		}
		user.SetText("root")
		d.Accept()
		if len(routes) != 1 || routes[0].user != "root" || recent[0].User != "root" {
			t.Fatalf("routes %+v, recent %+v", routes, recent[0])
		}

		// The next one opens on root, a changed user goes to the running route.
		// Recent keeps whole seconds, the second route is a minute later.
		clock := timeNow
		defer func() { timeNow = clock }()
		timeNow = func() time.Time { return clock().Add(time.Minute) }
		d, _, _, _, user = open()
		if user.Text() != "root" {
			t.Errorf("reopened with user %q", user.Text())
		}
		user.SetText("admin")
		d.Accept()
		if len(routes) != 1 || routes[0].user != "admin" || lastSSHUser("n") != "admin" {
			t.Errorf("%d routes, user %q, last user %q", len(routes), routes[0].user, lastSSHUser("n"))
		}
	})
}

func TestSSHUserValid(t *testing.T) {
	for s, ok := range map[string]bool{
		"": true, "root": true, "first.last": true, "user@corp.example": true, "svc_1-a": true,
		"-oProxyCommand=x": false, "a b": false, `a"b`: false, "a'b": false, `DOM\user`: false, "%u": false, "a\nb": false,
	} {
		if (sshUserValid(s) == nil) != ok {
			t.Errorf("%q: valid %v, want %v", s, !ok, ok)
		}
	}
}

// A server's node ID can't end the snippet's quoting or add config lines.
func TestSSHConfigSafe(t *testing.T) {
	for s, want := range map[string]bool{
		"node//abc$def@ghi": true, "node/my.domain/x-Y_z": true, "default": true, "my profile": true,
		"": false, "node//x' ; touch /tmp/p ; '": false, "node//x\nMatch all": false, `a\b`: false,
		`a"b`: false, "node//%h": false, "a\tb": false,
	} {
		if sshConfigSafe(s) != want {
			t.Errorf("%q: %v, want %v", s, !want, want)
		}
	}
}

// The Power menu wakes any device, the agent's actions need it connected and
// ask first.
func TestPowerMenu(t *testing.T) {
	ui(t, func() {
		parent := qt.NewQMenu2()
		defer parent.Delete()
		for _, c := range []struct {
			conn    int
			enabled bool
		}{{1, true}, {0, false}, {4, false}} { // 4: Intel AMT only
			m := addPowerMenu(parent, meshcentral.Device{Id: "node//1", Name: "pc", Conn: c.conn})
			var got []string
			for _, a := range m.Actions() {
				got = append(got, a.Text())
				if a.Text() != "Wake up" && a.IsEnabled() != c.enabled {
					t.Errorf("conn %d: %s enabled %v", c.conn, a.Text(), a.IsEnabled())
				}
			}
			if !slices.Equal(got, []string{"Wake up", "Sleep…", "Restart…", "Power off…"}) {
				t.Errorf("menu %q", got)
			}
		}
		// Earlier tests may leave errors open, only a new one counts.
		errors := func() (n int) {
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if w.IsVisible() && w.WindowTitle() == "Error" {
					n++
				}
			}
			return n
		}
		before := errors()
		m := addPowerMenu(parent, meshcentral.Device{Id: "node//1", Name: "pc", Conn: 1})
		m.Actions()[2].Trigger()
		var asked *qt.QMessageBox
		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.IsVisible() && w.WindowTitle() == "Restart" {
				asked = qt.UnsafeNewQMessageBox(w.UnsafePointer())
			}
		}
		if asked == nil || !strings.Contains(asked.Text(), "Restart pc?") {
			t.Fatal("Restart didn't ask")
		}
		asked.Button(qt.QMessageBox__No).Click() // not connected, a send would fail with an error
		if errors() != before {
			t.Error("No still sent it")
		}
	})
}
