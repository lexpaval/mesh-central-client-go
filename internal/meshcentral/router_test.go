package meshcentral

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestIPv6RouteForwarding(t *testing.T) {
	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("tcpaddr") != "::1" || r.URL.Query().Get("tcpport") != "22" {
			t.Errorf("incorrect relay target: %s", r.URL.RawQuery)
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(5 * time.Second))
		ws.WriteMessage(websocket.TextMessage, []byte("c"))
		for {
			kind, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage {
				if err := ws.WriteMessage(kind, data); err != nil {
					return
				}
			}
		}
	}))
	server.Listener.Close()
	server.Listener = listener
	server.StartTLS()
	defer server.Close()

	serverURL, insecure := settings.ServerURL, settings.Insecure
	settings.ServerURL = "wss" + strings.TrimPrefix(server.URL, "https") + "/meshrelay.ashx"
	settings.Insecure = true
	defer func() { settings.ServerURL, settings.Insecure = serverURL, insecure }()
	route := &Route{BindAddress: "::1", Target: "::1", RemotePort: 22, Out: io.Discard}
	if err := route.Start(); err != nil {
		t.Fatal(err)
	}
	defer route.Close()
	client, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", strconv.Itoa(route.LocalPort)), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	payload := []byte("IPv6 tunnel round trip")
	if _, err := client.Write(payload); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("received %q, want %q", got, payload)
	}
	client.Close()
	deadline := time.Now().Add(5 * time.Second)
	for route.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if route.Active() != 0 {
		t.Fatal("route did not release the closed connection")
	}
}

// relay plays the relay's side of a tunnel: the join message, one chunk of
// device data, then a normal close.
func relay(t *testing.T, join string) *websocket.Conn {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte(join))
		c.WriteMessage(websocket.BinaryMessage, []byte("data"))
		c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		c.ReadMessage() // until the client closes
	}))
	t.Cleanup(srv.Close)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestPumpReportsRecording(t *testing.T) {
	for join, want := range map[string]bool{"c": false, "cr": true} {
		src, srcW := io.Pipe()
		defer srcW.Close()
		var dst bytes.Buffer
		recorded := false
		if end := pumpBidirectional(relay(t, join), src, &dst, func() { recorded = true }); end.err != errRelayClosed {
			t.Fatalf("%q: %v", join, end)
		}
		if recorded != want || dst.String() != "data" {
			t.Errorf("%q: recorded=%v, got %q", join, recorded, dst.String())
		}
	}
}

// relayThen plays a relay that joins, sends one chunk, then ends the way
// finish does.
func relayThen(t *testing.T, finish func(*websocket.Conn)) *websocket.Conn {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte("c"))
		c.WriteMessage(websocket.BinaryMessage, []byte("data"))
		finish(c)
	}))
	t.Cleanup(srv.Close)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestPumpReportsHowTunnelEnded(t *testing.T) {
	waitClient := func(c *websocket.Conn) { // until the client hangs up
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}
	cases := []struct {
		name   string
		finish func(*websocket.Conn)
		local  bool // the local client closes instead
		want   string
		clean  bool
	}{
		{"relay closes", func(c *websocket.Conn) {
			c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			waitClient(c)
		}, false, "closed by the relay", true},
		{"server connection drops", func(c *websocket.Conn) { c.NetConn().Close() }, false, "without a close message", false},
		{"relay refuses", func(c *websocket.Conn) {
			c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "no"))
			waitClient(c)
		}, false, "close 1008", false},
		{"local client closes", waitClient, true, "closed by the local client", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, srcW := io.Pipe()
			defer srcW.Close()
			got := make(chan struct{})
			dst := writerFunc(func(p []byte) (int, error) {
				if tc.local {
					srcW.Write([]byte("request"))
					srcW.Close()
				}
				close(got)
				return len(p), nil
			})
			end := pumpBidirectional(relayThen(t, tc.finish), src, dst, nil)
			<-got
			if !strings.Contains(end.err.Error(), tc.want) || end.clean() != tc.clean {
				t.Fatalf("got %v, clean=%v; want %q, clean=%v", end, end.clean(), tc.want, tc.clean)
			}
			if end.recv != 4 || (tc.local && end.sent != 7) {
				t.Errorf("counted %d sent, %d received", end.sent, end.recv)
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestShellReportsRecording(t *testing.T) {
	for join, want := range map[string]bool{"c": false, "cr": true} {
		var out bytes.Buffer
		recorded := false
		size := func() (int, int) { return 80, 24 }
		if _, err := runShellSession(relay(t, join), 1, false, make(chan []byte), &out, size, nil, SessionEvents{Recorded: func() { recorded = true }}); err != nil {
			t.Fatalf("%q: %v", join, err)
		}
		if recorded != want || out.String() != "data" {
			t.Errorf("%q: recorded=%v, got %q", join, recorded, out.String())
		}
	}
}

// The options start the session at the terminal's size, asking the local
// user if asked to; resizes follow as termsize.
func TestShellResizeSendsTermsize(t *testing.T) {
	msgs := make(chan string, 16)
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte("c"))
		for {
			mt, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage && !strings.Contains(string(m), `"rtt"`) {
				msgs <- string(m)
			}
		}
	}))
	defer srv.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	cols, rows := 80, 24
	size := func() (int, int) { mu.Lock(); defer mu.Unlock(); return cols, rows }
	resize, input := make(chan struct{}, 1), make(chan []byte)
	go runShellSession(ws, 1, true, input, io.Discard, size, resize, SessionEvents{})
	next := func() string {
		select {
		case m := <-msgs:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("relay got nothing")
			return ""
		}
	}
	if m := next(); !strings.Contains(m, `"type":"options"`) || !strings.Contains(m, `"cols":80`) || !strings.Contains(m, `"consent":16`) {
		t.Fatalf("first message %s", m)
	}
	for next() != "1" { // the protocol, after it a termsize of the same size
	}
	next()

	mu.Lock()
	cols, rows = 200, 50
	mu.Unlock()
	resize <- struct{}{}
	if m := next(); m != `{"ctrlChannel":"102938","type":"termsize","cols":200,"rows":50}` {
		t.Fatalf("resize sent %s", m)
	}
	close(input)
}

// The agent's console messages reach the shell's Notice, its taking one
// back as "", as the local user allows access.
func TestShellReportsAgentMessages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte("c"))
		c.WriteMessage(websocket.TextMessage, []byte(`{"ctrlChannel":"102938","type":"console","msg":"Waiting for user to grant access...","msgid":1}`))
		c.WriteMessage(websocket.TextMessage, []byte(`{"ctrlChannel":"102938","type":"console","msg":null,"msgid":0}`))
		c.WriteMessage(websocket.BinaryMessage, []byte("data"))
		c.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		c.ReadMessage()
	}))
	t.Cleanup(srv.Close)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var notices []string
	size := func() (int, int) { return 80, 24 }
	if _, err := runShellSession(ws, 1, false, make(chan []byte), &out, size, nil, SessionEvents{Notice: func(s string) { notices = append(notices, s) }}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Waiting for user to grant access...", ""}; !slices.Equal(notices, want) || out.String() != "data" {
		t.Errorf("notices %q, output %q", notices, out.String())
	}
}

func TestUDPRouteForwarding(t *testing.T) {
	var tunnels atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("udpport") != "53" || q.Get("udpaddr") != "192.0.2.1" || q.Has("tcpport") {
			t.Errorf("incorrect relay target: %s", r.URL.RawQuery)
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		tunnels.Add(1)
		ws.WriteMessage(websocket.TextMessage, []byte("c"))
		for {
			kind, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.BinaryMessage { // each datagram comes back as its own
				ws.WriteMessage(kind, append([]byte("re:"), data...))
			}
		}
	}))
	defer server.Close()

	serverURL, insecure, idle := settings.ServerURL, settings.Insecure, udpIdle
	settings.ServerURL = "wss" + strings.TrimPrefix(server.URL, "https") + "/meshrelay.ashx"
	settings.Insecure = true
	udpIdle = 200 * time.Millisecond
	defer func() { settings.ServerURL, settings.Insecure, udpIdle = serverURL, insecure, idle }()

	route := &Route{Target: "192.0.2.1", RemotePort: 53, UDP: true, Out: io.Discard}
	if err := route.Start(); err != nil {
		t.Fatal(err)
	}
	defer route.Close()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(route.LocalPort))
	for _, name := range []string{"a", "b"} {
		client, err := net.Dial("udp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		client.SetDeadline(time.Now().Add(5 * time.Second))
		for _, d := range []string{name + "1", name + "2"} {
			if _, err := client.Write([]byte(d)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 100)
			n, err := client.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(buf[:n]); got != "re:"+d {
				t.Fatalf("received %q, want %q", got, "re:"+d)
			}
		}
	}
	if n := tunnels.Load(); n != 2 {
		t.Errorf("%d tunnels for two clients, want 2", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for route.Active() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if route.Active() != 0 {
		t.Fatal("idle UDP tunnels were not closed")
	}
}

func TestUDPRouteRefusesIPv6Target(t *testing.T) {
	route := &Route{Target: "2001:db8::1", RemotePort: 53, UDP: true, Out: io.Discard}
	if err := route.Start(); err == nil {
		route.Close()
		t.Fatal("an IPv6 UDP target was accepted")
	}
}
