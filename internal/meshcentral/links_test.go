package meshcentral

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The links as the web UI builds them on a device's page.
func TestParseDeviceLink(t *testing.T) {
	const login = "mcrouter://mesh.example.com/control.ashx?c=x&t=h&l=en"
	base := RouterLink{Server: "mesh.example.com", Cookie: "x", NodeID: "node//ab$c@d"}
	with := func(f func(*RouterLink)) RouterLink { l := base; f(&l); return l }
	for query, want := range map[string]RouterLink{
		"&nodeid=node//ab$c@d&protocol=1&remoteport=3389&name=Lab%20%26%20Co&appid=3&autoexit=1": with(func(l *RouterLink) { l.App, l.RemotePort = AppRDP, 3389 }),
		"&nodeid=node//ab$c@d&protocol=1&remoteport=8443&localport=9000&remoteip=192.0.2.7&appid=2&autoexit=1": with(func(l *RouterLink) {
			l.App, l.RemotePort, l.LocalPort, l.Target = AppHTTPS, 8443, 9000, "192.0.2.7"
		}),
		"&nodeid=node//ab$c@d&protocol=1&remoteport=22&local=1&appid=5":     with(func(l *RouterLink) { l.App, l.RemotePort = AppSCP, 22 }),
		"&nodeid=node//ab$c@d&protocol=2&remoteport=161&appid=0":            with(func(l *RouterLink) { l.App, l.RemotePort, l.UDP = AppCustom, 161, true }),
		"&nodeid=node//ab$c@d&protocol=1&remoteport=8291&appid=WinBox":      with(func(l *RouterLink) { l.App, l.RemotePort = "winbox", 8291 }),
		"&nodeid=node//ab$c@d&protocol=1&remoteport=0&appid=6&autoexit=1":   with(func(l *RouterLink) { l.App = AppDesktop }),
		"&nodeid=node//ab$c@d&appid=7&autoexit=1":                           with(func(l *RouterLink) { l.App = AppFiles }),
		"&nodeid=node//ab$c@d&protocol=1&appid=3":                           {},
		"&nodeid=node//ab$c@d&protocol=1&remoteport=70000&appid=3":          {},
		"&nodeid=node//ab$c@d&protocol=1&remoteport=80&localport=x&appid=1": {},
	} {
		if l, err := ParseRouterLink(login + query); l != want || (err != nil) != (want == RouterLink{}) {
			t.Errorf("%s: %+v, %v", query, l, err)
		}
	}
}

// The server's extralinks show for the devices, groups and tags they filter.
func TestServerLinks(t *testing.T) {
	defer func() { settings.serverInfo, settings.serverLinks, settings.ServerURL = serverInfo{}, nil, "" }()
	settings.ServerURL = "wss://192.0.2.1:8443/tenant/meshrelay.ashx"
	var m map[string]any
	if err := json.Unmarshal([]byte(`{"serverinfo":{"name":"mesh.example.com","port":8443,"domainsuffix":"tenant","devicemeshrouterlinks":{"rdp":false,"extralinks":[
		{"name":"Web admin","protocol":"https","port":8444,"filter":["tag:web"]},
		{"name":"NAS","protocol":1,"port":80,"ip":"192.0.2.9","localport":8080,"filter":["mesh//lab"]},
		{"name":"One","protocol":"WinBox","port":8291,"filter":["node//1"]},
		{"name":"Screen","protocol":"mcrdesktop"},
		{"name":"Nobody","protocol":"http","port":80,"filter":[]},
		{"name":"Bad filter","protocol":"http","port":80,"filter":"tag:web"},
		{"name":"No port","protocol":"http"},
		{"name":"Bad port","protocol":"http","port":70000},
		{"protocol":"http","port":80}, 5
	]}}}`), &m); err != nil {
		t.Fatal(err)
	}
	handleServerInfoCommand(m)
	for want, d := range map[string]Device{
		"Web admin,Screen": {Id: "node//2", Tags: []string{"db", "web"}},
		"NAS,One,Screen":   {Id: "node//1", MeshID: "mesh//lab"},
		"Web admin":        {Id: "node//3", Tags: []string{"web"}, Local: true},
	} {
		var names []string
		for _, l := range ServerLinks(d) {
			names = append(names, l.Name)
		}
		if got := strings.Join(names, ","); got != want {
			t.Errorf("%+v gets %s, want %s", d, got, want)
		}
	}
	if l := ServerLinks(Device{Id: "node//1", MeshID: "mesh//lab"}); l[0].App != AppHTTP || l[0].Target != "192.0.2.9" || l[0].LocalPort != 8080 || l[0].RemotePort != 80 || l[1].App != "winbox" {
		t.Errorf("links %+v", l)
	}
	if got := ServerAddress(); got != "mesh.example.com:8443/tenant" {
		t.Errorf("server address %q", got)
	}
	settings.serverInfo = serverInfo{}
	if got := ServerAddress(); got != "" {
		t.Errorf("unknown server address %q", got)
	}
}

// A device without an agent is reached through the server, or through its
// group's relay device.
func TestAgentlessRoute(t *testing.T) {
	up := websocket.Upgrader{}
	asked := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked <- r.URL.Path + " " + q.Get("nodeid") + " " + q.Get("tcpaddr") + ":" + q.Get("tcpport")
		if r.URL.Path != "/localrelay.ashx" && r.URL.Path != "/meshrelay.ashx" {
			http.NotFound(w, r)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte("c"))
		_, b, _ := c.ReadMessage()
		c.WriteMessage(websocket.BinaryMessage, b)
		c.ReadMessage()
	}))
	defer srv.Close()
	oldURL, oldDevices := settings.ServerURL, settings.Devices
	defer func() {
		settings.ServerURL, settings.Devices, settings.groupRelays, settings.groupTypes = oldURL, oldDevices, nil, nil
	}()
	settings.ServerURL = "ws" + strings.TrimPrefix(srv.URL, "http") + "/meshrelay.ashx"
	handleMeshesCommand(map[string]any{"meshes": []any{
		map[string]any{"_id": "mesh//l", "mtype": 3.0},
		map[string]any{"_id": "mesh//r", "mtype": 3.0, "relayid": "node//relay"},
	}})
	settings.Devices = nil
	for mesh, id := range map[string]string{"mesh//l": "node//direct", "mesh//r": "node//behind"} {
		d, _ := parseNode(mesh, map[string]any{"_id": id, "host": "192.0.2.5", "rdpport": 3390.0})
		if d.Ports != (Ports{RDP: 3390}) {
			t.Errorf("ports %+v", d.Ports)
		}
		settings.Devices = append(settings.Devices, d)
	}
	for id, want := range map[string]string{
		"node//direct": "/localrelay.ashx node//direct :80",
		"node//behind": "/meshrelay.ashx node//relay 192.0.2.5:80",
		"node//agent":  "/meshrelay.ashx node//agent :80",
	} {
		r := &Route{NodeID: id, RemotePort: 80, Out: io.Discard}
		if err := r.Start(); err != nil {
			t.Fatal(err)
		}
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(r.LocalPort))
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Write([]byte("hi\n"))
		if s, err := bufio.NewReader(c).ReadString('\n'); s != "hi\n" {
			t.Errorf("%s: echoed %q, %v", id, s, err)
		}
		if got := <-asked; got != want {
			t.Errorf("%s asked for %s, want %s", id, got, want)
		}
		c.Close()
		r.Close()
	}
	if err := (&Route{NodeID: "node//behind", Target: "192.0.2.6", RemotePort: 80}).Start(); err == nil {
		t.Error("a device without an agent forwards to another host")
	}
	if err := (&Route{NodeID: "node//direct", RemotePort: 53, UDP: true}).Start(); err == nil {
		t.Error("the server forwards UDP")
	}

	// A WAN only server doesn't have the endpoint, there's no use in retrying.
	if _, err := dialWithRetry("ws"+strings.TrimPrefix(srv.URL, "http")+"/tenant/localrelay.ashx?x", io.Discard); err == nil || !strings.Contains(err.Error(), "WAN only") {
		t.Errorf("no local relay: %v", err)
	}
	if len(asked) != 1 {
		t.Errorf("%d attempts", len(asked))
	}
}
