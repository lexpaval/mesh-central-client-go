// mcc-gui is the Qt (miqt) desktop front end for the same core as the mcc
// CLI: log in with a CLI profile, pick devices, run several port routes and
// shells.
package main

import (
	"bytes"
	"cmp"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
	"github.com/spf13/viper"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// Build details, set by the Makefile through -ldflags -X.
var version, commit, buildDate string

const appID = "com.github.lexpaval.mcc-gui"

type activeRoute struct {
	route  *meshcentral.Route
	device string
	user   string // ssh login for an SSH route, "" for ssh's default
}

// UI state, only touched from the Qt thread (background work hands results
// back through mainthread.Start).
var (
	win       *qt.QMainWindow
	connected bool
	// The status bar text shown while connected, restored after a reconnect.
	connectedStatus string
	// What connect used, for the SSH config snippet. id changes on every
	// connect and disconnect, so late results from an older session are
	// dropped. loading is set until the first device list arrives.
	session struct {
		profile  string
		insecure bool
		id       int
		loading  bool
	}
	devices    []meshcentral.Device // everything the server returned, sorted by name (setDevices)
	deviceIdx  map[string]int       // device ID -> index in devices
	selectedID string               // selected device, "" if none
	// Tree view of the devices passing the search/offline filter, by group.
	groupOrder    []string            // mesh IDs sorted by group name
	groupChildren map[string][]string // mesh ID -> device IDs sorted by name
	groupLabels   map[string][2]string
	shown         []bool // by device index, in the tree
	routes        []*activeRoute
	logLines      []string
	logView       *qt.QPlainTextEdit
	statusLabel   *qt.QLabel
	profileSel    *qt.QComboBox
	profileBar    *qt.QWidget // hidden while connected, the status shows the server
	connectBtn    *qt.QPushButton
	insecureChk   *qt.QCheckBox
	searchEntry   *qt.QLineEdit
	offlineChk    *qt.QCheckBox
	devicePane    *qt.QWidget // search, tree and device buttons
	hideListBtn   *qt.QPushButton
	showListBtn   *qt.QPushButton // the tabs' corner, while the list is hidden
	logBtn        *qt.QPushButton // shows or hides the log
	deviceTree    *qt.QTreeWidget
	treeItems     = map[string]*qt.QTreeWidgetItem{} // group and device rows by ID
	collapsed     = map[string]bool{}                // groups the user closed
	treeOrder     []string
	treeChildren  = map[string][]string{}
	treeDirty     bool
	treeBuilding  bool // selection signals from a rebuild are ignored
	routeBox      *qt.QVBoxLayout
	routeHint     *qt.QLabel
	routeRows     []*routeRow
	routesTab     *qt.QWidget
	deviceBar     *qt.QToolBar // the selected device's actions
	reloadBtn     *qt.QPushButton
	addAgentBtn   *qt.QPushButton
	reloadTimer   *time.Timer // pending debounced device list reload
	// A reload is running, and another was asked for meanwhile. A large
	// server takes seconds to send the list, overlapping loads pile up.
	reloading, reloadAgain bool
	// Right panel tabs: Recent and Routes first (not closable), then one per
	// shell.
	tabs   *qt.QTabWidget
	shells []*shellTab
	// Icon setters of the main window's widgets, rerun when the palette
	// changes (dark mode switched).
	iconSetters []func()
)

// routeChoices are the presets Add route offers: the built-in ones, then the
// user's from Settings.
func routeChoices() []routePreset { return append(slices.Clone(presets), customPresets()...) }

// presets are the built-in ports Add route offers, before the user's.
var presets = []routePreset{{Name: "SSH", Port: 22}, {Name: "RDP", Port: 3389}, {Name: "HTTP", Port: 80}, {Name: "HTTPS", Port: 443},
	{Name: "Cockpit", Port: 9090}, {Name: "VNC", Port: 5900}}

func main() {
	link := routerLinkArg()
	if link != "" && forwardLink(link) {
		return
	}
	args := os.Args
	if link != "" {
		// A link launch comes from the browser, keep its text away from
		// Qt's own options (-platformpluginpath loads libraries).
		args = args[:1]
	}
	// Windows types AltGr as Ctrl+Alt, so its characters would go to the
	// terminal and the desktop as shortcuts; Qt can tell them apart. An
	// argument, Qt reads the C runtime's environment, which os.Setenv
	// doesn't change on Windows.
	if runtime.GOOS == "windows" && os.Getenv("QT_QPA_PLATFORM") == "" && !slices.Contains(args, "-platform") {
		args = append(slices.Clip(args), "-platform", "windows:altgr")
	}
	app := qt.NewQApplication(args)
	// macOS opens links in the running app with an event, not arguments.
	app.OnEvent(func(super func(*qt.QEvent) bool, e *qt.QEvent) bool {
		if e.Type() == qt.QEvent__FileOpen {
			if u := qt.UnsafeNewQFileOpenEvent(e.UnsafePointer()).Url(); u.Scheme() == "mcrouter" {
				handleRouterLink(u.ToString())
				return true
			}
		}
		return super(e)
	})
	qt.QGuiApplication_SetDesktopFileName(appID)
	qt.QGuiApplication_SetWindowIcon(appIcon())
	viper.SetConfigFile(config.DefaultConfigPath)
	loadPrefs(filepath.Join(filepath.Dir(config.DefaultConfigPath), "mcc-gui.json"))
	applyTheme()

	meshcentral.TokenPrompt = promptToken
	meshcentral.SSOPrompt = promptSSO
	meshcentral.OnNodeEvent = onNodeEvent
	meshcentral.OnConnectionLost = func(err error) {
		mainthread.Start(func() {
			logf("Connection lost: %v", err)
			disconnect()
			showError(err)
		})
	}
	meshcentral.OnStatus = func(msg string) { logf("%s", msg) }
	meshcentral.OnControlState = func(up bool) {
		mainthread.Start(func() {
			if !connected {
				return // user already disconnected
			}
			if up {
				statusLabel.SetText(connectedStatus)
			} else {
				statusLabel.SetText("Connection lost, reconnecting...")
			}
		})
	}

	win = qt.NewQMainWindow2()
	win.SetWindowTitle("MeshCentral Client")
	win.SetCentralWidget(buildUI())
	win.Resize(1100, 700)
	// Checks when a day has passed since the last, the app may run for days.
	checkUpdates(false)
	updateTimer := qt.NewQTimer2(win.QObject)
	updateTimer.OnTimeout(func() { checkUpdates(false) })
	updateTimer.Start(int(time.Hour / time.Millisecond))
	win.OnCloseEvent(func(super func(*qt.QCloseEvent), e *qt.QCloseEvent) {
		if n := unsavedEditors(); n > 0 {
			b := qt.NewQMessageBox6(qt.QMessageBox__Question, "Unsaved changes",
				fmt.Sprintf("%d open files have unsaved changes. Quit and lose them?", n),
				qt.QMessageBox__Discard|qt.QMessageBox__Cancel, win.QWidget)
			if b.Exec() != int(qt.QMessageBox__Discard) {
				e.Ignore()
				return
			}
		}
		closeEditors()
		if connected {
			disconnect()
		}
		super(e)
	})
	win.OnShowEvent(func(super func(*qt.QShowEvent), e *qt.QShowEvent) {
		super(e)
		if treeDirty {
			rebuildTree()
		}
		refreshRows()
	})
	watchPalette(win)

	// Active-connection counts change without any UI event.
	timer := qt.NewQTimer2(win.QObject)
	timer.OnTimeout(refreshRows)
	timer.Start(1000)

	win.Show()
	listenLinks()
	if _, err := os.Stat(config.DefaultConfigPath); errors.Is(err, os.ErrNotExist) {
		if link == "" { // the link offers its own profile
			showProfileDialog(true, nil)
		}
	} else if err := config.LoadConfig(); err != nil {
		showError(fmt.Errorf("unable to read %s: %w", config.DefaultConfigPath, err))
	} else {
		refreshProfiles()
		benchStart()
		if link == "" { // a link logs in its own profile
			connectAtStart()
		}
	}
	if link != "" {
		handleRouterLink(link)
	}
	qt.QApplication_Exec()
}

// connectAtStart logs in to the profile the app opened on, the last one
// connected, when Settings says to. Its routes from the last session open
// again with it.
func connectAtStart() {
	if pref("connectOnStart") != "" && profileSel.CurrentText() != "" {
		startRetry.until = time.Now().Add(startRetryFor)
		connect(insecureChk.IsChecked())
	}
}

// Opened at login, the app can start before the network is up: connecting at
// start retries while the server can't be reached, until Connect, another
// profile or startRetryFor ends it.
var (
	startRetryFor   = 2 * time.Minute
	startRetryEvery = 5 * time.Second
	startRetry      struct {
		until time.Time // zero when not retrying
		timer *time.Timer
	}
)

func stopStartRetry() {
	startRetry.until = time.Time{}
	if startRetry.timer != nil {
		startRetry.timer.Stop()
		startRetry.timer = nil
	}
}

// retryStart schedules another connect to name if err says the server
// couldn't be reached and the retry time isn't up.
func retryStart(name string, insecure bool, err error) bool {
	var opErr *net.OpError
	if startRetry.until.IsZero() || time.Now().After(startRetry.until) ||
		!errors.As(err, &opErr) || opErr.Op != "dial" { // DNS lookup, refused, unreachable, timeout
		stopStartRetry()
		return false
	}
	statusLabel.SetText("Waiting for the network to connect to " + name + "...")
	startRetry.timer = time.AfterFunc(startRetryEvery, func() {
		mainthread.Start(func() {
			if !startRetry.until.IsZero() && !connected && profileSel.CurrentText() == name {
				connect(insecure)
			}
		})
	})
	return true
}

// watchPalette tints the icons again when w's palette changes: a theme
// picked, a profile with another one, or the system's scheme switching.
func watchPalette(w *qt.QMainWindow) {
	w.OnChangeEvent(func(super func(*qt.QEvent), e *qt.QEvent) {
		super(e)
		if e.Type() == qt.QEvent__PaletteChange {
			resetIcons()
			highlightOK = nil
			for _, set := range iconSetters {
				set()
			}
			rebuildRoutes()
			rebuildRecent()
		}
	})
}

// themed runs set now and again after a palette change, for icons of
// widgets that live as long as the window.
func themed(set func()) {
	set()
	iconSetters = append(iconSetters, set)
}

func iconButton(text, iconName, tip string) *qt.QPushButton {
	b := qt.NewQPushButton3(text)
	themed(func() { b.SetIcon(icon(iconName)) })
	if tip != "" {
		b.SetToolTip(tip)
	}
	return b
}

func hbox(margins bool, ws ...*qt.QWidget) *qt.QHBoxLayout {
	l := qt.NewQHBoxLayout2()
	if !margins {
		l.SetContentsMargins(0, 0, 0, 0)
	}
	for _, w := range ws {
		l.AddWidget(w)
	}
	return l
}

// buildUI creates the widgets into the package state, split from main so
// tests can build it without a window.
func buildUI() *qt.QWidget {
	iconSetters = nil
	clear(treeItems)
	treeOrder = nil
	clear(treeChildren)
	treeDirty = false
	clear(collapsed)
	routeRows, recentRows, shells, filesTabs, desktopTabs, detailsTabs, settingsTab = nil, nil, nil, nil, nil, nil, nil
	quick = nil
	root := qt.NewQWidget2()

	statusLabel = newElidedLabel("Disconnected")
	statusLabel.SetAlignment(qt.AlignRight | qt.AlignVCenter)
	profileSel = qt.NewQComboBox2()
	profileSel.SetSizeAdjustPolicy(qt.QComboBox__AdjustToContents)
	profileSel.SetMinimumContentsLength(12)
	profileSel.OnCurrentIndexChanged(func(int) { applyProfilePrefs() })
	insecureChk = qt.NewQCheckBox3("Skip TLS verify")
	connectBtn = qt.NewQPushButton3("Connect")
	connectBtn.SetDefault(true)
	themed(func() {
		if connected {
			connectBtn.SetIcon(icon("right-from-bracket"))
		} else {
			connectBtn.SetIcon(icon("right-to-bracket"))
		}
	})
	connectBtn.OnClicked(func() {
		if connected {
			disconnect()
		} else {
			stopStartRetry()
			connect(insecureChk.IsChecked())
		}
	})
	addProfileBtn := iconButton("", "plus", "Add profile")
	addProfileBtn.OnClicked(func() { showProfileDialog(false, nil) })
	editProfileBtn := iconButton("", "pen-to-square", "Edit profile")
	editProfileBtn.OnClicked(func() {
		for _, p := range config.GetProfiles() {
			if p.Name == profileSel.CurrentText() {
				showProfileDialog(false, &p)
			}
		}
	})
	rmProfileBtn := iconButton("", "trash-can", "Remove profile")
	rmProfileBtn.OnClicked(func() {
		name := profileSel.CurrentText()
		if name == "" || connected {
			return
		}
		confirm("Remove profile", "Remove profile "+name+" and its stored password?", func() {
			config.RemoveProfile(name)
			removeProfilePrefs(name)
			refreshProfiles()
		})
	})
	profileBar = qt.NewQWidget2()
	profileBar.SetLayout(hbox(false, qt.NewQLabel3("Profile").QWidget, profileSel.QWidget, addProfileBtn.QWidget,
		editProfileBtn.QWidget, rmProfileBtn.QWidget, insecureChk.QWidget).QLayout)
	settingsBtn := iconButton("", "gear", "Settings")
	settingsBtn.SetFlat(true)
	settingsBtn.OnClicked(openSettings)
	updateBtn = iconButton("", "download", "Open the new release's page to download it")
	updateBtn.SetFlat(true)
	updateBtn.SetVisible(false)
	updateBtn.OnClicked(openLatestRelease)
	aboutBtn := iconButton("", "circle-info", "About")
	aboutBtn.SetFlat(true)
	aboutBtn.OnClicked(showAbout)
	top := hbox(false, profileBar, connectBtn.QWidget)
	top.AddWidget2(statusLabel.QWidget, 1)
	logBtn = iconButton("", "rectangle-list", "Show the log (Ctrl+Shift+L)")
	logBtn.SetFlat(true)
	logBtn.SetCheckable(true)
	top.AddWidget(updateBtn.QWidget)
	top.AddWidget(logBtn.QWidget)
	top.AddWidget(settingsBtn.QWidget)
	top.AddWidget(aboutBtn.QWidget)

	searchEntry = qt.NewQLineEdit2()
	searchEntry.SetPlaceholderText("Search, or filter: u:alice and !g:lab")
	searchEntry.SetClearButtonEnabled(true)
	searchEntry.SetToolTip("Ctrl+K searches the devices and their actions from anywhere")
	passPaletteKey(searchEntry)
	searchAction := searchEntry.AddAction2(icon("magnifying-glass"), qt.QLineEdit__LeadingPosition)
	searchAction.SetToolTip("Search filters")
	themed(func() { searchAction.SetIcon(icon("magnifying-glass")) })
	searchAction.OnTriggered(showSearchFilters)
	// Typing opens the groups with a match. Only then, so a group collapsed
	// during a search stays collapsed through updates.
	searchEntry.OnTextChanged(func(q string) {
		if q == "" {
			applyFilter()
			return
		}
		filterDevices()
		clear(collapsed)
		rebuildTree()
	})
	offlineChk = qt.NewQCheckBox3("Show offline")
	offlineChk.SetChecked(pref("showOffline") != "")
	offlineChk.OnToggled(func(on bool) {
		setPref("showOffline", map[bool]string{true: "1"}[on])
		applyFilter()
	})
	expandBtn := iconButton("", "angles-down", "Expand all groups")
	expandBtn.SetFlat(true)
	expandBtn.OnClicked(func() { expandGroups(true) })
	collapseBtn := iconButton("", "angles-up", "Collapse all groups")
	collapseBtn.SetFlat(true)
	collapseBtn.OnClicked(func() { expandGroups(false) })
	reloadBtn = iconButton("", "rotate", "Reload the device list")
	reloadBtn.SetFlat(true)
	reloadBtn.OnClicked(refreshDevices)
	addAgentBtn = iconButton("", "plus", "Add a device: get its mesh agent or install command")
	addAgentBtn.SetFlat(true)
	addAgentBtn.OnClicked(func() { showAddAgent(selectedGroupID()) })
	filterRow := hbox(false, offlineChk.QWidget)
	filterRow.AddStretch()
	filterRow.AddWidget(addAgentBtn.QWidget)
	filterRow.AddWidget(reloadBtn.QWidget)
	filterRow.AddWidget(expandBtn.QWidget)
	filterRow.AddWidget(collapseBtn.QWidget)
	hideListBtn = iconButton("", "angles-left", "Hide the device list (Ctrl+Shift+B)")
	hideListBtn.SetFlat(true)
	filterRow.AddWidget(hideListBtn.QWidget)
	buildTree()

	// The selected device's actions, named while the pane is wide enough.
	// What doesn't fit moves to the ⋮ menu, with what is never on the bar.
	deviceBar = qt.NewQToolBar3()
	deviceBar.SetMovable(false)
	deviceBar.SetFloatable(false)
	size := deviceBar.Style().PixelMetric(qt.QStyle__PM_ButtonIconSize, nil, nil)
	deviceBar.SetIconSize(qt.NewQSize2(size, size))
	barActs = map[string]*qt.QAction{}
	action := func(key, text, iconName, tip string, f func()) *qt.QAction {
		a := deviceBar.AddActionWithText(text)
		themed(func() { a.SetIcon(icon(iconName)) })
		a.SetToolTip(tip)
		a.OnTriggered(f)
		if key != "" {
			barActs[key] = a
		}
		return a
	}
	popupFor := func(m *qt.QMenu, a *qt.QAction) { popupBelow(m, deviceBar.WidgetForAction(a)) }
	withDevice := func(f func(meshcentral.Device)) func() {
		return func() {
			if d, ok := selectedDevice(); ok {
				f(d)
			}
		}
	}
	var shellAct, consentAct *qt.QAction
	shellAct = action("shell", "Shell", "terminal", "Open a shell on the device", withDevice(func(d meshcentral.Device) {
		if menu := shellMenu(d); menu != nil {
			popupFor(menu, shellAct)
		} else {
			openShell(d, 1, consent{})
		}
	}))
	deskAct := action("desktop", "Desktop", "display", "Show and control the device's screen", withDevice(func(d meshcentral.Device) { openDesktop(d, consent{}) }))
	filesAct := action("files", "Files", "folder", "Browse, transfer and edit the device's files", withDevice(func(d meshcentral.Device) { openFilesTab(d, consent{}) }))
	consentAct = action("consent", "User consent", "user-check", "Open the desktop, a shell or files asking the device's user first, or with a privacy bar on its screen", withDevice(func(d meshcentral.Device) {
		if !noAgent(d) {
			popupFor(consentMenu(d, nil), consentAct)
		}
	}))
	capActs = []capAct{
		{shellAct, meshcentral.CapTerminal, shellAct.ToolTip()},
		{deskAct, meshcentral.CapDesktop, deskAct.ToolTip()},
		{filesAct, meshcentral.CapFiles, filesAct.ToolTip()},
		{consentAct, 0, consentAct.ToolTip()},
	}
	action("details", "Details", "circle-info", "Show the device's details: system, hardware and network", withDevice(openDetails))
	action("run", "Run command", "play", "Run a command on the device", showRunCommand)
	action("route", "Add route", "plus", "Forward a local port to the device", showAddRoute)
	var moreAct *qt.QAction
	moreAct = action("", "More", "ellipsis-vertical", "More actions for the device", func() {
		if m := moreMenu(); m != nil {
			popupFor(m, moreAct)
		}
	})
	// Names go beside the icons from the left as far as they fit, then the
	// actions themselves leave from the right, ⋮ stays.
	fitting := false
	deviceBar.OnResizeEvent(func(super func(*qt.QResizeEvent), e *qt.QResizeEvent) {
		super(e)
		if fitting {
			return
		}
		fitting = true
		acts := deviceBar.Actions()
		acts = acts[:len(acts)-1] // ⋮
		var btns []*qt.QToolButton
		for _, a := range acts {
			a.SetVisible(true)
			b := qt.UnsafeNewQToolButton(deviceBar.WidgetForAction(a).UnsafePointer())
			b.SetToolButtonStyle(qt.ToolButtonTextBesideIcon)
			btns = append(btns, b)
		}
		fits := func() bool { return deviceBar.SizeHint().Width() <= e.Size().Width() }
		for i := len(btns) - 1; i >= 0 && !fits(); i-- {
			btns[i].SetToolButtonStyle(qt.ToolButtonIconOnly)
		}
		for i := len(acts) - 1; i >= 0 && !fits(); i-- {
			acts[i].SetVisible(false)
		}
		fitting = false
	})

	left := qt.NewQWidget2()
	devicePane = left
	ll := qt.NewQVBoxLayout(left)
	ll.SetContentsMargins(0, 0, 0, 0)
	ll.AddWidget(searchEntry.QWidget)
	ll.AddWidget(deviceBar.QWidget)
	ll.AddLayout(filterRow.QLayout)
	ll.AddWidget2(deviceTree.QWidget, 1)

	// The Routes tab, a column of route rows.
	routeHint = qt.NewQLabel3("No routes. Select a device and add one.")
	routeHint.SetForegroundRole(qt.QPalette__PlaceholderText)
	routeHint.SetAlignment(qt.AlignCenter)
	routePane := qt.NewQWidget2()
	routeBox = qt.NewQVBoxLayout(routePane)
	routeBox.AddWidget(routeHint.QWidget)
	routeBox.AddStretch()
	scroll := qt.NewQScrollArea2()
	scroll.SetWidgetResizable(true)
	scroll.SetWidget(routePane)
	scroll.SetFrameShape(qt.QFrame__NoFrame)
	routesTab = scroll.QWidget

	// The Recent tab, the same kind of rows.
	recentHint = qt.NewQLabel2()
	recentHint.SetForegroundRole(qt.QPalette__PlaceholderText)
	recentHint.SetAlignment(qt.AlignCenter)
	recentHint.SetWordWrap(true)
	recentPane := qt.NewQWidget2()
	recentBox = qt.NewQVBoxLayout(recentPane)
	recentBox.AddWidget(recentHint.QWidget)
	recentBox.AddStretch()
	recentScroll := qt.NewQScrollArea2()
	recentScroll.SetWidgetResizable(true)
	recentScroll.SetWidget(recentPane)
	recentScroll.SetFrameShape(qt.QFrame__NoFrame)

	tabs = qt.NewQTabWidget2()
	tabs.OnCurrentChanged(func(int) {
		if fullscreenDesktop != nil && desktopAt(tabs.CurrentIndex()) != fullscreenDesktop {
			fullscreenDesktop.fullBtn.SetChecked(false)
		}
		for _, dt := range desktopTabs {
			if !dt.detached {
				dt.cancelClipboard()
			}
		}
	})
	tabs.SetTabsClosable(true)
	tabs.SetUsesScrollButtons(true)
	tabs.SetElideMode(qt.ElideRight)
	// Tabs reorder by dragging, so they're always found by their widget,
	// never by a fixed index.
	tabs.SetMovable(true)
	tabs.AddTab2(recentScroll.QWidget, icon("clock-rotate-left"), "Recent")
	tabs.AddTab2(scroll.QWidget, icon("network-wired"), "Routes")
	themed(func() {
		tabs.SetTabIcon(tabs.IndexOf(recentScroll.QWidget), icon("clock-rotate-left"))
		tabs.SetTabIcon(tabs.IndexOf(routesTab), icon("network-wired"))
		for _, st := range shells {
			tabs.SetTabIcon(tabs.IndexOf(st.t.w), icon("terminal"))
		}
		for _, ft := range filesTabs {
			tabs.SetTabIcon(tabs.IndexOf(ft.w), icon("folder"))
			ft.retheme()
		}
		for _, dt := range desktopTabs {
			if dt.detached {
				dt.w.SetWindowIcon(icon("display"))
			} else {
				tabs.SetTabIcon(tabs.IndexOf(dt.w), icon("display"))
			}
			dt.retheme()
		}
		for _, dv := range detailsTabs {
			tabs.SetTabIcon(tabs.IndexOf(dv.w), icon("circle-info"))
			dv.retheme()
		}
		if settingsTab != nil {
			tabs.SetTabIcon(tabs.IndexOf(settingsTab.w), icon("gear"))
			settingsTab.retheme()
		}
	})
	for i := range 2 {
		tabs.TabBar().SetTabButton(i, qt.QTabBar__RightSide, nil)
		tabs.TabBar().SetTabButton(i, qt.QTabBar__LeftSide, nil)
	}
	tabs.OnTabCloseRequested(func(i int) {
		if st := shellAt(i); st != nil {
			closeShell(st)
		} else if ft := filesAt(i); ft != nil {
			ft.requestClose()
		} else if dt := desktopAt(i); dt != nil {
			dt.close()
		} else if dv := detailsAt(i); dv != nil {
			dv.close()
		} else if sp := settingsAt(i); sp != nil {
			sp.close()
		}
	})

	logView = qt.NewQPlainTextEdit2()
	logView.SetReadOnly(true)
	logView.SetUndoRedoEnabled(false)
	logView.SetMaximumBlockCount(logMax)
	logView.SetLineWrapMode(qt.QPlainTextEdit__NoWrap)
	logView.SetFont(qt.QFontDatabase_SystemFont(qt.QFontDatabase__FixedFont))
	for _, l := range logLines {
		logView.AppendPlainText(l)
	}

	hsplit := qt.NewQSplitter3(qt.Horizontal)
	hsplit.AddWidget(left)
	hsplit.AddWidget(tabs.QWidget)
	hsplit.SetStretchFactor(1, 1)
	hsplit.SetSizes([]int{450, 650})
	hsplit.SetChildrenCollapsible(false)

	// The device list folds away for room, back from the tabs' corner, or
	// Ctrl+Shift+B either way. Not in a desktop's fullscreen, which puts it
	// back as it was.
	showListBtn = iconButton("", "angles-right", "Show the device list (Ctrl+Shift+B)")
	showListBtn.SetFlat(true)
	tabs.SetCornerWidget2(showListBtn.QWidget, qt.TopLeftCorner)
	hideListBtn.OnClicked(func() { showDevices(false) })
	showListBtn.OnClicked(func() { showDevices(true) })
	qt.NewQShortcut2(qt.NewQKeySequence2("Ctrl+Shift+B"), root.QObject).OnActivated(func() {
		if fullscreenDesktop == nil {
			showDevices(left.IsHidden())
		}
	})
	vsplit := qt.NewQSplitter3(qt.Vertical)
	vsplit.AddWidget(hsplit.QWidget)
	vsplit.AddWidget(logView.QWidget)
	vsplit.SetStretchFactor(0, 1)
	vsplit.SetSizes([]int{540, 140})
	vsplit.SetChildrenCollapsible(false)
	// The log hides for room the same way, from the top bar or Ctrl+Shift+L.
	logBtn.OnToggled(showLog)
	qt.NewQShortcut2(qt.NewQKeySequence2("Ctrl+Shift+L"), root.QObject).OnActivated(func() {
		if fullscreenDesktop == nil {
			showLog(logView.IsHidden())
		}
	})
	showDevices(pref("hideDevices") == "")
	showLog(pref("hideLog") == "")
	paletteShortcuts(root)

	rl := qt.NewQVBoxLayout(root)
	topPane := qt.NewQWidget2()
	topPane.SetLayout(top.QLayout)
	rl.AddWidget(topPane)
	rl.AddWidget2(vsplit.QWidget, 1)
	desktopChrome = []*qt.QWidget{topPane, left, logView.QWidget, tabs.TabBar().QWidget, showListBtn.QWidget}
	fullscreenDesktop = nil
	setConnected(false)
	recent = nil
	rebuildRecent()
	return root
}

// buildTree creates the device tree. Rows only carry their device or group
// ID, the delegate draws them from the device list, so updates that keep the
// tree's shape only repaint it.
func buildTree() {
	deviceTree = qt.NewQTreeWidget2()
	deviceTree.SetHeaderHidden(true)
	deviceTree.SetExpandsOnDoubleClick(false)
	deviceTree.SetAnimated(false)
	deviceTree.SetSelectionMode(qt.QAbstractItemView__SingleSelection)
	deviceTree.SetContextMenuPolicy(qt.CustomContextMenu)
	// The stock paint draws the background and selection, rows have no text
	// of their own.
	delegate := selectionDelegate(deviceTree.QAbstractItemView, func(p *qt.QPainter, opt *qt.QStyleOptionViewItem, idx *qt.QModelIndex, selected bool) {
		paintRow(p, opt.Rect(), opt.Palette(), selected, treeRowData(itemID(idx)))
	})
	// Hovering a device in use lists its sessions.
	delegate.OnHelpEvent(func(super func(*qt.QHelpEvent, *qt.QAbstractItemView, *qt.QStyleOptionViewItem, *qt.QModelIndex) bool, e *qt.QHelpEvent, view *qt.QAbstractItemView, opt *qt.QStyleOptionViewItem, idx *qt.QModelIndex) bool {
		if tip := sessionsTip(itemID(idx)); tip != "" && e.Type() == qt.QEvent__ToolTip {
			qt.QToolTip_ShowText(e.GlobalPos(), tip)
			return true
		}
		return super(e, view, opt, idx)
	})
	deviceSize, groupSize := qt.NewQSize2(0, rowHeight(false)), qt.NewQSize2(0, rowHeight(true))
	delegate.OnSizeHint(func(_ func(*qt.QStyleOptionViewItem, *qt.QModelIndex) *qt.QSize, _ *qt.QStyleOptionViewItem, idx *qt.QModelIndex) *qt.QSize {
		if _, ok := groupChildren[itemID(idx)]; ok {
			return groupSize
		}
		return deviceSize
	})

	deviceTree.OnItemSelectionChanged(func() {
		if treeBuilding {
			return
		}
		selectedID = ""
		if sel := deviceTree.SelectedItems(); len(sel) > 0 {
			selectedID = sel[0].Data(0, int(qt.UserRole)).ToString()
		}
		updateDeviceBar()
	})
	// A group row isn't a device, clicking it folds the group instead.
	deviceTree.OnItemClicked(func(item *qt.QTreeWidgetItem, _ int) {
		if _, ok := groupChildren[item.Data(0, int(qt.UserRole)).ToString()]; ok {
			item.SetExpanded(!item.IsExpanded())
		}
	})
	deviceTree.OnItemDoubleClicked(func(item *qt.QTreeWidgetItem, _ int) {
		if d, ok := shownDevice(item.Data(0, int(qt.UserRole)).ToString()); ok {
			openDefault(d)
		}
	})
	deviceTree.OnItemExpanded(func(item *qt.QTreeWidgetItem) {
		if !treeBuilding {
			delete(collapsed, item.Data(0, int(qt.UserRole)).ToString())
		}
	})
	deviceTree.OnItemCollapsed(func(item *qt.QTreeWidgetItem) {
		if !treeBuilding {
			collapsed[item.Data(0, int(qt.UserRole)).ToString()] = true
		}
	})
	deviceTree.OnKeyPressEvent(func(super func(*qt.QKeyEvent), e *qt.QKeyEvent) {
		if k := e.Key(); (k == int(qt.Key_Return) || k == int(qt.Key_Enter)) && connected {
			if d, ok := shownDevice(selectedID); ok {
				openDefault(d)
				return
			}
		}
		super(e)
	})
	deviceTree.OnCustomContextMenuRequested(func(pos *qt.QPoint) {
		item := deviceTree.ItemAt(pos)
		if item == nil || !connected {
			return
		}
		id := item.Data(0, int(qt.UserRole)).ToString()
		l, group := groupLabels[id]
		d, device := shownDevice(id)
		if !group && !device {
			return
		}
		m := qt.NewQMenu(deviceTree.QWidget)
		m.SetAttribute(qt.WA_DeleteOnClose)
		gp := deviceTree.Viewport().MapToGlobalWithQPoint(pos)
		if group {
			if slices.ContainsFunc(meshcentral.KnownGroups(), func(g meshcentral.Group) bool { return g.ID == id && g.Type == meshcentral.GroupAgent }) {
				m.AddAction2(icon("plus"), "Add agent…").OnTriggered(func() { showAddAgent(id) })
			}
			m.AddAction2(icon("note-sticky"), "Notes…").OnTriggered(func() { showNotes(id, l[0], true) })
			m.Popup(gp)
			return
		}
		deviceTree.SetCurrentItem(item)
		deviceMenu(m, d, nil)
		m.Popup(gp)
	})
}

// deviceMenu fills m with what can be done to d, leaving out the device
// bar's actions onBar says are showing: shell, desktop, files, consent,
// details, run and route. nil leaves out none.
func deviceMenu(m *qt.QMenu, d meshcentral.Device, onBar func(key string) bool) {
	off := func(key string) bool { return key != "" && onBar != nil && onBar(key) }
	add := func(key, ic, text string, ok bool, f func()) {
		if !off(key) {
			a := m.AddAction2(icon(ic), text)
			a.SetEnabled(ok)
			a.OnTriggered(f)
		}
	}
	notes := func() { showNotes(d.Id, deviceName(d), false) }
	if d.Local { // no agent: SSH, details and notes
		add("shell", "terminal", "SSH", true, func() { openWebSSH(d, false) })
		if d.SSHSaved {
			add("", "terminal", "SSH with another login…", true, func() { openWebSSH(d, true) })
			add("", "trash-can", "Forget SSH login…", true, func() { forgetSSHLogin(d) })
		}
		add("details", "circle-info", "Details", true, func() { openDetails(d) })
		add("", "note-sticky", "Notes…", true, notes)
		m.AddSeparator()
		add("", "copy", "Copy node ID", true, copyNodeID)
		return
	}
	can := d.Can
	if strings.Contains(strings.ToLower(d.OS), "windows") {
		add("shell", "terminal", "Command prompt", can(meshcentral.CapTerminal), func() { openShell(d, 1, consent{}) })
		add("shell", "terminal", "PowerShell", can(meshcentral.CapTerminal), func() { openShell(d, 6, consent{}) })
	} else {
		add("shell", "terminal", "Shell", can(meshcentral.CapTerminal), func() { openShell(d, 1, consent{}) })
	}
	add("files", "folder", "Files", can(meshcentral.CapFiles), func() { openFilesTab(d, consent{}) })
	add("desktop", "display", "Desktop", can(meshcentral.CapDesktop), func() { openDesktop(d, consent{}) })
	if !off("consent") {
		consentMenu(d, m)
	}
	add("details", "circle-info", "Details", true, func() { openDetails(d) })
	add("route", "plus", "Add route…", true, showAddRoute)
	add("run", "play", "Run command…", true, showRunCommand)
	add("", "note-sticky", "Notes…", true, notes)
	addPowerMenu(m, d)
	m.AddSeparator()
	add("", "copy", "Copy node ID", true, copyNodeID)
	add("", "file-code", "Copy SSH config…", true, showSSHConfig)
}

// moreMenu is the device bar's ⋮ menu: the selected device's right-click
// menu without what shows on the bar, deleted once closed. nil with no
// device selected.
func moreMenu() *qt.QMenu {
	d, ok := selectedDevice()
	if !ok {
		return nil
	}
	m := qt.NewQMenu(deviceBar.QWidget)
	m.SetAttribute(qt.WA_DeleteOnClose)
	deviceMenu(m, d, func(key string) bool { return barActs[key].IsVisible() })
	return m
}

// barActs are the device bar's actions by deviceMenu's keys.
var barActs map[string]*qt.QAction

// capAct is a device bar action the selected device's agent may not offer:
// what it opens, a meshcentral.Cap*, or 0 for any with an agent.
type capAct struct {
	a   *qt.QAction
	cap int
	tip string
}

var capActs []capAct

// updateDeviceBar disables what the selected device's agent doesn't offer,
// its tooltip says why. With no device selected they stay on, to say so.
func updateDeviceBar() {
	d, ok := shownDevice(selectedID)
	for _, ca := range capActs {
		on, tip := true, ca.tip
		switch {
		case !ok:
		case d.Local:
			on = ca.cap == meshcentral.CapTerminal // SSH
			if !on {
				tip = "Not available: the device has no agent"
			}
		case ca.cap != 0 && !d.Can(ca.cap):
			on, tip = false, "Not available: "+capNote(ca.cap)
		}
		ca.a.SetEnabled(on)
		ca.a.SetToolTip(tip)
	}
}

func itemID(idx *qt.QModelIndex) string { return idx.DataWithRole(int(qt.UserRole)).ToString() }

// shellMenu offers the shells of a Windows device, nil for others, which
// have one.
func shellMenu(d meshcentral.Device) *qt.QMenu {
	if !strings.Contains(strings.ToLower(d.OS), "windows") {
		return nil
	}
	m := qt.NewQMenu2()
	m.SetAttribute(qt.WA_DeleteOnClose)
	m.AddAction2(icon("terminal"), "Command prompt").OnTriggered(func() { openShell(d, 1, consent{}) })
	m.AddAction2(icon("terminal"), "PowerShell").OnTriggered(func() { openShell(d, 6, consent{}) })
	return m
}

func popupBelow(m *qt.QMenu, w *qt.QWidget) {
	p := qt.NewQPoint2(0, w.Height())
	defer p.Delete()
	m.Popup(w.MapToGlobalWithQPoint(p))
}

func copyNodeID() {
	if d, ok := selectedDevice(); ok {
		qt.QGuiApplication_Clipboard().SetText(d.Id)
		logf("Copied node ID of %s", deviceName(d))
	}
}

func connect(insecure bool) {
	name := profileSel.CurrentText()
	if name == "" {
		showInfo("No profile", "Add a profile first.")
		return
	}
	connectBtn.SetEnabled(false)
	profileSel.SetEnabled(false)
	statusLabel.SetText("Connecting to " + name + "...")
	go func() {
		// Not through the default profile, that's the CLI's and would be
		// saved with the next profile edit.
		p, _ := config.GetProfile(name)
		meshcentral.ApplySettings(insecure, false)
		meshcentral.ApplyAuth("", false, false)
		err := meshcentral.StartSocketAs(p)
		var id int
		mainthread.Wait(func() {
			pendingLink = "" // unused when the profile still had a login token
			// Disabled only while connecting, once connected the profile bar is hidden.
			connectBtn.SetEnabled(true)
			profileSel.SetEnabled(true)
			if err != nil {
				logf("Unable to connect with profile %s: %v", name, err)
				if !retryStart(name, insecure, err) {
					statusLabel.SetText("Disconnected")
					showError(err)
				}
				return
			}
			stopStartRetry()
			setConnected(true)
			session.id++
			id = session.id
			session.profile, session.insecure, session.loading = name, insecure, true
			setPref("lastProfile", name)
			as := "as " + p.Username
			if p.SSO {
				as = "with single sign-on"
			}
			connectedStatus = fmt.Sprintf("Connected to %s %s (profile %s)", p.Server, as, name)
			statusLabel.SetText(connectedStatus)
			logf("Connected to %s %s (profile %s), loading devices", p.Server, as, name)
			restoreRoutes()
			loadRecent()
		})
		if err != nil {
			return
		}

		// Large servers take a while to send the list, the session is already
		// up (and reported) meanwhile.
		devs, err := meshcentral.QueryDevices()
		mainthread.Start(func() {
			if id != session.id { // disconnected while loading
				return
			}
			session.loading = false
			if err != nil {
				logf("Device list failed: %v", err)
				showError(err)
				return
			}
			clear(collapsed)
			setDevices(devs)
			logf("Loaded %d devices", len(devs))
			benchLoaded()
		})
	}()
}

func disconnect() {
	session.id++
	session.loading = false
	reloading, reloadAgain = false, false
	if reloadTimer != nil {
		reloadTimer.Stop()
		reloadTimer = nil
	}
	for _, ar := range routes {
		ar.route.Close()
	}
	for _, st := range slices.Clone(shells) {
		closeShell(st)
	}
	for _, ft := range slices.Clone(filesTabs) {
		ft.close()
	}
	for _, dt := range slices.Clone(desktopTabs) {
		dt.close()
	}
	for _, dv := range slices.Clone(detailsTabs) {
		dv.close()
	}
	routes = nil
	rebuildRoutes()
	meshcentral.StopSocket()
	pendingEvents.Lock()
	pendingEvents.events = nil
	pendingEvents.Unlock()
	setDevices(nil)
	setConnected(false)
	connectedStatus = ""
	recent = nil
	rebuildRecent()
	statusLabel.SetText("Disconnected")
	logf("Disconnected")
}

func setConnected(c bool) {
	connected = c
	if c {
		connectBtn.SetText("Disconnect")
		connectBtn.SetIcon(icon("right-from-bracket"))
	} else {
		connectBtn.SetText("Connect")
		connectBtn.SetIcon(icon("right-to-bracket"))
	}
	profileBar.SetVisible(!c)
	deviceBar.SetEnabled(c)
	reloadBtn.SetEnabled(c)
	addAgentBtn.SetEnabled(c)
}

// refreshDevices reloads the list in the background. One load runs at a
// time, a request made during one reloads again once it's done.
func refreshDevices() {
	if session.loading { // the first list is on its way
		return
	}
	if reloading {
		reloadAgain = true
		return
	}
	reloading = true
	id := session.id
	go func() {
		devs, err := meshcentral.QueryDevices()
		mainthread.Start(func() {
			if !connected || id != session.id {
				return
			}
			reloading = false
			if err != nil {
				logf("Device refresh failed: %v", err)
				showError(err)
			} else {
				setDevices(devs)
			}
			if reloadAgain {
				reloadAgain = false
				refreshDevices()
			}
		})
	}()
}

// scheduleReload reloads the list once a burst of changes has settled.
func scheduleReload() {
	if reloadTimer != nil {
		return
	}
	id := session.id
	reloadTimer = time.AfterFunc(2*time.Second, func() {
		mainthread.Start(func() {
			// Stop cannot retract a callback already queued on the UI thread.
			if id != session.id {
				return
			}
			reloadTimer = nil
			if connected {
				refreshDevices()
			}
		})
	})
}

func refreshProfiles() {
	var names []string
	profiles := config.GetProfiles()
	for _, p := range profiles {
		names = append(names, p.Name)
	}
	migrateLegacyPrefs(names)
	// Picked without a switch per step, then the profile's preferences apply once.
	profileSel.BlockSignals(true)
	defer func() {
		profileSel.BlockSignals(false)
		applyProfilePrefs()
	}()
	profileSel.Clear()
	profileSel.AddItems(names)
	for i, p := range profiles {
		if p.Description != "" {
			profileSel.SetItemData2(i, qt.NewQVariant11(p.Description), int(qt.ToolTipRole))
		}
	}
	// The last one connected to, then the CLI's default.
	for _, n := range []string{pref("lastProfile"), config.GetDefaultProfileName()} {
		if i := slices.Index(names, n); i >= 0 {
			profileSel.SetCurrentIndex(i)
			return
		}
	}
	if len(names) > 0 {
		profileSel.SetCurrentIndex(0)
	}
}

// applyProfilePrefs puts the current profile's preferences in place, after
// another one was picked: theme, layout, Show offline, release check and
// Settings. Not in a desktop's fullscreen, which puts the layout back as it
// was.
func applyProfilePrefs() {
	profileSel.SetToolTip(profileSel.CurrentDataWithRole(int(qt.ToolTipRole)).ToString())
	applyTheme()
	offlineChk.SetChecked(pref("showOffline") != "")
	if fullscreenDesktop == nil {
		showDevices(pref("hideDevices") == "")
		showLog(pref("hideLog") == "")
	}
	checkUpdates(false)
	if settingsTab != nil {
		settingsTab.sync()
	}
}

// showDevices shows or hides the device list, back from the tabs' corner.
func showDevices(show bool) {
	devicePane.SetVisible(show)
	showListBtn.SetVisible(!show)
	setPref("hideDevices", map[bool]string{false: "1"}[show])
}

// showLog shows or hides the log, its top bar button pressed while shown.
func showLog(show bool) {
	logView.SetVisible(show)
	logBtn.SetChecked(show)
	setPref("hideLog", map[bool]string{false: "1"}[show])
}

// routeRow is a route in the Routes tab.
type routeRow struct {
	ar   *activeRoute
	w    *qt.QWidget
	text *rowText
	open *qt.QPushButton // hidden for a route that opens nothing
}

// rebuildRoutes recreates the route rows after routes changed.
func rebuildRoutes() {
	for _, rr := range routeRows {
		rr.w.Hide()
		rr.w.DeleteLater()
	}
	routeRows = nil
	for i, ar := range routes {
		rr := &routeRow{ar: ar, w: qt.NewQWidget2(), text: newRowText(false)}
		open := qt.NewQPushButton4(icon("arrow-up-right-from-square"), "Open")
		cp := qt.NewQPushButton4(icon("copy"), "Copy")
		stop := qt.NewQPushButton4(icon("circle-stop"), "Stop")
		row := hbox(false, rr.text.w, open.QWidget, cp.QWidget, stop.QWidget)
		row.SetStretch(0, 1)
		rr.w.SetLayout(row.QLayout)
		rr.open = open
		r := ar.route
		open.OnClicked(func() {
			if err := openCmd(r, ar.user)(); err != nil {
				showError(err)
			}
		})
		cp.OnClicked(func() {
			s := copyText(r, ar.user)
			qt.QGuiApplication_Clipboard().SetText(s)
			logf("Copied %q", s)
		})
		stop.OnClicked(func() {
			r.Close()
			routes = slices.DeleteFunc(routes, func(x *activeRoute) bool { return x == ar })
			rebuildRoutes()
			saveRoutes()
			logf("%s: stopped %s", ar.device, localAddr(r))
		})
		routeBox.InsertWidget(i, rr.w)
		routeRows = append(routeRows, rr)
		bindRouteRow(rr)
	}
	routeHint.SetVisible(len(routes) == 0)
}

// refreshRows redraws the routes and recent actions, for connection
// counts, device state and ages.
func refreshRows() {
	for _, rr := range routeRows {
		bindRouteRow(rr)
	}
	refreshRecentRows()
}

func bindRouteRow(rr *routeRow) {
	ar := rr.ar
	r := ar.route
	target := r.Target
	if target == "" {
		target = "device"
	}
	rr.open.SetVisible(opens(r)) // a preset's Open with may have changed
	svc, ic := service(r.RemotePort, r.UDP)
	d := rowData{
		title: ar.device + " · " + svc,
		sub:   fmt.Sprintf("%s » %s:%s · %d active", localAddr(r), target, portLabel(r.RemotePort, r.UDP), r.Active()),
		icon:  ic,
	}
	if i, ok := deviceIdx[r.NodeID]; ok && devices[i].Pwr == 0 {
		d.iconOff = true
		d.sub += " · device offline"
	}
	if r.Recorded() {
		d.sub += " · recorded"
	}
	rr.text.set(d)
}

// service names a remote port and picks its icon, a preset's by its client.
func service(port int, udp bool) (name, icon string) {
	if p, ok := presetFor(port, udp); ok {
		if i := slices.IndexFunc(openKinds, func(c choice) bool { return c.value == p.Open }); i >= 0 {
			icon = openKinds[i].icon
		}
		return p.Name, icon
	}
	if udp {
		switch port {
		case 53:
			return "DNS", "network-wired"
		case 123:
			return "NTP", "network-wired"
		case 161:
			return "SNMP", "network-wired"
		case 514:
			return "Syslog", "network-wired"
		}
		return fmt.Sprintf("UDP %d", port), "network-wired"
	}
	switch port {
	case 22:
		return "SSH", "terminal"
	case 3389:
		return "RDP", "desktop"
	case 80, 8080:
		return "HTTP", "globe"
	case 443, 8443:
		return "HTTPS", "globe"
	case 9090:
		return "Cockpit", "globe"
	case 5900:
		return "VNC", "display"
	}
	return fmt.Sprintf("Port %d", port), "network-wired"
}

// Node events are queued by the control socket reader and applied together,
// since every tree update walks all devices and a large server sends many
// events per second.
var pendingEvents struct {
	sync.Mutex
	events []meshcentral.NodeEvent
	armed  bool // a flush is scheduled
}

const eventFlushDelay = time.Second

func onNodeEvent(e meshcentral.NodeEvent) {
	pendingEvents.Lock()
	defer pendingEvents.Unlock()
	pendingEvents.events = append(pendingEvents.events, e)
	if !pendingEvents.armed {
		pendingEvents.armed = true
		time.AfterFunc(eventFlushDelay, func() { mainthread.Start(flushNodeEvents) })
	}
}

// flushNodeEvents applies the queued events. The tree is only rebuilt when
// its shape changed, otherwise the rows are repainted.
func flushNodeEvents() {
	pendingEvents.Lock()
	events := pendingEvents.events
	pendingEvents.events, pendingEvents.armed = nil, false
	pendingEvents.Unlock()

	// Events arriving while the first list loads are already reflected in it,
	// and a reload then would only queue behind the load.
	if len(events) == 0 || !connected || session.loading {
		return
	}
	// resort: names changed or devices were added. refilter: the tree's
	// contents may change, otherwise only rows are redrawn.
	resort, refilter := false, searchEntry.Text() != ""
	changed := false
	for _, e := range events {
		i, known := deviceIdx[e.NodeID]
		switch {
		case e.Action == "nodeconnect":
			if !known || devices[i].Local { // taken as on, nothing reports its state
				continue
			}
			d := &devices[i]
			if (d.Pwr == 0) != (e.Pwr == 0) {
				state := "online"
				if e.Pwr == 0 {
					state = "offline"
				}
				logf("%s is %s", deviceName(*d), state)
				changed, refilter = true, true
			}
			d.Conn, d.Pwr = e.Conn, e.Pwr
			if d.Conn&1 == 0 && d.Sessions != nil { // the agent's sessions ended with it
				d.Sessions, changed = nil, true
				detailsSessions(d.Id, nil)
			}
		case e.Action == "devicesessions":
			if known {
				devices[i].Sessions, changed = e.Sessions, true
				detailsSessions(e.NodeID, e.Sessions)
			}
		case e.Action == "removenode" && known:
			devices = slices.Delete(devices, i, i+1)
			reindexDevices()
			changed, refilter = true, true
		case e.Device != nil: // addnode, changenode
			d := *e.Device
			if known { // the event's state isn't live, nodeconnect keeps it
				d.Conn, d.Pwr, d.Sessions = devices[i].Conn, devices[i].Pwr, devices[i].Sessions
				resort = resort || deviceName(d) != deviceName(devices[i])
				refilter = refilter || d.MeshID != devices[i].MeshID || d.Group != devices[i].Group
				devices[i] = d
			} else {
				deviceIdx[d.Id] = len(devices)
				devices = append(devices, d)
				resort = true
			}
			changed = true
		case e.Action != "removenode":
			// Group changes, or a device change without the device, reload
			// once the burst settles.
			scheduleReload()
		}
	}
	if resort {
		sortDevices()
		refilter = true
	}
	if !changed {
		return
	}
	if refilter && filterDevices() {
		rebuildTree()
	} else {
		deviceTree.Viewport().Update()
	}
	updateDeviceBar()
	refreshRows()
}

// setDevices replaces the device list and rebuilds the tree.
func setDevices(devs []meshcentral.Device) {
	devices = devs
	sortDevices()
	applyFilter()
	updateDeviceBar()
}

// sortDevices sorts devices by name, the order the tree shows them in.
func sortDevices() {
	keys := make(map[string]string, len(devices))
	for _, d := range devices {
		keys[d.Id] = strings.ToLower(deviceName(d))
	}
	slices.SortFunc(devices, func(a, b meshcentral.Device) int {
		return cmp.Or(strings.Compare(keys[a.Id], keys[b.Id]), strings.Compare(a.Id, b.Id))
	})
	reindexDevices()
}

func reindexDevices() {
	deviceIdx = make(map[string]int, len(devices))
	for i, d := range devices {
		deviceIdx[d.Id] = i
	}
}

// shownDevice returns the device with id if the tree shows it.
func shownDevice(id string) (meshcentral.Device, bool) {
	i, ok := deviceIdx[id]
	if !ok || !shown[i] {
		return meshcentral.Device{}, false
	}
	return devices[i], true
}

// showSearchFilters lists the search prefixes, picking one adds it to the
// search's terms.
func showSearchFilters() {
	m := qt.NewQMenu(searchEntry.QWidget)
	m.SetAttribute(qt.WA_DeleteOnClose)
	for _, p := range meshcentral.SearchPrefixes {
		prefix := p.Names[0] + ":"
		m.AddActionWithText(p.Help + "\t" + strings.Join(p.Names, ": ") + ":").OnTriggered(func() {
			q := strings.TrimSpace(searchEntry.Text())
			if q != "" && !strings.HasSuffix(q, ",") && !strings.HasSuffix(q, " and") && !strings.HasSuffix(q, " or") {
				q += " and"
			}
			if q != "" {
				q += " "
			}
			searchEntry.SetText(q + prefix)
			searchEntry.SetFocus()
		})
	}
	m.AddSeparator()
	m.AddActionWithText("Join with \"and\", or with \",\" or \"or\" for either; !term excludes").SetEnabled(false)
	popupBelow(m, searchEntry.QWidget)
}

// applyFilter rebuilds the device tree from devices, keeping the selected
// device selected if it's still shown. Groups with no matching device are
// left out, the rest keep their open/closed state.
func applyFilter() {
	filterDevices()
	rebuildTree()
}

// groupAcc collects each group's counts and shown devices in filterDevices.
// children has one slice per treeBuf, so the previous shape stays intact for
// the comparison and both keep their storage.
type groupAcc struct {
	name          string
	online, total int
	children      [2][]string
}

var (
	groups  = map[string]*groupAcc{}
	treeBuf int // which children and order filterDevices fills
	orders  [2][]string
	kids    = [2]map[string][]string{{}, {}}
)

// filterDevices recomputes the tree's contents and reports whether its shape
// (the groups or the devices in them) changed.
func filterDevices() (reshaped bool) {
	oldOrder, oldChildren := groupOrder, groupChildren
	treeBuf ^= 1
	children := kids[treeBuf]
	clear(children)
	for _, g := range groups {
		g.online, g.total, g.children[treeBuf] = 0, 0, g.children[treeBuf][:0]
	}
	shown = slices.Grow(shown[:0], len(devices))[:len(devices)]
	clear(shown)

	q := meshcentral.ParseSearch(searchEntry.Text())
	for i, d := range devices {
		g := groups[d.MeshID]
		if g == nil {
			g = &groupAcc{}
			groups[d.MeshID] = g
		}
		g.name = cmp.Or(d.Group, "Unnamed group")
		g.total++
		if d.Pwr != 0 {
			g.online++
		}
		if d.Pwr == 0 && !offlineChk.IsChecked() {
			continue
		}
		if !q.Match(&devices[i]) {
			continue
		}
		g.children[treeBuf] = append(g.children[treeBuf], d.Id)
		shown[i] = true
	}

	order := orders[treeBuf][:0]
	for id, g := range groups {
		if len(g.children[treeBuf]) > 0 {
			children[id] = g.children[treeBuf]
			order = append(order, id)
		}
	}
	slices.SortFunc(order, func(a, b string) int {
		// Same-named groups keep a stable order, map order changes every pass.
		return cmp.Or(strings.Compare(strings.ToLower(groups[a].name), strings.ToLower(groups[b].name)), strings.Compare(a, b))
	})
	orders[treeBuf] = order
	groupLabels = map[string][2]string{}
	for _, id := range order {
		g := groups[id]
		groupLabels[id] = [2]string{g.name, fmt.Sprintf("%d of %d online", g.online, g.total)}
	}
	groupOrder, groupChildren = order, children

	if _, ok := shownDevice(selectedID); selectedID != "" && !ok {
		selectedID = ""
		treeBuilding = true
		deviceTree.ClearSelection()
		treeBuilding = false
	}
	return !slices.Equal(oldOrder, groupOrder) || !maps.EqualFunc(oldChildren, groupChildren, slices.Equal)
}

// rebuildTree reconciles the visible rows, retaining unaffected Qt items.
// The Go order avoids crossing into Qt for every unchanged device.
func rebuildTree() {
	if win != nil && !win.IsVisible() {
		treeDirty = true
		return
	}
	treeDirty = false
	treeBuilding = true
	defer func() { treeBuilding = false }()
	sb := deviceTree.VerticalScrollBar()
	pos := sb.Value()
	deviceTree.SetUpdatesEnabled(false)

	// Detach moved devices before removing their old groups.
	for gid, ids := range treeChildren {
		g := treeItems[gid]
		for i := len(ids) - 1; i >= 0; i-- {
			d, visible := shownDevice(ids[i])
			if visible && d.MeshID == gid {
				continue
			}
			item := g.TakeChild(i)
			if !visible {
				item.Delete()
				delete(treeItems, ids[i])
			}
			ids = slices.Delete(ids, i, i+1)
		}
		treeChildren[gid] = ids
	}
	for i := len(treeOrder) - 1; i >= 0; i-- {
		gid := treeOrder[i]
		if _, keep := groupChildren[gid]; !keep {
			deviceTree.TakeTopLevelItem(i).Delete()
			delete(treeItems, gid)
			delete(treeChildren, gid)
			treeOrder = slices.Delete(treeOrder, i, i+1)
		}
	}
	for i, gid := range groupOrder {
		g := treeItems[gid]
		if g == nil {
			g = qt.NewQTreeWidgetItem()
			v := qt.NewQVariant11(gid)
			g.SetData(0, int(qt.UserRole), v)
			v.Delete()
			g.SetFlags(qt.ItemIsEnabled)
			treeItems[gid] = g
		}
		if i >= len(treeOrder) || treeOrder[i] != gid {
			if old := slices.Index(treeOrder, gid); old >= 0 {
				deviceTree.TakeTopLevelItem(old)
				treeOrder = slices.Delete(treeOrder, old, old+1)
			}
			deviceTree.InsertTopLevelItem(i, g)
			treeOrder = slices.Insert(treeOrder, i, gid)
		}
		ids := treeChildren[gid]
		for j, id := range groupChildren[gid] {
			if j < len(ids) && ids[j] == id {
				continue
			}
			item := treeItems[id]
			if item == nil {
				item = qt.NewQTreeWidgetItem()
				v := qt.NewQVariant11(id)
				item.SetData(0, int(qt.UserRole), v)
				v.Delete()
				treeItems[id] = item
			} else if old := slices.Index(ids, id); old >= 0 {
				g.TakeChild(old)
				ids = slices.Delete(ids, old, old+1)
			}
			g.InsertChild(j, item)
			ids = slices.Insert(ids, j, id)
		}
		treeChildren[gid] = ids
		g.SetExpanded(!collapsed[gid])
	}
	if sel := treeItems[selectedID]; sel != nil {
		deviceTree.SetCurrentItem(sel)
	} else {
		deviceTree.ClearSelection()
	}
	deviceTree.SetUpdatesEnabled(true)
	sb.SetValue(pos)
	deviceTree.Viewport().Update()
}

// expandGroups opens or closes every group. Closing covers the groups the
// filter hides too, so they don't reappear open.
func expandGroups(open bool) {
	clear(collapsed)
	if !open {
		for id := range groups {
			collapsed[id] = true
		}
	}
	rebuildTree()
	if !open {
		deviceTree.ScrollToTop()
	}
}

// selectDevice selects a device row, as a click would.
func selectDevice(id string) {
	if item, ok := treeItems[id]; ok {
		deviceTree.SetCurrentItem(item)
	}
}

// treeRowData is what a tree row shows, a group or a device.
func treeRowData(id string) rowData {
	if l, ok := groupLabels[id]; ok {
		return rowData{title: l[0], sub: "  " + l[1], inline: true}
	}
	i, ok := deviceIdx[id]
	if !ok {
		return rowData{}
	}
	d := devices[i]
	rd := rowData{
		title: deviceName(d),
		sub:   strings.Join(slices.DeleteFunc([]string{d.Name, d.IP, d.OS}, func(s string) bool { return s == "" }), " · "),
		icon:  osIconName(d.OS),
	}
	if d.Local {
		rd.sub = strings.TrimPrefix(rd.sub+" · no agent", " · ")
	}
	if d.Pwr == 0 {
		rd.muted, rd.iconOff = true, true
		rd.sub = "offline · " + rd.sub
	} else {
		rd.badge = strings.Join(meshcentral.SessionUsers(d.Sessions), ", ")
	}
	return rd
}

// sessionsTip lists the sessions open on an online device, by kind, "" for
// none.
func sessionsTip(id string) string {
	i, ok := deviceIdx[id]
	if !ok || devices[i].Pwr == 0 {
		return ""
	}
	var b strings.Builder
	for _, r := range meshcentral.SessionRows(devices[i].Sessions) {
		if b.Len() == 0 {
			b.WriteString("<b>Open sessions</b>")
		}
		b.WriteString("<br>" + html.EscapeString(r.Label) + ": " + html.EscapeString(r.Text()))
	}
	return b.String()
}

func deviceName(d meshcentral.Device) string {
	if d.DisplayName != "" {
		return d.DisplayName
	}
	return d.Name
}

func selectedDevice() (meshcentral.Device, bool) {
	d, ok := shownDevice(selectedID)
	if !ok {
		showInfo("No device", "Select a device first.")
	}
	return d, ok
}

// selectedGroupID is the group of the selected row, a group's or a
// device's, "" with none.
func selectedGroupID() string {
	if _, ok := groupLabels[selectedID]; ok {
		return selectedID
	}
	if d, ok := shownDevice(selectedID); ok {
		return d.MeshID
	}
	return ""
}

// shellTab is a shell in its own tab, closing the tab ends the session.
type shellTab struct {
	t        *term
	title    string
	recorded bool
}

// openShell opens a tab with a shell on d, protocol 1 is the device's
// default shell, 6 PowerShell. It asks d's user first as c says, also when
// it reconnects.
func openShell(d meshcentral.Device, protocol int, c consent) {
	if d.Local {
		openWebSSH(d, false)
		return
	}
	if lacks(d, meshcentral.CapTerminal, "shell") {
		return
	}
	name := deviceName(d)
	t := newTerm()
	resize := make(chan struct{}, 1)
	t.onResize = func() {
		select {
		case resize <- struct{}{}:
		default:
		}
	}
	title := name
	if protocol == 6 {
		title += " · PowerShell"
	}
	st := &shellTab{t: t, title: title}
	notices := &agentNotices{device: name, kind: "shell"}
	ev := meshcentral.SessionEvents{
		Recorded: func() {
			mainthread.Start(func() {
				if !st.recorded && !t.closed {
					st.recorded = true
					tabs.SetTabText(tabs.IndexOf(t.w), title+" · recorded")
					logf("%s: the server records this shell", name)
				}
			})
		},
		// In the terminal too, as the CLI shows them.
		Notice: func(msg string) {
			if msg != "" {
				t.Write([]byte("\r\n[" + msg + "]\r\n"))
			}
			mainthread.Start(func() { notices.log(msg) })
		},
	}
	go func() {
		shellEnded(st, name, "shell", meshcentral.RunShell(d.Id, protocol, c.Ask, t.in, t, t.Size, resize, ev))
	}()

	shells = append(shells, st)
	tabs.SetCurrentIndex(tabs.AddTab2(t.w, icon("terminal"), title))
	t.w.SetFocus()
	logf("%s: shell opened%s", name, c.suffix())
	recordRecent(recentAction{Kind: "shell", NodeID: d.Id, Device: name, Protocol: protocol, consent: c})
}

// shellEnded marks st's tab closed once its session ended, err set if it
// failed. Off the Qt thread.
func shellEnded(st *shellTab, name, kind string, err error) {
	t := st.t
	msg := "\r\n[session closed]\r\n"
	if err != nil {
		msg = fmt.Sprintf("\r\n[%v]\r\n", err)
	}
	t.Write([]byte(msg))
	t.finish()
	mainthread.Start(func() {
		if !t.closed {
			closedTitle := st.title
			if st.recorded {
				closedTitle += " · recorded"
			}
			tabs.SetTabText(tabs.IndexOf(t.w), closedTitle+" · closed")
		}
	})
	if err != nil {
		logf("%s: %s ended: %v", name, kind, err)
	} else {
		logf("%s: %s closed", name, kind)
	}
}

// agentNotices logs the agent's status messages on a session, and that
// access was allowed when it takes its message back. On the Qt thread.
type agentNotices struct {
	device, kind string
	waiting      bool
}

func (a *agentNotices) log(msg string) {
	switch {
	case msg != "":
		a.waiting = true
		logf("%s: %s: %s", a.device, a.kind, msg)
	case a.waiting:
		a.waiting = false
		logf("%s: %s: access allowed", a.device, a.kind)
	}
}

func shellAt(i int) *shellTab {
	w := tabs.Widget(i)
	if w == nil {
		return nil
	}
	for _, st := range shells {
		if st.t.w.UnsafePointer() == w.UnsafePointer() {
			return st
		}
	}
	return nil
}

func closeShell(st *shellTab) {
	if !slices.Contains(shells, st) {
		return
	}
	shells = slices.DeleteFunc(shells, func(x *shellTab) bool { return x == st })
	tabs.RemoveTab(tabs.IndexOf(st.t.w))
	st.t.close()
	st.t.w.DeleteLater()
}

func showAddRoute() {
	if d, ok := selectedDevice(); ok {
		showAddRouteFor(d)
	}
}

// showAddRouteFor asks for a route to d and starts it.
func showAddRouteFor(d meshcentral.Device) {
	if noAgent(d) {
		return
	}
	name := deviceName(d)
	f := newForm("Route to "+name, "Start")
	choices := routeChoices()
	preset := qt.NewQComboBox2()
	for _, p := range choices {
		preset.AddItem(fmt.Sprintf("%s (%s)", p.Name, portLabel(p.Port, p.UDP)))
	}
	f.add("Preset", preset.QWidget)
	remotePort := f.entry("Remote port", "", "", portValidator(false))
	proto := protocolCombo(false)
	f.add("Protocol", proto.QWidget)
	isUDP := func() bool { return proto.CurrentIndex() == 1 }
	// User is only for routes that open with SSH, shown while the port does.
	isSSH := func() bool {
		p, err := strconv.Atoi(remotePort.Text())
		return err == nil && openKind(p, isUDP()) == "ssh"
	}
	// user@host, as mcc ssh takes it, would fail only once connecting.
	target := f.entry("Target host", "", "the device itself", func(s string) error {
		if !strings.Contains(s, "@") {
			return nil
		}
		if isSSH() {
			return errors.New("no @ here, put the SSH user in User")
		}
		return errors.New("a host name has no @")
	})
	user := f.entry("User", lastSSHUser(d.Id), "your local user", func(s string) error {
		if isSSH() {
			return sshUserValid(s)
		}
		return nil
	})
	showUser := func() {
		f.fl.SetRowVisible2(user.QWidget, isSSH())
		f.validate()
	}
	remotePort.OnTextChanged(func(string) { showUser() })
	proto.OnCurrentIndexChanged(func(int) { showUser() })
	pick := func(i int) {
		remotePort.SetText(strconv.Itoa(choices[i].Port))
		proto.SetCurrentIndex(0)
		if choices[i].UDP {
			proto.SetCurrentIndex(1)
		}
		target.SetText(choices[i].Target)
	}
	preset.OnActivated(pick)
	// It opens on the preset of the last route started, by port and
	// protocol as the user's presets may have moved.
	last := max(0, slices.IndexFunc(choices, func(p routePreset) bool { return portLabel(p.Port, p.UDP) == pref("routePreset") }))
	preset.SetCurrentIndex(last)
	pick(last)
	localPort := f.entry("Local port", "", "auto", portValidator(true))
	bind := f.entry("Bind address", "", "127.0.0.1", nil)
	// Open on start runs the route's Open action once it listens. The choice
	// is remembered.
	openNow := qt.NewQCheckBox3("Open on start")
	openNow.SetChecked(pref("openOnStart") != "")
	openNow.OnToggled(func(on bool) {
		v := ""
		if on {
			v = "1"
		}
		setPref("openOnStart", v)
	})
	f.addFooter(openNow.QWidget)
	f.show(0, func() {
		p := choices[preset.CurrentIndex()]
		setPref("routePreset", portLabel(p.Port, p.UDP))
		rp, _ := strconv.Atoi(remotePort.Text())
		lp, _ := strconv.Atoi(localPort.Text())
		t := strings.TrimSpace(target.Text())
		if t == "127.0.0.1" { // same as the device itself, matches the CLI
			t = ""
		}
		u := ""
		if isSSH() {
			u = strings.TrimSpace(user.Text())
		}
		useRoute(name, &meshcentral.Route{
			NodeID:      d.Id,
			BindAddress: strings.TrimSpace(bind.Text()),
			LocalPort:   lp,
			Target:      t,
			RemotePort:  rp,
			UDP:         isUDP(),
		}, u, openNow.IsChecked())
		tabs.SetCurrentWidget(routesTab)
	})
}

// useRoute starts r, or reuses a running route to the same place, records
// it in Recent and opens it if asked. user is the ssh login of an SSH route,
// a reused route takes it.
func useRoute(device string, r *meshcentral.Route, user string, open bool) {
	a := recentAction{Kind: "route", NodeID: r.NodeID, Device: device, BindAddress: r.BindAddress, LocalPort: r.LocalPort, Target: r.Target, RemotePort: r.RemotePort, UDP: r.UDP, User: user}
	i := slices.IndexFunc(routes, func(ar *activeRoute) bool {
		x := ar.route
		return x.NodeID == r.NodeID && x.BindAddress == r.BindAddress && x.Target == r.Target && x.RemotePort == r.RemotePort && x.UDP == r.UDP &&
			(r.LocalPort == 0 || x.LocalPort == r.LocalPort)
	})
	if i >= 0 {
		r = routes[i].route
		if routes[i].user != user {
			routes[i].user = user
			saveRoutes()
		}
	} else {
		if err := startRoute(device, user, r); err != nil {
			showError(err)
			return
		}
		saveRoutes()
	}
	recordRecent(a)
	if open && opens(r) {
		if err := openCmd(r, user)(); err != nil {
			showError(err)
		}
	}
}

func startRoute(device, user string, r *meshcentral.Route) error {
	r.Out = logWriter(device)
	if err := r.Start(); err != nil {
		return err
	}
	routes = append(routes, &activeRoute{route: r, device: device, user: user})
	rebuildRoutes()
	logf("%s: listening on %s for port %s", device, localAddr(r), portLabel(r.RemotePort, r.UDP))
	return nil
}

// savedRoute is a route remembered per profile, reopened on the next connect.
// LocalPort is the one it got, so clients pointed at it keep working.
type savedRoute struct {
	Device, NodeID, BindAddress, Target string
	LocalPort, RemotePort               int
	UDP                                 bool   `json:",omitempty"`
	User                                string `json:",omitempty"`
}

// saveRoutes remembers the running routes. Adding and stopping one saves,
// disconnecting doesn't, those are the routes to reopen.
func saveRoutes() {
	var saved []savedRoute
	for _, ar := range routes {
		r := ar.route
		saved = append(saved, savedRoute{ar.device, r.NodeID, r.BindAddress, r.Target, r.LocalPort, r.RemotePort, r.UDP, ar.user})
	}
	if len(saved) == 0 {
		setProfilePref(session.profile, "routes", "")
		return
	}
	b, _ := json.Marshal(saved)
	setProfilePref(session.profile, "routes", string(b))
}

// restoreRoutes reopens the routes running at the last disconnect, one that
// can't bind its port any more is logged and forgotten.
func restoreRoutes() {
	var saved []savedRoute
	if json.Unmarshal([]byte(profilePref(session.profile, "routes")), &saved) != nil {
		return
	}
	for _, sr := range saved {
		err := startRoute(sr.Device, sr.User, &meshcentral.Route{NodeID: sr.NodeID, BindAddress: sr.BindAddress, LocalPort: sr.LocalPort, Target: sr.Target, RemotePort: sr.RemotePort, UDP: sr.UDP})
		if err != nil {
			logf("%s: route for port %s not reopened, %v", sr.Device, portLabel(sr.RemotePort, sr.UDP), err)
		}
	}
	if len(routes) != len(saved) {
		saveRoutes()
	}
}

func showRunCommand() {
	if d, ok := selectedDevice(); ok {
		showRunCommandFor(d, "", false)
	}
}

// showRunCommandFor asks to run a command on d, filled in with command.
func showRunCommandFor(d meshcentral.Device, command string, runAsUser bool) {
	if noAgent(d) {
		return
	}
	f := newForm("Run on "+deviceName(d), "Run")
	cmd := f.entry("Command", "", "e.g. systemctl restart myservice", func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("required")
		}
		return nil
	})
	cmd.SetMinimumWidth(320)
	cmd.SetText(command)
	asUser := qt.NewQCheckBox3("Run as the logged-in user instead of SYSTEM/root")
	asUser.SetChecked(runAsUser)
	f.add("", asUser.QWidget)
	f.show(0, func() {
		runAsUser := 0
		if asUser.IsChecked() {
			runAsUser = 1
		}
		if err := meshcentral.RunCommand(d.Id, cmd.Text(), runAsUser); err != nil {
			showError(err)
			return
		}
		logf("%s: sent %q (no output is returned)", deviceName(d), cmd.Text())
		recordRecent(recentAction{Kind: "command", NodeID: d.Id, Device: deviceName(d), Command: cmd.Text(), AsUser: asUser.IsChecked()})
	})
}

// showSSHConfig builds a ~/.ssh/config Host block that tunnels through
// "mcc ssh --proxy", the setup VSCode Remote-SSH and plain ssh use.
func showSSHConfig() {
	d, ok := selectedDevice()
	if !ok {
		return
	}
	// The node ID comes from the server and ssh runs ProxyCommand through
	// the shell, a quote would let it add commands, a newline config lines.
	if !sshConfigSafe(d.Id) {
		showError(fmt.Errorf("the server gave %s a device ID the SSH config can't hold safely: %q", deviceName(d), d.Id))
		return
	}
	if !sshConfigSafe(session.profile) {
		showError(fmt.Errorf("the profile name %q can't go in an SSH config, rename the profile without quotes, backslashes or %%", session.profile))
		return
	}
	f := newForm("SSH config for "+deviceName(d), "Copy")
	host := f.entry("Host alias", sshAlias(d), "", nil)
	// Same default as ssh itself: the local user. Windows reports DOMAIN\user.
	userName := "root"
	if u, err := osuser.Current(); err == nil {
		userName = u.Username[strings.LastIndex(u.Username, `\`)+1:]
	}
	user := f.entry("User", userName, "", nil)
	port := f.entry("SSH port", "22", "", portValidator(false))
	mccPath := "mcc"
	if p, err := exec.LookPath("mcc"); err == nil {
		mccPath = p
	}
	mcc := f.entry("mcc path", mccPath, "", nil)
	preview := qt.NewQPlainTextEdit2()
	preview.SetReadOnly(true)
	preview.SetLineWrapMode(qt.QPlainTextEdit__NoWrap)
	preview.SetFont(qt.QFontDatabase_SystemFont(qt.QFontDatabase__FixedFont))
	preview.SetFixedHeight(preview.FontMetrics().Height()*5 + 12)
	f.add("", preview.QWidget)

	snippet := func() string {
		bin := mcc.Text()
		if strings.ContainsAny(bin, " \t") {
			bin = `"` + bin + `"`
		}
		// Single quotes keep $ in node IDs away from sh -c, mcc strips them
		// for launchers that pass them through (VSCodium). The profile is only
		// quoted when it has to be, mcc doesn't strip those.
		profile := session.profile
		if strings.Trim(profile, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != "" {
			profile = "'" + profile + "'"
		}
		cmd := fmt.Sprintf("%s ssh -i '%s' -P %s", bin, d.Id, profile)
		if port.Text() != "22" {
			cmd += " -p " + port.Text()
		}
		if session.insecure {
			cmd += " -k"
		}
		return fmt.Sprintf("Host %s\n  User %s\n  ProxyCommand %s --proxy\n", host.Text(), user.Text(), cmd)
	}
	update := func(string) { preview.SetPlainText(snippet()) }
	for _, e := range []*qt.QLineEdit{host, user, port, mcc} {
		e.OnTextChanged(update)
	}
	update("")
	f.show(640, func() {
		qt.QGuiApplication_Clipboard().SetText(snippet())
		logf("Copied SSH config for %s, paste it into ~/.ssh/config", deviceName(d))
	})
}

// sshConfigSafe is whether s can go in a ProxyCommand, quoted: no quotes or
// backslashes to end the quoting, no % for ssh to expand and no newlines or
// other control characters.
func sshConfigSafe(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return strings.ContainsRune(`'"\%`, r) || unicode.IsControl(r) })
}

// releaseTag is a release's version, as tagged.
var releaseTag = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)

func showAbout() {
	d := qt.NewQDialog(parent())
	d.SetWindowTitle("About")
	d.SetAttribute(qt.WA_DeleteOnClose)
	v := qt.NewQVBoxLayout(d.QWidget)
	// The icon beside the name and version.
	logo := qt.NewQLabel2()
	size := qt.NewQSize2(64, 64)
	ic := appIcon()
	logo.SetPixmap(ic.Pixmap3(size, d.DevicePixelRatioF()))
	ic.Delete()
	size.Delete()
	logo.SetAlignment(qt.AlignTop)
	title := qt.NewQLabel3("MeshCentral Client")
	tf := title.Font()
	tf.SetBold(true)
	tf.SetPointSizeF(tf.PointSizeF() * 1.3)
	title.SetFont(tf)
	info := qt.NewQLabel3(fmt.Sprintf("Version %s\nCommit %s, built %s\n%s, Qt %s GUI",
		cmp.Or(version, "dev"), cmp.Or(commit, "unknown"), cmp.Or(buildDate, "unknown"), runtime.Version(), qt.QLibraryInfo_Version().ToString()))
	info.SetTextInteractionFlags(qt.TextSelectableByMouse)
	names := qt.NewQVBoxLayout2()
	names.SetSpacing(2)
	names.AddWidget(title.QWidget)
	names.AddWidget(info.QWidget)
	names.AddStretch()
	header := hbox(false, logo.QWidget)
	header.SetSpacing(16)
	header.AddLayout2(names.QLayout, 1)
	v.AddLayout(header.QLayout)
	// Release builds check for updates, here on demand too.
	if releaseTag.MatchString(version) {
		status := qt.NewQLabel2()
		status.SetTextFormat(qt.RichText) // errors have no tags to tell
		status.SetOpenExternalLinks(true)
		check := qt.NewQPushButton3("Check now")
		check.SetIcon(icon("rotate"))
		check.OnClicked(func() { checkUpdates(true) })
		aboutUpdate = func() {
			status.SetText(updateStatus())
			check.SetEnabled(!checking)
		}
		aboutUpdate()
		d.OnFinished(func(int) { aboutUpdate = nil })
		row := hbox(false, status.QWidget)
		row.AddStretch()
		row.AddWidget(check.QWidget)
		v.AddLayout(row.QLayout)
	}
	v.AddSpacing(8)

	desc := qt.NewQLabel3("Desktop client for MeshCentral: shells, files, remote desktop and port routes\nto your devices, sharing profiles and 2FA login with the mcc CLI.")
	// Release notes of this version when it's a release, the list otherwise.
	const repo = "https://github.com/lexpaval/mesh-central-client-go"
	notes := repo + "/releases"
	if releaseTag.MatchString(version) {
		notes += "/tag/" + version
	}
	link := qt.NewQLabel3(fmt.Sprintf(`<a href="%s">GitHub</a> · <a href="%s">Release notes</a> · <a href="%s/issues">Report an issue</a>`, repo, notes, repo))
	link.SetOpenExternalLinks(true)
	credits := qt.NewQLabel3("MIT License. Icons by Font Awesome Free (CC BY 4.0), UI by Qt (LGPLv3) through miqt (MIT).")
	credits.SetForegroundRole(qt.QPalette__PlaceholderText)
	for _, w := range []*qt.QWidget{desc.QWidget, link.QWidget, credits.QWidget} {
		v.AddWidget(w)
	}
	box := qt.NewQDialogButtonBox4(qt.QDialogButtonBox__Close)
	// The app's icon, not the style's: only some styles (KDE's Breeze) put
	// icons on dialog buttons.
	box.Button(qt.QDialogButtonBox__Close).SetIcon(icon("xmark"))
	box.OnRejected(d.Reject)
	// The macOS bundle and the AppImage carry the mcc CLI, put on PATH here:
	// on macOS a link in /usr/local/bin to the app in Applications, after an
	// admin prompt; on Linux a copy in ~/.local/bin, since the AppImage is
	// only mounted while it runs. One from another version or copy of the
	// app is offered as an update. Remove takes it out again before the app
	// goes to the Trash.
	exe, _ := os.Executable()
	cli := filepath.Join(filepath.Dir(exe), "mcc")
	home, _ := os.UserHomeDir()
	dest := map[string]string{"darwin": "/usr/local/bin/mcc", "linux": filepath.Join(home, ".local", "bin", "mcc")}[runtime.GOOS]
	if _, err := os.Stat(cli); err == nil && dest != "" {
		btn := box.AddButton2("", qt.QDialogButtonBox__ActionRole)
		// "remove" when dest is this app's mcc, "update" when it's another
		// version or copy of it, "install" otherwise.
		state := func() string {
			if runtime.GOOS == "darwin" {
				t, _ := os.Readlink(dest)
				if t == cli {
					return "remove"
				}
				if strings.HasSuffix(t, ".app/Contents/MacOS/mcc") { // possibly moved since
					return "update"
				}
			} else if a, err := os.ReadFile(dest); err == nil {
				if b, _ := os.ReadFile(cli); bytes.Equal(a, b) {
					return "remove"
				}
			}
			// Go's build info names the module, without running the file.
			if bi, err := buildinfo.ReadFile(dest); err == nil && bi.Main.Path == "github.com/lexpaval/mesh-central-client-go" {
				return "update"
			}
			return "install"
		}
		label := func() {
			st := state()
			btn.SetText(map[string]string{"install": "Install", "update": "Update", "remove": "Remove"}[st] + " mcc command")
			btn.SetIcon(icon(map[string]string{"install": "download", "update": "rotate", "remove": "trash-can"}[st]))
		}
		label()
		open := true // the password prompt can outlive the dialog
		d.OnFinished(func(int) { open = false })
		btn.OnClicked(func() {
			// A link into a quarantined copy run from its random path, or into
			// the mounted disk image, breaks once that goes away.
			if runtime.GOOS == "darwin" && (strings.Contains(cli, "/AppTranslocation/") || strings.HasPrefix(cli, "/Volumes/")) {
				showInfo("mcc command", "Move MeshCentral Client to the Applications folder and open it from there first.")
				return
			}
			st := state()
			done := map[string]string{"install": "Installed", "update": "Updated", "remove": "Removed"}[st] + " the mcc command."
			if st != "remove" {
				done += " Open a new terminal to use it."
				if dir := filepath.Dir(dest); !slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir) {
					done += " " + dir + " isn't on your PATH yet, add it in your shell's profile."
				}
			}
			var do func() error
			if runtime.GOOS == "darwin" {
				q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
				sh := "mkdir -p /usr/local/bin && ln -sf " + q(cli) + " " + dest
				if st == "remove" {
					sh = "rm -f " + dest
				}
				script := `do shell script "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(sh) + `" with administrator privileges`
				do = func() error {
					out, err := exec.Command("osascript", "-e", script).CombinedOutput()
					if bytes.Contains(out, []byte("-128")) { // the password prompt was cancelled
						return nil
					}
					if err != nil {
						return fmt.Errorf("%s: %s", err, bytes.TrimSpace(out))
					}
					return nil
				}
			} else {
				do = func() error {
					if st == "remove" {
						return os.Remove(dest)
					}
					b, err := os.ReadFile(cli)
					if err == nil {
						err = os.MkdirAll(filepath.Dir(dest), 0o755)
					}
					// Through a rename, a running mcc keeps its old file.
					if err == nil {
						err = os.WriteFile(dest+".new", b, 0o755)
					}
					if err == nil {
						err = os.Rename(dest+".new", dest)
					}
					return err
				}
			}
			run := func() {
				btn.SetEnabled(false)
				go func() {
					err := do()
					mainthread.Start(func() {
						if open {
							btn.SetEnabled(true)
							label()
						}
						switch {
						case err != nil:
							showError(err)
						case state() != st: // not cancelled
							logf("%s", done)
							showInfo("mcc command", done)
						}
					})
				}()
			}
			if _, err := os.Lstat(dest); err == nil && st == "install" {
				confirm("mcc command", dest+" is another program called mcc. Replace it with this app's?", run)
				return
			}
			run()
		})
	}
	v.AddWidget(box.QWidget)
	d.Open()
}

// showProfileDialog adds a profile, or edits one when edit is set. The first
// run goes through CreateConfig, which writes the config file with this
// profile as its default.
func showProfileDialog(firstRun bool, edit *config.Profile) {
	title := "Set up MeshCentral server"
	switch {
	case edit != nil:
		title = "Edit profile"
	case !firstRun:
		title = "Add profile"
	}
	f := newForm(title, "Save")
	var existing []string
	for i := range profileSel.Count() {
		existing = append(existing, profileSel.ItemText(i))
	}
	name := f.entry("Name", "", "", func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("required")
		}
		if slices.Contains(existing, s) && (edit == nil || s != edit.Name) {
			return errors.New("already exists")
		}
		return nil
	})
	if firstRun {
		name.SetText("default")
	}
	description := f.entry("Description", "", "optional", nil)
	required := func(s string) error {
		if strings.TrimSpace(s) == "" {
			return errors.New("required")
		}
		return nil
	}
	server := f.entry("Server", "", "mesh.example.com", required)
	sso := qt.NewQCheckBox3("Log in with single sign-on (OIDC) in the browser")
	f.add("", sso.QWidget)
	username := f.entry("Username", "", "", nil)
	password := f.entry("Password", "", "", nil)
	password.SetEchoMode(qt.QLineEdit__Password)
	sso.OnToggled(func(on bool) {
		f.fl.SetRowVisible2(username.QWidget, !on)
		f.fl.SetRowVisible2(password.QWidget, !on)
	})
	loginKey := f.entry("Login key", "", "only if the web UI's address needs ?key=", nil)
	loginKey.SetEchoMode(qt.QLineEdit__Password)
	makeDefault := qt.NewQCheckBox3("Use as default profile")
	if !firstRun {
		f.add("", makeDefault.QWidget)
	}
	if edit != nil {
		name.SetText(edit.Name)
		description.SetText(edit.Description)
		server.SetText(edit.Server)
		username.SetText(edit.Username)
		password.SetPlaceholderText("unchanged")
		loginKey.SetText(edit.LoginKey)
		sso.SetChecked(edit.SSO)
		makeDefault.SetChecked(config.GetDefaultProfileName() == edit.Name)
	}
	f.show(460, func() {
		var err error
		if sso.IsChecked() { // logs in with a login token
			username.SetText("")
			password.SetText("")
		}
		p := config.Profile{Name: name.Text(), Server: server.Text(), Username: username.Text(), SSO: sso.IsChecked(),
			LoginKey: strings.TrimSpace(loginKey.Text()), Description: strings.TrimSpace(description.Text())}
		if firstRun {
			if err = config.CreateConfig(p, password.Text()); err == nil {
				err = config.LoadConfig()
			}
		} else if edit != nil {
			if err = config.UpdateProfile(edit.Name, p, password.Text(), makeDefault.IsChecked()); err == nil && p.Name != edit.Name {
				// The GUI's own memory of the profile follows a rename.
				renameProfilePrefs(edit.Name, p.Name)
			}
		} else {
			_, err = config.AddProfile(p, password.Text(), makeDefault.IsChecked())
		}
		if err != nil {
			showError(err)
			return
		}
		refreshProfiles()
		profileSel.SetCurrentIndex(profileSel.FindText(name.Text()))
	})
}

// promptToken runs on the StartSocket goroutine and blocks it until the user
// answers the dialog.
func promptToken(email2fa, sms2fa, emailSent bool) (string, bool) {
	type answer struct {
		token string
		ok    bool
	}
	ch := make(chan answer, 1)
	// ch holds one answer, so the dialog's own finish after a send button is dropped.
	reply := func(a answer) {
		select {
		case ch <- a:
		default:
		}
	}
	mainthread.Start(func() {
		msg := "Enter your 2FA token."
		if emailSent {
			msg = "A login token was sent by email. " + msg
		}
		d := qt.NewQDialog(parent())
		d.SetWindowTitle("Two-factor authentication")
		d.SetAttribute(qt.WA_DeleteOnClose)
		v := qt.NewQVBoxLayout(d.QWidget)
		v.AddWidget(qt.NewQLabel3(msg).QWidget)
		entry := qt.NewQLineEdit2()
		entry.SetEchoMode(qt.QLineEdit__Password)
		v.AddWidget(entry.QWidget)
		for _, s := range []struct {
			on         bool
			text, kind string
		}{{email2fa, "Send token by email", "email"}, {sms2fa, "Send token by SMS", "sms"}} {
			if s.on {
				b := qt.NewQPushButton3(s.text)
				b.SetAutoDefault(false)
				b.OnClicked(func() { reply(answer{s.kind, true}); d.Accept() })
				v.AddWidget(b.QWidget)
			}
		}
		box := qt.NewQDialogButtonBox4(qt.QDialogButtonBox__Ok | qt.QDialogButtonBox__Cancel)
		box.Button(qt.QDialogButtonBox__Ok).SetText("Log in")
		box.OnAccepted(d.Accept)
		box.OnRejected(d.Reject)
		v.AddWidget(box.QWidget)
		d.OnFinished(func(r int) {
			token := strings.TrimSpace(entry.Text())
			reply(answer{token, r == int(qt.QDialog__Accepted) && token != ""})
		})
		d.Open()
		entry.SetFocus()
	})
	a := <-ch
	return a.token, a.ok
}

func portValidator(optional bool) func(string) error {
	return func(s string) error {
		if s == "" && optional {
			return nil
		}
		if p, err := strconv.Atoi(s); err != nil || p < 1 || p > 65535 {
			return errors.New("port 1-65535")
		}
		return nil
	}
}

// localAddr is where a local client should connect, which for a wildcard
// bind is loopback.
func localAddr(r *meshcentral.Route) string {
	host := r.BindAddress
	if host == "" {
		host = "127.0.0.1"
	} else if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil {
			host = "::1"
		}
	}
	return net.JoinHostPort(host, strconv.Itoa(r.LocalPort))
}

// sshAlias names a device for ssh, the SSH config snippet's Host alias.
func sshAlias(d meshcentral.Device) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' {
			return r
		}
		return '-'
	}, strings.ToLower(cmp.Or(d.Name, deviceName(d))))
}

// sshArgs is the ssh command for an SSH route, logging in as user unless
// "". The host key is stored under the device, like with the SSH config
// snippet, not under 127.0.0.1:port, which later routes to other devices
// reuse.
func sshArgs(r *meshcentral.Route, user string) []string {
	host, port, _ := net.SplitHostPort(localAddr(r))
	args := []string{"ssh", "-p", port}
	if user != "" { // -l, not user@host: the name can't pass as an option
		args = append(args, "-l", user)
	}
	if i, ok := deviceIdx[r.NodeID]; ok {
		args = append(args, "-o", "HostKeyAlias="+sshAlias(devices[i]))
	}
	return append(args, host)
}

// sshUserValid checks an SSH route's user, "" for ssh's default. macOS
// pastes the ssh command into a script unquoted, so no quotes, backslashes
// or spaces, and nothing ssh would read as an option or expand.
func sshUserValid(s string) error {
	if s != "" && (!sshConfigSafe(s) || strings.HasPrefix(s, "-") || strings.ContainsFunc(s, unicode.IsSpace)) {
		return errors.New("no spaces, quotes, backslashes or %, and no leading -")
	}
	return nil
}

// lastSSHUser is the user of the device's last SSH route in Recent, for
// the next one.
func lastSSHUser(nodeID string) string {
	var last *recentAction
	for _, a := range recent {
		if a.Kind == "route" && a.NodeID == nodeID && openKind(a.RemotePort, a.UDP) == "ssh" && (last == nil || a.Last > last.Last) {
			last = a
		}
	}
	if last == nil {
		return ""
	}
	return last.User
}

// terminals are tried in order on Linux, with the flag that runs a command.
var terminals = [][]string{
	{"xdg-terminal-exec"}, {"x-terminal-emulator", "-e"}, {"ptyxis", "--"}, {"gnome-terminal", "--"},
	{"konsole", "-e"}, {"xfce4-terminal", "-x"}, {"alacritty", "-e"}, {"kitty"}, {"foot"}, {"xterm", "-e"},
}

// openTerminal runs args in a new terminal window.
func openTerminal(args []string) error {
	switch runtime.GOOS {
	case "windows": // a console program started from a GUI gets its own window
		return startCommand(exec.Command(args[0], args[1:]...))
	case "darwin": // the args are plain words, no quoting needed
		script := fmt.Sprintf(`tell application "Terminal" to do script "%s"`, strings.Join(args, " "))
		return startCommand(exec.Command("osascript", "-e", script, "-e", `tell application "Terminal" to activate`))
	}
	for _, t := range terminals {
		if _, err := exec.LookPath(t[0]); err == nil {
			return startCommand(exec.Command(t[0], append(t[1:], args...)...))
		}
	}
	return errors.New("no terminal emulator found, use Copy for the ssh command")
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

// opens says whether a route has an Open action, a UDP route only through
// a preset with a link or a program.
func opens(r *meshcentral.Route) bool { return openKind(r.RemotePort, r.UDP) != "none" }

func copyText(r *meshcentral.Route, user string) string {
	switch openKind(r.RemotePort, r.UDP) {
	case "ssh":
		return strings.Join(sshArgs(r, user), " ")
	case "http", "https":
		return webURL(r).String()
	case "link":
		return linkURL(r).String()
	}
	return localAddr(r)
}

// linkURL is a link preset's scheme://address:port for a route.
func linkURL(r *meshcentral.Route) *url.URL {
	p, _ := presetFor(r.RemotePort, r.UDP)
	return &url.URL{Scheme: p.Scheme, Host: localAddr(r)}
}

// webURL is the browser link for a route, https for the ports that serve TLS.
func webURL(r *meshcentral.Route) *url.URL {
	scheme := "http"
	if openKind(r.RemotePort, r.UDP) == "https" {
		scheme = "https"
	}
	return &url.URL{Scheme: scheme, Host: localAddr(r)}
}

// openCmd returns the action for the route's Open button: a terminal for
// SSH as user, the RDP client for RDP, a link or program preset's client
// and the browser for any other port.
func openCmd(r *meshcentral.Route, user string) func() error {
	switch openKind(r.RemotePort, r.UDP) {
	case "none":
		return func() error { return errors.New("this route opens nothing, Copy gives its address") }
	case "ssh":
		return func() error { return openTerminal(sshArgs(r, user)) }
	case "rdp":
		if runtime.GOOS == "windows" { // mstsc doesn't register rdp://
			return func() error { return startCommand(exec.Command("mstsc", "/v:"+localAddr(r))) }
		}
		return func() error {
			if !hasHandler("rdp") {
				return errors.New("no application opens rdp:// links, install an RDP client such as Remmina")
			}
			return openURL(rdpURL(r, runtime.GOOS))
		}
	case "link":
		return func() error {
			u := linkURL(r)
			if !hasHandler(u.Scheme) {
				return fmt.Errorf("no application opens %s:// links", u.Scheme)
			}
			return openURL(u)
		}
	case "program":
		return func() error {
			p, _ := presetFor(r.RemotePort, r.UDP)
			device := ""
			if i, ok := deviceIdx[r.NodeID]; ok {
				device = deviceName(devices[i])
			}
			if err := startCommand(programCmd(p, r, device, runtime.GOOS)); err != nil {
				return fmt.Errorf("%s: %w", p.Name, err)
			}
			return nil
		}
	}
	return func() error { return openURL(webURL(r)) }
}

// hasHandler is false when Linux has no application for scheme:// links,
// xdg-open would fail silently. Other systems say so themselves.
func hasHandler(scheme string) bool {
	if runtime.GOOS != "linux" {
		return true
	}
	out, err := exec.Command("xdg-mime", "query", "default", "x-scheme-handler/"+scheme).Output()
	return err != nil || len(bytes.TrimSpace(out)) > 0
}

// openURL opens a link in its default application. macOS gets it through
// open, QUrl would reencode Microsoft's rdp:// form.
func openURL(u *url.URL) error {
	if runtime.GOOS == "darwin" {
		return startCommand(exec.Command("open", u.String()))
	}
	q := qt.NewQUrl3(u.String())
	defer q.Delete()
	if !qt.QDesktopServices_OpenUrl(q) {
		return fmt.Errorf("no application opens %s:// links", u.Scheme)
	}
	return nil
}

// rdpURL is the rdp:// link for a route: Microsoft's clients on macOS take
// their own form, the Linux ones (Remmina, KRDC, GNOME Connections) host:port.
func rdpURL(r *meshcentral.Route, goos string) *url.URL {
	if goos == "darwin" { // url.Parse rejects the %20 in the key
		return &url.URL{Scheme: "rdp", Opaque: "//full%20address=s:" + localAddr(r)}
	}
	return &url.URL{Scheme: "rdp", Host: localAddr(r)}
}

// logWriter tags a route's tunnel output with its device name.
type logWriter string

func (w logWriter) Write(p []byte) (int, error) {
	logf("%s: %s", string(w), strings.TrimSpace(string(p)))
	return len(p), nil
}

// Lines logged since the log view was last updated, a burst (devices going
// on/offline) updates it once.
var pendingLog struct {
	sync.Mutex
	lines []string
}

const logMax = 500

// logf is safe from any goroutine, the log view keeps the last logMax lines.
func logf(format string, args ...any) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, args...)
	pendingLog.Lock()
	pendingLog.lines = append(pendingLog.lines, line)
	first := len(pendingLog.lines) == 1
	pendingLog.Unlock()
	if first {
		mainthread.Start(flushLog)
	}
}

func flushLog() {
	pendingLog.Lock()
	lines := pendingLog.lines
	pendingLog.lines = nil
	pendingLog.Unlock()
	logLines = append(logLines, lines...)
	if len(logLines) > logMax {
		logLines = slices.Clone(logLines[len(logLines)-logMax:])
	}
	for _, l := range lines {
		logView.AppendPlainText(l)
	}
}
