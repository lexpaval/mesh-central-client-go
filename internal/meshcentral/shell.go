package meshcentral

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/term"
)

const exitKey = 0x1D // Ctrl-]

func randomHex() (string, error) {
	bytes := make([]byte, 5)
	_, err := rand.Read(bytes)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// maxTunnelMessage bounds a relay tunnel's messages, the device sends them.
// Desktop commands are the largest, a jumbo header ahead of one.
const maxTunnelMessage = maxDesktopCommand + 8

// dialTunnel asks the agent on nodeID to join a relay tunnel for protocol p
// (1 terminal, 2 desktop, 5 files) and dials our side of it.
func dialTunnel(nodeID string, p int) (*websocket.Conn, error) {
	id, _ := randomHex()

	if err := send([]byte(fmt.Sprintf(
		`{"action":"msg","nodeid":"%s","type":"tunnel","usage":%d,"value":"*/meshrelay.ashx?p=%d&nodeid=%s&id=%s&rauth=%s","responseid":"meshctrl"}`,
		nodeID, p, p, nodeID, id, settings.RCookie))); err != nil {
		return nil, err
	}

	wsUrl, err := url.Parse(fmt.Sprintf("%s?browser=1&p=%d&nodeid=%s&id=%s&auth=%s",
		settings.ServerURL, p, nodeID, id, settings.ACookie))
	if err != nil {
		return nil, err
	}

	dialer := websocket.Dialer{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: settings.Insecure},
	}
	conn, _, err := dialer.Dial(wsUrl.String(), http.Header{})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(maxTunnelMessage)
	return conn, nil
}

// The agent's consent flags, as a server's consent policy sets them. A
// session's options add flags to the policy's, the agent never drops one.
const (
	consentDesktop    = 0x08 // the local user allows access first
	consentTerminal   = 0x10
	consentFiles      = 0x20
	consentPrivacyBar = 0x40 // a bar on the device's screen during a desktop session
)

// tunnelOptions are the options message a tunnel's opener sends before the
// protocol, as the web UI does, for the agent to apply to the session.
type tunnelOptions map[string]any

func (o tunnelOptions) consent(flag int) {
	c, _ := o["consent"].(int)
	o["consent"] = c | flag
}

// json is the message, nil without options.
func (o tunnelOptions) json() []byte {
	if len(o) == 0 {
		return nil
	}
	o["type"] = "options"
	b, _ := json.Marshal(o)
	return b
}

// SessionEvents report a shell or files session's state, from its
// goroutines. Either may be nil.
type SessionEvents struct {
	// Recorded is called when the server says it records the session.
	Recorded func()
	// Notice gets the agent's status messages, such as waiting for the
	// local user to allow access, and "" once it took the message back,
	// which it does when access was allowed.
	Notice func(string)
}

func (ev SessionEvents) recorded() {
	if ev.Recorded != nil {
		ev.Recorded()
	}
}

func (ev SessionEvents) notice(s string) {
	if ev.Notice != nil {
		ev.Notice(s)
	}
}

// agentConsole reads an agent's console message off a tunnel's control
// channel, as the web UI does: msg is "" when the agent takes its message
// back, which it does once the local user allowed access. failed is set for
// an error that ends the session, such as access denied. ok is false for
// other messages.
func agentConsole(b []byte) (msg string, failed, ok bool) {
	var m struct {
		CtrlChannel any     `json:"ctrlChannel"`
		Type        string  `json:"type"`
		Msg         *string `json:"msg"`
		MsgID       int     `json:"msgid"`
	}
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, &m) != nil || fmt.Sprint(m.CtrlChannel) != "102938" || m.Type != "console" {
		return "", false, false
	}
	if m.Msg != nil {
		msg = *m.Msg
	}
	return msg, m.MsgID == 2, true
}

// joinTunnel waits up to timeout for the device to join a tunnel conn just
// dialed, then starts protocol p on it. what names the access it needs.
// recorded is called if the server records the session.
func joinTunnel(conn *websocket.Conn, p int, timeout time.Duration, what string, recorded func(), options []byte) error {
	for {
		conn.SetReadDeadline(time.Now().Add(timeout))
		_, b, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("the device did not answer (offline, or no %s access): %w", what, err)
		}
		if string(b) == "c" || string(b) == "cr" { // "cr" when the session is recorded
			if string(b) == "cr" {
				recorded()
			}
			break
		}
	}
	// Options the agent applies to the session go before the protocol.
	if options != nil {
		if err := conn.WriteMessage(websocket.TextMessage, options); err != nil {
			return err
		}
	}
	return conn.WriteMessage(websocket.TextMessage, []byte(strconv.Itoa(p)))
}

// runShellSession pipes one tunnel session between input and out, ask has
// the device's local user allow it first. Returns (inputClosed, err):
// inputClosed means the user ended it, err is set when the tunnel dropped
// unexpectedly.
func runShellSession(wsConn *websocket.Conn, protocol int, ask bool, input <-chan []byte, out io.Writer, size func() (int, int), resize <-chan struct{}, ev SessionEvents) (bool, error) {
	if settings.debug {
		fmt.Fprintln(os.Stderr, "Websocket connected")
	}

	// The keepalive, the reader's handshake reply and the input loop all write.
	var wmu sync.Mutex
	write := func(msgType int, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return wsConn.WriteMessage(msgType, b)
	}
	sendOptions := func() error {
		cols, rows := size()
		if cols <= 0 || rows <= 0 {
			cols, rows = 80, 24 // terminal not laid out yet, a resize follows
		}
		o := tunnelOptions{"protocol": protocol, "cols": cols, "rows": rows, "xterm": true}
		if ask {
			o.consent(consentTerminal)
		}
		return write(websocket.TextMessage, o.json())
	}
	// The options only size the session as it starts, the agent resizes its
	// terminal on termsize. Until it has started the options send the latest size.
	var started atomic.Bool
	sendSize := func() error {
		cols, rows := size()
		if !started.Load() || cols <= 0 || rows <= 0 {
			return nil
		}
		return write(websocket.TextMessage, []byte(fmt.Sprintf(`{"ctrlChannel":"102938","type":"termsize","cols":%d,"rows":%d}`, cols, rows)))
	}

	quit := make(chan struct{})
	var sessErr error
	var wg sync.WaitGroup

	wg.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				epoch := time.Now().UnixNano() / int64(time.Millisecond)
				if err := write(websocket.TextMessage, []byte(fmt.Sprintf(`{"ctrlChannel":102938,"type":"rtt","time":%d}`, epoch))); err != nil {
					return
				}
			}
		}
	})

	wg.Go(func() {
		defer close(quit)
		for {
			msgType, msg, err := wsConn.ReadMessage()
			if err != nil {
				if !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
					sessErr = err
				}
				return
			}
			if msgType == websocket.BinaryMessage {
				out.Write(msg)
			} else if text, _, ok := agentConsole(msg); ok {
				ev.notice(text)
			} else if string(msg) == "c" || string(msg) == "cr" { // "cr" when the session is recorded
				if string(msg) == "cr" {
					ev.recorded()
				}
				sendOptions()
				if err := write(websocket.TextMessage, []byte(fmt.Sprintf("%d", protocol))); err != nil {
					sessErr = err
					return
				}
				started.Store(true)
				sendSize() // in case it changed since the options
			}
		}
	})

	inputClosed := false
loop:
	for {
		select {
		case <-quit:
			break loop
		case <-resize:
			sendSize()
		case b, ok := <-input:
			if !ok {
				write(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, `{"ctrlChannel":"102938","type":"close"}`))
				inputClosed = true
				break loop
			}
			if err := write(websocket.BinaryMessage, b); err != nil {
				break loop
			}
		}
	}
	wsConn.Close() // unblocks the reader
	wg.Wait()
	return inputClosed, sessErr
}

// maxShellReconnectAttempts bounds how many times a dropped shell session
// will be redialed before giving up, so a permanently unreachable server
// produces a clear final message instead of retrying silently forever.
const maxShellReconnectAttempts = 8

// RunShell runs an interactive shell on nodeID (protocol 1 is the device's
// default shell, 6 PowerShell on Windows agents) between in and out,
// redialing if the tunnel drops. It returns once in hits EOF, the remote shell
// exits, or the session can't be restored. ask has the device's local user
// allow it first, on top of what the server's consent policy requires, and
// again on reconnects. size reports the terminal size, resize (may be nil)
// signals that it changed. ev's Recorded is called again on reconnects.
func RunShell(nodeID string, protocol int, ask bool, in io.Reader, out io.Writer, size func() (cols, rows int), resize <-chan struct{}, ev SessionEvents) error {
	done := make(chan struct{})
	defer close(done)

	// One reader across reconnects, so a dropped session doesn't leave a
	// blocked Read behind that swallows the next session's keystrokes.
	input := make(chan []byte)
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

	backoff := time.Second
	for attempt := 1; ; attempt++ {
		wsConn, err := dialTunnel(nodeID, 1)
		if err != nil {
			return fmt.Errorf("unable to connect to server: %w", err)
		}

		inputClosed, err := runShellSession(wsConn, protocol, ask, input, out, size, resize, ev)
		if inputClosed || err == nil {
			return nil
		}
		if attempt >= maxShellReconnectAttempts {
			return fmt.Errorf("session lost (%v), giving up after %d attempts", err, maxShellReconnectAttempts)
		}

		fmt.Fprintf(out, "\r\n[reconnect] Session lost (%v), retrying...\r\n", err)
		time.Sleep(backoff)
		if backoff < 15*time.Second {
			backoff *= 2
		}
	}
}

// StartShell runs a shell on the controlling terminal in raw mode, Ctrl-]
// ends the session. ask has the device's local user allow it first.
func StartShell(nodeID string, protocol int, ask bool) {
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		fmt.Println("Failed to set raw mode:", err)
		return
	}
	defer term.Restore(fd, oldState)

	var once sync.Once
	waiting := false
	ev := SessionEvents{
		Recorded: func() {
			once.Do(func() { fmt.Fprint(os.Stderr, "\r\n[recorded] The server records this session\r\n") })
		},
		Notice: func(msg string) {
			switch {
			case msg != "":
				waiting = true
				fmt.Fprintf(os.Stderr, "\r\n[device] %s\r\n", msg)
			case waiting:
				waiting = false
				fmt.Fprint(os.Stderr, "[device] Access granted\r\n")
			}
		},
	}
	if err := RunShell(nodeID, protocol, ask, stdinUntilExit(), os.Stdout, stdoutSize, nil, ev); err != nil {
		fmt.Fprintf(os.Stderr, "\r\n%v\r\n", err)
	}
}

// stdinUntilExit reads the terminal until Ctrl-].
func stdinUntilExit() io.Reader {
	return readerFunc(func(p []byte) (int, error) {
		n, err := os.Stdin.Read(p)
		if i := bytes.IndexByte(p[:n], exitKey); i >= 0 {
			fmt.Fprint(os.Stderr, "\r\n[exit] Detected Ctrl-]\r\n")
			return i, io.EOF
		}
		return n, err
	})
}

func stdoutSize() (cols, rows int) {
	cols, rows, _ = term.GetSize(int(os.Stdout.Fd()))
	return cols, rows
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
