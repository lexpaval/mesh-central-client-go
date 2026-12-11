package meshcentral

import (
	"cmp"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
	"golang.org/x/term"
)

// The server's own SSH client, its Web-SSH, reaches devices without an agent:
// it logs in with the login it keeps for the user, or one the client sends,
// and relays the terminal. It needs "ssh": true in the server's domain.

// SSHLogin is what the server logs in to a device with. Key is a private key,
// Password then its passphrase.
type SSHLogin struct {
	User, Password, Key string
	Save                bool // the server keeps it for this user's next sessions
}

// SSHPrompt says why a login is needed.
type SSHPrompt struct {
	Passphrase bool // the server keeps a user and key, only the key's passphrase is needed
	Failed     bool // the device refused the last login
}

// WebSSH is a terminal session by the server's SSH client.
type WebSSH struct {
	NodeID string
	// AskLogin ignores the login the server keeps, as for another user.
	AskLogin bool
	// Login is asked for a login where one is needed, false cancels.
	Login func(SSHPrompt) (SSHLogin, bool)
}

// ErrSSHCanceled is RunWebSSH's error when the login was canceled.
var ErrSSHCanceled = errors.New("SSH login canceled")

// errSSHAuth ends a session the device refused the login of.
var errSSHAuth = errors.New("SSH login refused")

// sshShellWait is how long after connecting input starts without output.
const sshShellWait = 500 * time.Millisecond

// sshKeepalive keeps proxies from closing an idle session.
const sshKeepalive = 30 * time.Second

// Run runs the session between in and out until in hits EOF or the device
// ends it. A refused login asks for another. size reports the terminal size,
// resize (may be nil) signals that it changed.
func (s WebSSH) Run(in io.Reader, out io.Writer, size func() (cols, rows int), resize <-chan struct{}) error {
	done := make(chan struct{})
	defer close(done)
	// One reader across logins, as in RunShell. It starts once connected, so
	// a login prompt on the same terminal gets its keystrokes.
	input := make(chan []byte)
	var reading sync.Once
	read := func() {
		reading.Do(func() {
			go func() {
				defer close(input)
				buf := make([]byte, 4096)
				for {
					n, err := in.Read(buf)
					if n > 0 {
						select {
						case input <- append([]byte(nil), buf[:n]...):
						case <-done:
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		})
	}

	failed := false
	for {
		conn, err := dialWebSSH(s.NodeID)
		if err != nil {
			return err
		}
		err = s.session(conn, failed, input, read, out, size, resize)
		if !errors.Is(err, errSSHAuth) {
			return err
		}
		fmt.Fprint(out, "\r\n[SSH login refused]\r\n")
		failed = true
	}
}

func dialWebSSH(nodeID string) (*websocket.Conn, error) {
	q := url.Values{"nodeid": {nodeID}, "auth": {settings.ACookie}}
	u := strings.Replace(settings.ServerURL, "meshrelay.ashx", "sshterminalrelay.ashx", 1) + "?" + q.Encode()
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		TLSClientConfig:  &tls.Config{InsecureSkipVerify: settings.Insecure},
	}
	conn, resp, err := dialer.Dial(u, http.Header{})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, errors.New(`the server doesn't offer SSH to devices without an agent ("ssh": true in its domain settings)`)
		}
		return nil, fmt.Errorf("unable to connect to server: %w", err)
	}
	return conn, nil
}

// sshMessage is a control message of the Web-SSH relay.
type sshMessage struct {
	Action      string `json:"action"`
	AskKeyPass  bool   `json:"askkeypass"`
	CtrlChannel any    `json:"ctrlChannel"`
	Type        string `json:"type"`
	Cause       string `json:"cause"`
}

// session runs one connection: the login, then the terminal. failed says the
// last login was refused, so the kept one isn't used. read starts input.
func (s WebSSH) session(conn *websocket.Conn, failed bool, input <-chan []byte, read func(), out io.Writer, size func() (int, int), resize <-chan struct{}) error {
	var wmu sync.Mutex
	write := func(v any) error {
		b, ok := v.([]byte)
		if !ok {
			b, _ = json.Marshal(v)
		}
		wmu.Lock()
		defer wmu.Unlock()
		return conn.WriteMessage(websocket.TextMessage, b)
	}
	sized := func(m map[string]any) map[string]any {
		cols, rows := size()
		if cols <= 0 || rows <= 0 {
			cols, rows = 80, 24 // not laid out yet, a resize follows
		}
		m["cols"], m["rows"], m["width"], m["height"] = cols, rows, 0, 0
		return m
	}
	login := func(p SSHPrompt) error {
		if s.Login == nil {
			return errors.New("the device needs an SSH login")
		}
		l, ok := s.Login(p)
		if !ok {
			return ErrSSHCanceled
		}
		if p.Passphrase {
			return write(sized(map[string]any{"action": "sshkeyauth", "keypass": l.Password}))
		}
		m := map[string]any{"action": "sshauth", "username": l.User}
		if l.Key != "" {
			// Empty for a key without one: the server keeps a missing
			// passphrase as unknown and would ask for it every time.
			m["key"], m["keypass"] = l.Key, l.Password
		} else {
			m["password"] = l.Password
		}
		if l.Save {
			m["keep"] = 2 // the passphrase too, with a key
		}
		return write(sized(m))
	}

	// The server says it's connected before it opens the shell, which drops
	// keystrokes until then: input starts with the shell's first output, or
	// a while after connecting for a shell that says nothing.
	started := make(chan struct{})
	var start sync.Once
	shellUp := func() { start.Do(func() { close(started) }) }
	quit := make(chan struct{})
	var sessErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		defer close(quit)
		asked, connected := false, false
		fail := func(err error) { sessErr = err }
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				switch {
				case sessErr != nil:
				case !asked:
					fail(errors.New("the server closed the SSH session (no access to the device, or its terminal is disabled for you)"))
				case !connected:
					fail(errors.New("the server closed the SSH session before it connected"))
				case !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) && !errors.Is(err, net.ErrClosed):
					fail(err)
				}
				return
			}
			switch {
			case len(msg) > 0 && msg[0] == '~':
				shellUp()
				out.Write(msg[1:])
			case string(msg) == "c":
				connected = true
				time.AfterFunc(sshShellWait, shellUp)
			case len(msg) > 0 && msg[0] == '{':
				var m sshMessage
				if json.Unmarshal(msg, &m) != nil {
					continue
				}
				if fmt.Sprint(m.CtrlChannel) == "102938" {
					if m.Type == "ping" {
						write([]byte(`{"ctrlChannel":"102938","type":"pong"}`))
					}
					continue
				}
				switch m.Action {
				case "sshauth":
					// Again in the same session: the login couldn't be used.
					err = login(SSHPrompt{Passphrase: m.AskKeyPass, Failed: failed || asked})
					asked = true
				case "sshautoauth":
					if failed || s.AskLogin {
						err = login(SSHPrompt{Failed: failed})
					} else {
						err = write(sized(map[string]any{"action": "sshautoauth"}))
					}
					asked = true
				case "autherror":
					err = errSSHAuth
				case "sessiontimeout":
					err = errors.New("the device's SSH server did not answer in time")
				case "connectionerror":
					err = errors.New("the server could not reach the device's SSH port")
				case "close":
					err = fmt.Errorf("the server refused the session (%s)", cmp.Or(m.Cause, "not authorized"))
				}
				if err != nil {
					fail(err)
					conn.Close()
					return
				}
			}
		}
	})

	var pending []byte // an incomplete UTF-8 sequence, frames are text
	in := (<-chan []byte)(nil)
	ping := time.NewTicker(sshKeepalive)
	defer ping.Stop()
	inputClosed := false
loop:
	for {
		select {
		case <-quit:
			break loop
		case <-started:
			started, in = nil, input
			read()
		case <-ping.C:
			conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
		case <-resize:
			if in != nil {
				write(sized(map[string]any{"action": "resize"}))
			}
		case b, ok := <-in:
			if !ok {
				inputClosed = true
				break loop
			}
			var text string
			text, pending = sshText(append(pending, b...))
			if text != "" && write([]byte("~"+text)) != nil {
				break loop
			}
		}
	}
	conn.Close() // unblocks the reader
	wg.Wait()
	if inputClosed {
		return nil
	}
	return sessErr
}

// sshText is b as text for a frame, without an incomplete UTF-8 sequence at
// its end, which is returned for the next keystrokes. Invalid bytes, which
// the server would close the session for, become U+FFFD.
func sshText(b []byte) (string, []byte) {
	end := len(b)
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				end = i
			}
			break
		}
	}
	return strings.ToValidUTF8(string(b[:end]), "�"), append([]byte(nil), b[end:]...)
}

// StartWebSSH runs s on the controlling terminal in raw mode, Ctrl-] ends
// it. The terminal is back to normal while s.Login asks.
func StartWebSSH(s WebSSH) error {
	fd := int(os.Stdin.Fd())
	cooked, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("failed to set raw mode: %w", err)
	}
	defer term.Restore(fd, cooked)
	if login := s.Login; login != nil {
		s.Login = func(p SSHPrompt) (SSHLogin, bool) {
			term.Restore(fd, cooked)
			defer term.MakeRaw(fd)
			return login(p)
		}
	}
	return s.Run(stdinUntilExit(), os.Stdout, stdoutSize, nil)
}

// ForgetSSHLogin has the server drop the SSH login it keeps to nodeID for
// this user.
func ForgetSSHLogin(nodeID string) error {
	b, _ := json.Marshal(map[string]any{"action": "changedevice", "nodeid": nodeID, "ssh": 0})
	return send(b)
}
