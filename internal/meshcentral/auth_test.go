package meshcentral

import (
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/spf13/viper"
	"github.com/zalando/go-keyring"
)

func TestLoginTimeout(t *testing.T) {
	settings = Settings{Insecure: true, Token: "cookie=test"}
	defer func() { settings = Settings{} }()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		// Bound the test even if the client forgets its authentication deadline.
		ws.SetReadDeadline(time.Now().Add(controlAuthTimeout + 5*time.Second))
		ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"serverinfo"}`))
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	err := StartSocketAs(config.Profile{Name: "test", Server: strings.TrimPrefix(server.URL, "https://")})
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("login returned %v, want an authentication timeout", err)
	}
	if settings.WebSocket != nil {
		t.Error("timed-out login left the control socket open")
	}
}

func TestLoginClearsReadDeadline(t *testing.T) {
	settings = Settings{WebChannel: make(chan struct{}), AuthErrChannel: make(chan error, 1)}
	lostHook := OnConnectionLost
	defer func() {
		if settings.RenewCookieTimer != nil {
			settings.RenewCookieTimer.Stop()
		}
		settings = Settings{}
		OnConnectionLost = lostHook
	}()
	closeServer := make(chan struct{})
	defer close(closeServer)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"authcookie","cookie":"a","rcookie":"r"}`))
		// Keep the authenticated socket idle beyond its original login deadline.
		select {
		case <-time.After(2 * time.Second):
			ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		case <-closeServer:
		}
	}))
	defer server.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(time.Second))
	var lost error
	OnConnectionLost = func(err error) { lost = err }
	onServerWebSocket(ws, func() (*websocket.Conn, error) {
		t.Error("authenticated socket reached its login deadline")
		settings.closing.Store(true)
		return nil, errors.New("test stopped reconnecting")
	})
	if !settings.initialAuthDone || len(settings.AuthErrChannel) != 0 {
		t.Fatal("login did not complete")
	}
	if !websocket.IsCloseError(errors.Unwrap(lost), websocket.CloseNormalClosure) {
		t.Fatalf("connection ended with %v, want the server's normal close", lost)
	}
}

func TestControlSocketCloseNotification(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		code                   int // zero closes TCP without a WebSocket close frame
		authenticated, stopped bool
	}{
		{"normal close", websocket.CloseNormalClosure, true, false},
		{"server going away", websocket.CloseGoingAway, true, false},
		{"close without status", websocket.CloseNoStatusReceived, true, false},
		{"close during login", websocket.CloseNormalClosure, false, false},
		{"drop during login", 0, false, false},
		{"drop after login", 0, true, false},
		{"client shutdown", websocket.CloseNormalClosure, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				if tc.code != 0 {
					ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(tc.code, ""))
				}
			}))
			defer server.Close()
			ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer ws.Close()

			lostHook, authErrors := OnConnectionLost, settings.AuthErrChannel
			authenticated, closing := settings.initialAuthDone, settings.closing.Load()
			defer func() {
				OnConnectionLost, settings.AuthErrChannel = lostHook, authErrors
				settings.initialAuthDone = authenticated
				settings.closing.Store(closing)
			}()
			var lost []error
			OnConnectionLost = func(err error) { lost = append(lost, err) }
			settings.AuthErrChannel = make(chan error, 1)
			settings.initialAuthDone = tc.authenticated
			settings.closing.Store(tc.stopped)
			retries := 0
			onServerWebSocket(ws, func() (*websocket.Conn, error) {
				retries++
				// Stop after the first retry so this test doesn't wait through backoff.
				settings.closing.Store(true)
				return nil, errors.New("test stopped reconnecting")
			})
			wantLost, wantAuth, wantRetries := 0, 0, 0
			if !tc.stopped {
				if tc.authenticated {
					if tc.code == 0 {
						wantRetries = 1
					} else {
						wantLost = 1
					}
				} else {
					wantAuth = 1
				}
			}
			if len(lost) != wantLost || len(settings.AuthErrChannel) != wantAuth {
				t.Errorf("close notifications: lost=%d login=%d, want %d/%d", len(lost), len(settings.AuthErrChannel), wantLost, wantAuth)
			}
			if retries != wantRetries {
				t.Errorf("reconnect attempts: %d, want %d", retries, wantRetries)
			}
		})
	}
}

func TestCloseError(t *testing.T) {
	for _, tc := range []struct{ cause, msg, code, text string }{
		{"noauth", "noauth-2d", "badcredentials", "invalid username/password"},
		{"noauth", "tokenrequired", "tokenrequired", "token"},
		{"noauth", "badtlscert", "badtlscert", "TLS certificate"},
		{"noauth", "nokey", "nokey", "loginKey"},
		{"notools", "notools", "notools", "No Tools"},
		{"banned", "banned-1", "banned", "too many failed logins"},
		{"banned", "banned-2fa", "banned", "too many failed logins"},
		{"emailvalidation", "emailvalidationrequired", "emailvalidation", "email address isn't verified"},
		{"expired", "expired-1", "expired", "expired"},
		{"invalidorigin", "invalidorigin", "invalidorigin", "(invalidorigin: invalidorigin)"},
	} {
		ae := closeError(map[string]interface{}{"action": "close", "cause": tc.cause, "msg": tc.msg})
		if ae.code != tc.code || !strings.Contains(ae.message, tc.text) {
			t.Errorf("%s/%s: %s %q, want %s containing %q", tc.cause, tc.msg, ae.code, ae.message, tc.code, tc.text)
		}
	}
}

func TestLoginRefusedNoTools(t *testing.T) {
	settings = Settings{Insecure: true}
	lostHook := OnConnectionLost
	defer func() { settings, OnConnectionLost = Settings{}, lostHook }()
	refuse := false
	var mu sync.Mutex
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		mu.Lock()
		defer mu.Unlock()
		if refuse {
			ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"close","cause":"notools","msg":"notools"}`))
			return
		}
		ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"authcookie","cookie":"a","rcookie":"r"}`))
		refuse = true // the right was set while connected, the reconnect is refused
	}))
	defer server.Close()
	p := config.Profile{Name: "test", Server: strings.TrimPrefix(server.URL, "https://"), Username: "u", Password: "p"}

	lost := make(chan error, 1)
	OnConnectionLost = func(err error) { lost <- err }
	if err := StartSocketAs(p); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-lost:
		if !strings.Contains(err.Error(), "No Tools") {
			t.Errorf("reconnect refused with %v, want the No Tools reason", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("refused reconnect not reported")
	}
	StopSocket()

	if err := StartSocketAs(p); err == nil || !strings.Contains(err.Error(), "No Tools") {
		t.Errorf("login refused with %v, want the No Tools reason", err)
	}
}

func TestSSOLogin(t *testing.T) {
	keyring.MockInit()
	settings = Settings{Insecure: true}
	prompt := SSOPrompt
	defer func() { settings, SSOPrompt = Settings{}, prompt }()

	// Accepts the Router link's cookie, or the token it mints, until revoked.
	var mu sync.Mutex
	tokenValid := true
	var logins []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		if r.URL.Query().Get("key") != "abc123" {
			ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"close","cause":"noauth","msg":"nokey"}`))
			return
		}
		mu.Lock()
		login := r.URL.Query().Get("auth")
		if login == "" {
			login = r.Header.Get("x-meshauth")
		}
		logins = append(logins, login)
		ok := login == "c$1@=" || (tokenValid && login == base64.StdEncoding.EncodeToString([]byte("~t:u"))+","+base64.StdEncoding.EncodeToString([]byte("tp")))
		mu.Unlock()
		if !ok {
			ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"close","cause":"noauth","msg":"noauth-2b"}`))
			return
		}
		ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"authcookie","cookie":"renewed","rcookie":"r"}`))
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if strings.Contains(string(msg), `"createLoginToken"`) && strings.Contains(string(msg), `"expire":43200`) {
				ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"createLoginToken","tokenUser":"~t:u","tokenPass":"tp"}`))
			}
		}
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "https://")
	prompts := 0
	SSOPrompt = func(s string, web *url.URL) (string, bool) {
		prompts++
		if want := map[int]string{1: "/", 2: "/?key=abc123"}[prompts]; web.String() != "https://"+s+want {
			t.Errorf("sign-in page %d is %s, want %s", prompts, web, want)
		}
		return "mcrouter://" + strings.ToUpper(s) + "/control.ashx?c=c%241%40%3D&t=hash&l=en&key=abc123", true
	}
	viper.Reset()
	defer viper.Reset()
	viper.Set("profiles", []config.Profile{{Name: "sso", Server: host, SSO: true}})
	var p config.Profile
	login := func() {
		t.Helper()
		p, _ = config.GetProfile("sso") // with the login key the link brought
		if err := StartSocketAs(p); err != nil {
			t.Fatal(err)
		}
		StopSocket()
	}

	login()
	if u, pw, _ := p.GetLoginToken(); u != "~t:u" || pw != "tp" || prompts != 1 {
		t.Fatalf("first login stored token %q/%q after %d prompts", u, pw, prompts)
	}
	if settings.AuthCookie != "" || settings.Username != "~t:u" {
		t.Errorf("reconnects would use cookie %q, user %q, want the token", settings.AuthCookie, settings.Username)
	}
	login()
	if prompts != 1 {
		t.Error("login with a stored token asked for the browser")
	}

	mu.Lock()
	tokenValid = false
	mu.Unlock()
	login()
	if prompts != 2 {
		t.Error("revoked token didn't ask for the browser again")
	}
	if len(logins) != 4 {
		t.Errorf("logins %q, want link, token, revoked token, link", logins)
	}

	// A link with a wrong key fails its login and leaves the stored key alone.
	SSOPrompt = func(s string, _ *url.URL) (string, bool) {
		return "mcrouter://" + s + "/control.ashx?c=c%241%40%3D&key=wrong", true
	}
	p.DeleteLoginToken()
	if err := StartSocketAs(p); err == nil || !strings.Contains(err.Error(), "loginKey") {
		t.Errorf("link with a wrong login key: %v", err)
	}
	if got, _ := config.GetProfile("sso"); got.LoginKey != "abc123" {
		t.Errorf("a refused link changed the stored login key to %q", got.LoginKey)
	}

	SSOPrompt = func(string, *url.URL) (string, bool) { return "mcrouter://other.example.com/control.ashx?c=x", true }
	p.DeleteLoginToken()
	if err := StartSocketAs(p); err == nil || !strings.Contains(err.Error(), "other.example.com") {
		t.Errorf("link for another server: %v", err)
	}
}

func TestParseRouterLink(t *testing.T) {
	for _, tc := range []struct{ link, server, cookie, key string }{
		{"mcrouter://mesh.example.com/control.ashx?c=abc$@=&t=h&l=en", "mesh.example.com", "abc$@=", ""},
		{"mcrouter://mesh.example.com/control.ashx?c=x&t=h&l=en&key=abc123", "mesh.example.com", "x", "abc123"},
		{" mcrouter://mesh.example.com:8443/tenant/control.ashx?c=x&t=h\n", "mesh.example.com:8443/tenant", "x", ""},
		{"https://mesh.example.com/control.ashx?c=x", "", "", ""},
		{"mcrouter://mesh.example.com/control.ashx?t=h", "", "", ""},
	} {
		server, cookie, key, err := ParseRouterLink(tc.link)
		if server != tc.server || cookie != tc.cookie || key != tc.key || (err != nil) != (tc.server == "") {
			t.Errorf("ParseRouterLink(%q) = %q, %q, %q, %v", tc.link, server, cookie, key, err)
		}
	}
	if u := webURL("mesh.example.com:8443/tenant", "abc123").String(); u != "https://mesh.example.com:8443/tenant/?key=abc123" {
		t.Errorf("webURL = %s", u)
	}
	if !SameServer("Mesh.example.com:443/", "mesh.example.com") || SameServer("mesh.example.com/a", "mesh.example.com") {
		t.Error("SameServer")
	}
}
