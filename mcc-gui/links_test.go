package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
	"github.com/spf13/viper"
	"github.com/zalando/go-keyring"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// A link says what opens it whatever its port, the user's presets stand in
// for apps by port or by name.
func TestOpener(t *testing.T) {
	ui(t, func() {
		saveCustomPresets([]routePreset{
			{Name: "PuTTY", Port: 22, Open: "program", Program: "putty"},
			{Name: "WinBox", Port: 8291, Open: "program", Program: "winbox"},
			{Name: "Grafana", Port: 3000, Open: "https"},
		})
		for _, tc := range []struct {
			port   int
			udp    bool
			app    string
			open   string
			detail string // the program or scheme
		}{
			{8444, false, "https", "https", ""},
			{443, false, "http", "http", ""},
			{2222, false, "ssh", "ssh", ""},
			{22, false, "ssh", "program", "putty"}, // the port's own, as for any SSH route
			{22, false, "scp", "sftp", ""},
			{3390, false, "rdp", "rdp", ""},
			{5900, false, "", "link", "vnc"},
			{5901, false, "vnc", "link", "vnc"},
			{9000, false, "winbox", "program", "winbox"},
			{9000, false, "nosuch", "none", ""},
			{3000, false, "custom", "https", ""},
			{9000, false, "custom", "none", ""},
			{9000, false, "", "", ""},
			{161, true, "http", "none", ""},
			{161, true, "", "none", ""},
		} {
			p := opener(tc.port, tc.udp, routeApp(tc.port, tc.app))
			if p.Open != tc.open || p.Program+p.Scheme != tc.detail {
				t.Errorf("%d udp=%v %q opens with %+v", tc.port, tc.udp, tc.app, p)
			}
		}
	})
}

func TestSFTPArgs(t *testing.T) {
	ui(t, func() {
		setDevices([]meshcentral.Device{{Id: "n", MeshID: "m", Name: "Lab", Pwr: 1}})
		ar := &activeRoute{route: &meshcentral.Route{NodeID: "n", Target: "fd00::5", BindAddress: "::1", LocalPort: 40000, RemotePort: 22}, app: "scp", user: "pi"}
		if got := ar.copyText(); got != "sftp -P 40000 -o User=pi -o HostKeyAlias=lab-fd00--5 '[::1]'" {
			t.Errorf("copy %q", got)
		}
		if got := sftpURL(ar).String(); got != "sftp://pi@[::1]:40000/" {
			t.Errorf("link %q", got)
		}
	})
}

// linkServer plays a server with two extralinks and three devices, one of
// them without an agent behind another's relay.
func linkServer(t *testing.T) (host string) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		send := func(s string) { ws.WriteMessage(websocket.TextMessage, []byte(s)) }
		send(`{"action":"serverinfo","serverinfo":{"name":"mesh.example.com","port":443,"devicemeshrouterlinks":{"extralinks":[
			{"name":"Web admin","protocol":"https","port":8444,"filter":["tag:web"]},
			{"name":"Router","protocol":"winbox","port":8291,"ip":"192.0.2.1","localport":0,"filter":["mesh//m"]}]}}}`)
		send(`{"action":"authcookie","cookie":"c2","rcookie":"r"}`)
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			switch {
			case strings.Contains(string(msg), `"meshes"`):
				send(`{"action":"meshes","meshes":[{"_id":"mesh//m","name":"Lab","mtype":2},{"_id":"mesh//l","name":"Local","mtype":3,"relayid":"node//a"}]}`)
			case strings.Contains(string(msg), `"nodes"`):
				send(`{"action":"nodes","nodes":{"mesh//m":[
					{"_id":"node//a","name":"web-a","pwr":1,"conn":1,"agent":{"id":6,"caps":4},"tags":["web"],"sshport":2222},
					{"_id":"node//b","name":"db-b","pwr":1,"conn":1,"agent":{"id":6,"caps":31}}],
					"mesh//l":[{"_id":"node//sw","name":"switch","host":"192.0.2.5","mtype":3}]}}`)
			}
		}
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "https://")
}

// A device's link from the web UI connects with the server's profile, a
// password one too, and opens a route once the devices are there. More links
// open in the same session.
func TestDeviceLinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("runs a stand-in terminal")
	}
	keyring.MockInit()
	host := linkServer(t)
	viper.Set("profiles", []map[string]any{{"name": "other", "server": "other.example.com"}, {"name": "pw", "server": host, "username": "u", "password": "p"}})
	t.Cleanup(viper.Reset)
	// The clients: a terminal, and the user's program for WinBox links.
	dir := t.TempDir()
	for _, name := range []string{"ptyxis", "winbox", "ssh", "sftp"} {
		os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho \"$@\" >> \"$0.args\"\n"), 0o755)
	}
	os.WriteFile(filepath.Join(dir, "xdg-mime"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", dir)
	ran := func(name, want string) {
		t.Helper()
		var got []byte
		for range 100 {
			if got, _ = os.ReadFile(filepath.Join(dir, name+".args")); strings.Contains(string(got), want) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Errorf("%s ran with %q, want %q", name, got, want)
	}
	dialog := func(title string) *qt.QWidget {
		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.WindowTitle() == title && w.IsVisible() {
				return w
			}
		}
		return nil
	}
	// asked answers the question before a link's route is started.
	asked := func(want string, yes bool) {
		t.Helper()
		w := dialog("Router link")
		if w == nil {
			t.Errorf("a new link started without asking: %s", want)
			return
		}
		b := qt.UnsafeNewQMessageBox(w.UnsafePointer())
		if !strings.HasPrefix(b.Text(), want) {
			t.Errorf("asked %q, want %q", b.Text(), want)
		}
		n := len(routes)
		if yes {
			b.Button(qt.QMessageBox__Yes).Click()
		} else {
			b.Button(qt.QMessageBox__No).Click()
		}
		if started := len(routes) > n; started != yes {
			t.Errorf("%s started %v, answered %v", want, started, yes)
		}
	}
	link := func(server, query string) {
		handleRouterLink("mcrouter://" + server + "/control.ashx?c=x&t=h&l=en" + query)
	}

	ui(t, func() {
		for _, w := range qt.QApplication_TopLevelWidgets() {
			if w.WindowTitle() == "Error" || w.WindowTitle() == "No client for this link" { // left by earlier tests
				w.Close()
			}
		}
		refreshProfiles()
		insecureChk.SetChecked(true)
		saveCustomPresets(nil)
		setProfilePref("pw", "routePresets", `[{"Name":"WinBox","Port":1,"Open":"program","Program":"winbox","Args":"%L:%P"}]`)
		link(host, "&nodeid=node//a&protocol=1&remoteport=2222&name=Lab&appid=4&autoexit=1")
	})
	defer mainthread.Wait(disconnect)
	deadline := time.Now().Add(10 * time.Second)
	for done := false; !done; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the link did not connect")
		}
		mainthread.Wait(func() { done = connected && !session.loading })
	}
	mainthread.Wait(func() {
		if session.profile != "pw" {
			t.Errorf("connected with %q", session.profile)
		}
		// The first SSH login asks for the user.
		w := dialog("SSH to web-a")
		if w == nil {
			t.Error("the link asked for no SSH user")
			return
		}
		for _, o := range w.Children() {
			if o.Inherits("QLineEdit") {
				qt.UnsafeNewQLineEdit(o.UnsafePointer()).SetText("pi")
			}
		}
		qt.UnsafeNewQDialog(w.UnsafePointer()).Accept()
		if len(routes) != 1 || routes[0].app != "ssh" || routes[0].user != "pi" || !routes[0].temp || profilePref("pw", "routes") != "" {
			t.Errorf("%d routes, saved %q", len(routes), profilePref("pw", "routes"))
		}
	})
	ran("ptyxis", "-l pi -o HostKeyAlias=web-a 127.0.0.1")

	mainthread.Wait(func() {
		// The link again, by the server's own name, reuses the route and user.
		link("mesh.example.com", "&nodeid=node//a&protocol=1&remoteport=2222&appid=4")
		if len(routes) != 1 || dialog("SSH to web-a") != nil {
			t.Errorf("the same link again: %d routes", len(routes))
		}
		if p, _ := config.GetProfile("pw"); !onServer(p, "mesh.example.com") {
			t.Error("the server's name isn't remembered for the next connect")
		}
		// Asked for in the app, the route stays for the next connect.
		startChoice(devices[deviceIdx["node//a"]], sshPreset.on(devices[deviceIdx["node//a"]]))
		if len(routes) != 1 || routes[0].temp || !strings.Contains(profilePref("pw", "routes"), `"App":"ssh"`) {
			t.Errorf("%d routes, saved %q", len(routes), profilePref("pw", "routes"))
		}
		// SCP to the same port is a route of its own, with sftp.
		link(host, "&nodeid=node//a&protocol=1&remoteport=2222&appid=5")
		asked("Open SFTP to web-a?", true)
		if len(routes) != 2 || routes[1].user != "pi" {
			t.Errorf("SCP: %d routes", len(routes))
		}
		// The server's own app name is the user's preset. The host behind
		// the relay is the device without an agent.
		link(host, "&nodeid=node//a&protocol=1&remoteport=8291&remoteip=192.0.2.1&appid=winbox")
		if dialog("Router link") != nil {
			t.Error("asked about the server's own link")
		}
		link(host, "&nodeid=node//a&protocol=1&remoteport=9100&remoteip=192.0.2.5&appid=custom")
		asked("Open Port 9100 to switch?", true)
		if len(routes) != 4 || routes[2].route.Target != "192.0.2.1" || routes[3].route.NodeID != "node//sw" || routes[3].route.Target != "" {
			t.Errorf("custom links: %d routes", len(routes))
		}
		// Nothing opens the last one, the app says where it listens.
		if w := dialog("No client for this link"); w == nil {
			t.Error("no word on a link without a client")
		} else {
			if s := qt.UnsafeNewQMessageBox(w.UnsafePointer()).Text(); !strings.Contains(s, "to "+localAddr(routes[3].route)) || !strings.Contains(s, "for port 9100") {
				t.Errorf("custom link: %q", s)
			}
			w.Close()
		}
		if got := routeRows[2].text.title; got != "web-a · Router" {
			t.Errorf("the server's link shows as %q", got)
		}
	})
	ran("ptyxis", "-- sftp -P ")
	ran("winbox", "127.0.0.1:")

	mainthread.Wait(func() {
		n := tabs.Count()
		link(host, "&nodeid=node//b&appid=7&protocol=1&remoteport=0")
		if tabs.Count() != n+1 || len(filesTabs) != 1 {
			t.Errorf("files link: %d tabs, was %d", tabs.Count(), n)
		}
		// Another host or local port is another question.
		link(host, "&nodeid=node//a&protocol=1&remoteport=8291&remoteip=198.51.100.7&appid=winbox")
		asked("Open WinBox to 198.51.100.7 through web-a?", false)
		link(host, "&nodeid=node//a&protocol=1&remoteport=8291&remoteip=192.0.2.1&localport=18291&appid=winbox")
		asked("Open Router to 192.0.2.1 through web-a?", false)
		link(host, "&nodeid=node//gone&protocol=1&remoteport=80&appid=1")
		if w := dialog("Device not found"); w == nil {
			t.Error("no word on an unknown device")
		} else {
			w.Close()
		}
		link("elsewhere.example.com", "&nodeid=node//a&protocol=1&remoteport=80&appid=1")
		if w := dialog("Router link"); w == nil || !connected {
			t.Error("another server's link didn't ask")
		} else {
			w.Close()
		}
		if e := dialog("Error"); e != nil {
			t.Errorf("error: %s", qt.UnsafeNewQMessageBox(e.UnsafePointer()).Text())
		}

		// What's offered: the server's links by tag and group, the built-in
		// presets on the device's ports.
		names := func(id string) (s []string) {
			for _, l := range deviceLinks(devices[deviceIdx[id]]) {
				s = append(s, l.name+" "+strings.TrimSuffix(l.detail, ", starts and opens it"))
			}
			return s
		}
		if got := names("node//a"); !slices.Equal(got[:4], []string{"Web admin port 8444", "Router 192.0.2.1:8291", "SSH port 2222", "SFTP port 2222"}) {
			t.Errorf("web-a offers %q", got)
		}
		if got := names("node//b"); got[0] != "Router 192.0.2.1:8291" || got[1] != "SSH port 22" {
			t.Errorf("db-b offers %q", got)
		}
		if got := names("node//sw"); got[0] != "SSH port 22" {
			t.Errorf("the device without an agent offers %q", got)
		}
		m := qt.NewQMenu2()
		defer m.Delete()
		deviceMenu(m, devices[deviceIdx["node//a"]], nil)
		if !slices.ContainsFunc(m.Actions(), func(a *qt.QAction) bool { return a.Text() == "Open" }) {
			t.Error("no Open menu")
		}
	})
}

// A server can call itself anything, a profile with the link's address goes
// first.
func TestLinkProfiles(t *testing.T) {
	keyring.MockInit()
	viper.Set("profiles", []map[string]any{{"name": "A", "server": "a.example.com"}, {"name": "B", "server": "b.example.com"}, {"name": "sso", "server": "b.example.com", "sso": true}})
	t.Cleanup(viper.Reset)
	ui(t, func() {
		setProfilePref("A", "serverAddress", "a.example.com b.example.com")
		defer setProfilePref("A", "serverAddress", "")
		names := func(node string) (s string) {
			for _, p := range linkProfiles(meshcentral.RouterLink{Server: "b.example.com", NodeID: node}) {
				s += p.Name + " "
			}
			return s
		}
		if got := names("node//x"); got != "B sso " {
			t.Errorf("a device's link: %q", got)
		}
		if got := names(""); got != "sso " {
			t.Errorf("a sign-on: %q", got)
		}
		viper.Set("profiles", []map[string]any{{"name": "A", "server": "a.example.com"}})
		if got := names("node//x"); got != "A " {
			t.Errorf("a server's other name: %q", got)
		}
	})
}

// The SSH config block names the port its field shows: without -p, mcc ssh
// goes by the one set on the device.
func TestSSHConfigPort(t *testing.T) {
	ui(t, func() {
		old := session.profile
		defer func() { session.profile = old }()
		session.profile = "p"
		for _, tc := range []struct {
			set         int
			typed, want string
		}{{0, "22", ""}, {0, "2200", "-p 2200"}, {2222, "2222", "-p 2222"}, {2222, "22", "-p 22"}} {
			setDevices([]meshcentral.Device{{Id: "node//n", MeshID: "m", Name: "Lab", Pwr: 1, Ports: meshcentral.Ports{SSH: tc.set}}})
			selectDevice("node//n")
			showSSHConfig()
			found := false
			for _, w := range qt.QApplication_TopLevelWidgets() {
				if !strings.HasPrefix(w.WindowTitle(), "SSH config for") || !w.IsVisible() {
					continue
				}
				found = true
				var edits []*qt.QLineEdit
				var preview *qt.QPlainTextEdit
				for _, o := range w.Children() {
					if o.Inherits("QLineEdit") {
						edits = append(edits, qt.UnsafeNewQLineEdit(o.UnsafePointer()))
					} else if o.Inherits("QPlainTextEdit") {
						preview = qt.UnsafeNewQPlainTextEdit(o.UnsafePointer())
					}
				}
				if got := edits[2].Text(); tc.set != 0 && got != "2222" || tc.set == 0 && got != "22" {
					t.Errorf("port %d on the device, the field starts with %s", tc.set, got)
				}
				edits[2].SetText(tc.typed)
				_, port, _ := strings.Cut(preview.ToPlainText(), "-P p")
				if port, _, _ = strings.Cut(port, " --proxy"); strings.TrimSpace(strings.TrimSuffix(port, " -k")) != tc.want {
					t.Errorf("port %d on the device, %s typed: %q", tc.set, tc.typed, preview.ToPlainText())
				}
				w.Close()
			}
			if !found {
				t.Error("no SSH config dialog")
			}
		}
	})
}
