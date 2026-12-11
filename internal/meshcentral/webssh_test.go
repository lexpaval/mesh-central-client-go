package meshcentral

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// fakeWebSSH is the server's Web-SSH relay: it asks for a login unless it
// keeps one, takes password "right", and echoes the terminal back.
type fakeWebSSH struct {
	mu   sync.Mutex
	kept map[string]any
	got  []map[string]any // the login messages
}

func (f *fakeWebSSH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/sshterminalrelay.ashx") || r.URL.Query().Get("nodeid") != "node//1" {
		http.NotFound(w, r)
		return
	}
	ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	f.mu.Lock()
	kept := f.kept
	f.mu.Unlock()
	ask := `{"action":"sshauth"}`
	if kept != nil {
		ask = `{"action":"sshautoauth"}`
	}
	ws.WriteMessage(websocket.TextMessage, []byte(ask))
	for {
		_, b, err := ws.ReadMessage()
		if err != nil {
			return
		}
		if b[0] == '~' {
			ws.WriteMessage(websocket.TextMessage, append([]byte("~echo:"), b[1:]...))
			continue
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		f.mu.Lock()
		f.got = append(f.got, m)
		login := m
		if m["action"] == "sshautoauth" {
			login = f.kept
		}
		if login["password"] != "right" {
			f.mu.Unlock()
			ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"autherror"}`))
			return
		}
		if m["keep"] != nil {
			f.kept = m
		}
		f.mu.Unlock()
		ws.WriteMessage(websocket.TextMessage, []byte("c"))
	}
}

// syncBuffer is a bytes.Buffer the session writes from its reader.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func startFakeWebSSH(t *testing.T, f *fakeWebSSH) {
	server := httptest.NewTLSServer(f)
	t.Cleanup(server.Close)
	serverURL, insecure := settings.ServerURL, settings.Insecure
	settings.ServerURL = "wss" + strings.TrimPrefix(server.URL, "https") + "/meshrelay.ashx"
	settings.Insecure = true
	t.Cleanup(func() { settings.ServerURL, settings.Insecure = serverURL, insecure })
}

// runWebSSH types keys once the session echoes, then ends it.
func runWebSSH(t *testing.T, s WebSSH, keys string) (string, error) {
	t.Helper()
	in, typing := io.Pipe()
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- s.Run(in, out, func() (int, int) { return 100, 30 }, nil) }()
	go func() {
		typing.Write([]byte(keys)) // blocks until the session reads input, once connected
		for !strings.Contains(out.String(), "echo:") {
			time.Sleep(10 * time.Millisecond)
		}
		typing.Close()
	}()
	select {
	case err := <-done:
		return out.String(), err
	case <-time.After(10 * time.Second):
		t.Fatal("session did not end")
	}
	return "", nil
}

func TestWebSSHLoginRetryAndSave(t *testing.T) {
	f := &fakeWebSSH{}
	startFakeWebSSH(t, f)
	var prompts []SSHPrompt
	s := WebSSH{NodeID: "node//1", Login: func(p SSHPrompt) (SSHLogin, bool) {
		prompts = append(prompts, p)
		if len(prompts) == 1 {
			return SSHLogin{User: "root", Password: "wrong"}, true
		}
		return SSHLogin{User: "root", Password: "right", Save: true}, true
	}}
	out, err := runWebSSH(t, s, "hé")
	if err != nil {
		t.Fatal(err)
	}
	if want := []SSHPrompt{{}, {Failed: true}}; len(prompts) != 2 || prompts[0] != want[0] || prompts[1] != want[1] {
		t.Errorf("prompts %+v, want %+v", prompts, want)
	}
	if !strings.Contains(out, "[SSH login refused]") || !strings.Contains(out, "echo:hé") {
		t.Errorf("output %q", out)
	}
	if k := f.kept; k == nil || k["username"] != "root" || k["keep"] != float64(2) || k["cols"] != float64(100) || k["rows"] != float64(30) {
		t.Errorf("kept login %v", k)
	}

	// The kept login is used without asking, unless AskLogin.
	f.got = nil
	s.Login = func(SSHPrompt) (SSHLogin, bool) { t.Error("asked for a kept login"); return SSHLogin{}, false }
	if _, err := runWebSSH(t, s, "x"); err != nil {
		t.Fatal(err)
	}
	if len(f.got) != 1 || f.got[0]["action"] != "sshautoauth" {
		t.Errorf("sent %v, want sshautoauth", f.got)
	}
	f.got = nil
	s.AskLogin = true
	s.Login = func(SSHPrompt) (SSHLogin, bool) { return SSHLogin{User: "admin", Password: "right"}, true }
	if _, err := runWebSSH(t, s, "x"); err != nil {
		t.Fatal(err)
	}
	if len(f.got) != 1 || f.got[0]["action"] != "sshauth" || f.got[0]["username"] != "admin" || f.got[0]["keep"] != nil {
		t.Errorf("sent %v, want an unsaved sshauth as admin", f.got)
	}
}

func TestWebSSHCanceledAndUnavailable(t *testing.T) {
	startFakeWebSSH(t, &fakeWebSSH{})
	s := WebSSH{NodeID: "node//1", Login: func(SSHPrompt) (SSHLogin, bool) { return SSHLogin{}, false }}
	if err := s.Run(strings.NewReader(""), io.Discard, func() (int, int) { return 80, 24 }, nil); err != ErrSSHCanceled {
		t.Errorf("canceled login: %v", err)
	}
	s.NodeID = "node//other" // the fake's 404, as a server without SSH
	if err := s.Run(strings.NewReader(""), io.Discard, func() (int, int) { return 80, 24 }, nil); err == nil || !strings.Contains(err.Error(), `"ssh": true`) {
		t.Errorf("server without SSH: %v", err)
	}
}

func TestSSHText(t *testing.T) {
	for _, c := range []struct {
		in, text, rest string
	}{
		{"abc", "abc", ""},
		{"a\xc3", "a", "\xc3"},       // é cut after its first byte
		{"\xe2\x82", "", "\xe2\x82"}, // € cut
		{"\xc3\xa9", "é", ""},        // whole
		{"a\xff", "a�", ""},          // invalid
		{"\x1b[A\xe2\x82\xac", "\x1b[A€", ""},
	} {
		text, rest := sshText([]byte(c.in))
		if text != c.text || string(rest) != c.rest {
			t.Errorf("sshText(%q) = %q, %q, want %q, %q", c.in, text, rest, c.text, c.rest)
		}
	}
}

func TestParseLocalNode(t *testing.T) {
	settings.groupTypes = map[string]int{"mesh//l": GroupLocal}
	defer func() { settings.groupTypes = nil }()
	d, _ := parseNode("mesh//l", map[string]any{"_id": "node//1", "name": "Switch", "host": "192.0.2.5", "ssh": 1.0})
	if !d.Local || d.Pwr == 0 || d.IP != "192.0.2.5" || !d.SSHSaved {
		t.Errorf("local device %+v", d)
	}
	d, _ = parseNode("mesh//a", map[string]any{"_id": "node//2", "name": "PC"})
	if d.Local || d.Pwr != 0 || d.SSHSaved {
		t.Errorf("agent device %+v", d)
	}
}
