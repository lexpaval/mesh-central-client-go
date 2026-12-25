package meshcentral

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lexpaval/mesh-central-client-go/internal/progress"
)

// Route forwards a local TCP or UDP port to a port on a node, or on a host
// reachable from it. Each accepted connection, or each UDP client address,
// gets its own relay tunnel.
//
// A device without an agent is reached by the server, or by its group's relay
// device. It has no other hosts behind it, so no Target.
type Route struct {
	NodeID      string
	BindAddress string // empty means 127.0.0.1
	LocalPort   int    // 0 picks a free port, Start writes back the bound one
	Target      string // empty means the node itself
	RemotePort  int
	UDP         bool      // forward UDP datagrams instead of TCP connections
	Out         io.Writer // tunnel errors and debug output, os.Stdout if nil

	listener net.Listener
	packets  net.PacketConn // the UDP socket, in place of listener
	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	peers    map[string]*udpPeer // UDP tunnels by client address
	closed   bool
	recorded atomic.Bool
}

// Start binds the local listener and accepts in the background until Close.
// The control socket must already be authenticated (StartSocket returned).
func (r *Route) Start() error {
	if r.Out == nil {
		r.Out = os.Stdout
	}
	if d, ok := agentless(r.NodeID); ok {
		if r.Target != "" {
			return errors.New("a device without an agent can't forward to other hosts")
		}
		if r.UDP && d.Relay == "" {
			return errors.New("the server forwards only TCP to a device without an agent")
		}
	}
	bindAddress := r.BindAddress
	if bindAddress == "" {
		bindAddress = "127.0.0.1"
	}
	if r.UDP {
		return r.startUDP(bindAddress)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(bindAddress, strconv.Itoa(r.LocalPort)))
	if err != nil {
		return fmt.Errorf("unable to bind to local TCP port %s:%d: %w", bindAddress, r.LocalPort, err)
	}
	r.listener = listener
	r.LocalPort = listener.Addr().(*net.TCPAddr).Port
	r.conns = map[net.Conn]struct{}{}

	go func() {
		for {
			conn, err := listener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				fmt.Fprintln(r.Out, "Error accepting connection:", err)
				continue
			}
			go r.handleConn(conn)
		}
	}()
	return nil
}

// Close stops listening and drops the route's open tunnels.
func (r *Route) Close() {
	if r.listener != nil {
		r.listener.Close()
	}
	if r.packets != nil {
		r.packets.Close()
	}
	r.mu.Lock()
	r.closed = true
	for c := range r.conns {
		c.Close()
	}
	for _, p := range r.peers {
		p.stop()
	}
	r.mu.Unlock()
}

// Recorded reports whether the server has recorded a connection on this route.
func (r *Route) Recorded() bool { return r.recorded.Load() }

// markRecorded notes, once, that the relay records this route's tunnels.
func (r *Route) markRecorded() {
	if r.recorded.CompareAndSwap(false, true) {
		fmt.Fprintln(r.Out, "The server records the connections on this route")
	}
}

// Active returns the number of connections, or UDP clients, currently
// tunnelled.
func (r *Route) Active() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns) + len(r.peers)
}

func (r *Route) handleConn(conn net.Conn) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		conn.Close()
		return
	}
	r.conns[conn] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.conns, conn)
		r.mu.Unlock()
		conn.Close()
	}()

	if settings.debug {
		fmt.Fprintln(r.Out, "Client connected")
	}
	conn.(*net.TCPConn).SetKeepAlive(true)
	conn.(*net.TCPConn).SetKeepAlivePeriod(30 * time.Second)

	wsConn, err := dialWithRetry(r.tunnelURL(), r.Out)
	if err != nil {
		fmt.Fprintf(r.Out, "Unable to connect to server: %v\n", err)
		return
	}
	if settings.debug {
		fmt.Fprintln(r.Out, "Websocket connected")
	}
	end := pumpBidirectional(wsConn, conn, conn, r.markRecorded)
	r.mu.Lock()
	stopped := r.closed
	r.mu.Unlock()
	switch {
	case stopped:
	case errors.Is(end.err, errTunnelNotEstablished) || errors.Is(end.err, errTunnelNoData):
		fmt.Fprintf(r.Out, "Tunnel to remote port %d failed: %v\n", r.RemotePort, end.err)
	case !end.clean() || settings.debug:
		fmt.Fprintf(r.Out, "Tunnel from %s to remote port %d ended: %v\n", conn.RemoteAddr(), r.RemotePort, end)
	}
}

// agentless is the device with that ID if it's known to have no agent.
func agentless(nodeID string) (Device, bool) {
	settings.deviceMu.Lock()
	defer settings.deviceMu.Unlock()
	i := slices.IndexFunc(settings.Devices, func(d Device) bool { return d.Id == nodeID })
	if i < 0 || !settings.Devices[i].Local {
		return Device{}, false
	}
	return settings.Devices[i], true
}

func (r *Route) tunnelURL() string {
	server, nodeID, target := settings.ServerURL, r.NodeID, r.Target
	if d, ok := agentless(r.NodeID); ok {
		if d.Relay != "" {
			nodeID, target = d.Relay, d.Host
		} else {
			server = strings.Replace(server, "meshrelay.ashx", localRelay, 1)
		}
	}
	query := url.Values{}
	query.Add("auth", settings.ACookie)
	query.Add("nodeid", nodeID)
	proto := "tcp"
	if r.UDP {
		proto = "udp"
	}
	query.Add(proto+"port", strconv.Itoa(r.RemotePort))
	if target != "" {
		query.Add(proto+"addr", target)
	}
	return server + "?" + query.Encode()
}

// localRelay is the server's endpoint for devices it reaches itself.
const localRelay = "localrelay.ashx"

// dialWithRetry dials a websocket URL with a few retries on transient
// failures (e.g. brief network blip). It does not retry mid-session drops.
// Retry progress (when debug logging is enabled) is written to out.
func dialWithRetry(urlStr string, out io.Writer) (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		TLSClientConfig:  &tls.Config{InsecureSkipVerify: settings.Insecure},
	}

	var lastErr error
	backoff := 500 * time.Millisecond
	for attempt := range 4 {
		if attempt > 0 {
			time.Sleep(backoff)
			if backoff < 4*time.Second {
				backoff *= 2
			}
			if settings.debug {
				fmt.Fprintf(out, "Retrying tunnel dial (attempt %d)...\n", attempt+1)
			}
		}
		conn, resp, err := dialer.Dial(urlStr, http.Header{})
		if err == nil {
			return conn, nil
		}
		if resp != nil && resp.StatusCode == http.StatusNotFound && strings.Contains(urlStr, "/"+localRelay+"?") {
			return nil, errors.New("the server doesn't connect to devices without an agent (it runs in WAN only mode)")
		}
		lastErr = err
	}
	return nil, lastErr
}

// Tunnel failures the relay reports only by closing the WebSocket, turned
// into errors so callers can tell the user what went wrong.
var (
	errTunnelNotEstablished = errors.New("server closed the tunnel before the device connected (device offline, wrong node ID, or no access)")
	errTunnelNoData         = errors.New("device accepted the tunnel but closed it without sending data (is a service listening on the remote port?)")
)

// The clean ends of a tunnel that carried data.
var (
	errLocalClosed = errors.New("closed by the local client")
	errRelayClosed = errors.New("closed by the relay (the remote service, the agent or the server ended it)")
)

// tunnelEnd is how a tunnel ended: why, how long it was open, what it
// carried and how long it had been idle.
type tunnelEnd struct {
	err        error // errLocalClosed or errRelayClosed for a clean close
	open, idle time.Duration
	sent, recv int64
}

// clean reports whether one side closed the tunnel normally after it carried data.
func (e tunnelEnd) clean() bool {
	return errors.Is(e.err, errLocalClosed) || errors.Is(e.err, errRelayClosed)
}

func (e tunnelEnd) String() string {
	return fmt.Sprintf("%v (open %s, idle %s, %s sent, %s received)", e.err,
		e.open.Round(time.Second), e.idle.Round(time.Second), progress.Size(e.sent), progress.Size(e.recv))
}

// relayEnded describes the error that ended reading from the relay, once
// the tunnel carried data.
func relayEnded(err error) error {
	var ce *websocket.CloseError
	switch {
	case websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseNoStatusReceived):
		return errRelayClosed
	case errors.As(err, &ce) && ce.Code == websocket.CloseAbnormalClosure:
		return fmt.Errorf("connection to the server dropped without a close message (server, proxy or network): %w", err)
	case errors.As(err, &ce):
		return fmt.Errorf("relay closed the tunnel: %w", err)
	}
	return fmt.Errorf("connection to the server failed: %w", err)
}

// pumpBidirectional relays bytes between wsConn and a local stream (src/dst
// may be the same net.Conn, or split streams like stdin/stdout). It blocks
// until either side closes, then returns how the tunnel ended: the first
// side to close or fail, or one of the errTunnel* errors if the relay closed
// before any data flowed. It only closes wsConn itself; closing src/dst is
// the caller's responsibility, since some callers (stdin/stdout) must not be
// closed. recorded (may be nil) is called if the relay says it records the
// tunnel.
func pumpBidirectional(wsConn *websocket.Conn, src io.Reader, dst io.Writer, recorded func()) tunnelEnd {
	start := time.Now()
	var sent, recv, last atomic.Int64 // last: unix nanoseconds of the last data either way
	last.Store(start.UnixNano())
	done := make(chan struct{})
	var once sync.Once
	var cause error
	closeAll := func(err error) {
		once.Do(func() {
			cause = err
			wsConn.Close()
			close(done)
		})
	}

	// WS -> dst: each WS message is already a complete chunk, write it
	// straight to dst with no intermediate buffering. The relay sends "c"
	// (or "cr" when recorded) once the device side joins the tunnel.
	go func() {
		established, gotData := false, false
		for {
			messageType, message, err := wsConn.ReadMessage()
			if err != nil {
				switch {
				case !established:
					closeAll(errTunnelNotEstablished)
				case !gotData:
					closeAll(errTunnelNoData)
				default:
					closeAll(relayEnded(err))
				}
				return
			}
			if messageType == websocket.TextMessage && (string(message) == "c" || string(message) == "cr") {
				established = true
				if string(message) == "cr" && recorded != nil {
					recorded()
				}
			}
			if messageType == websocket.BinaryMessage && len(message) > 0 {
				established, gotData = true, true
				recv.Add(int64(len(message)))
				last.Store(time.Now().UnixNano())
				if _, err := dst.Write(message); err != nil {
					closeAll(fmt.Errorf("writing to the local client failed: %w", err))
					return
				}
			}
		}
	}()

	// src -> WS: read a chunk, forward it as one WS message.
	go func() {
		buf := make([]byte, 32768) // Reused across reads
		for {
			n, err := src.Read(buf)
			if n > 0 {
				sent.Add(int64(n))
				last.Store(time.Now().UnixNano())
				if werr := wsConn.WriteMessage(websocket.BinaryMessage, buf[:n]); werr != nil {
					closeAll(fmt.Errorf("sending to the server failed: %w", werr))
					return
				}
			}
			if err != nil {
				if err == io.EOF {
					closeAll(errLocalClosed)
				} else {
					closeAll(fmt.Errorf("reading from the local client failed: %w", err))
				}
				return
			}
		}
	}()

	<-done
	now := time.Now()
	return tunnelEnd{err: cause, open: now.Sub(start), idle: now.Sub(time.Unix(0, last.Load())),
		sent: sent.Load(), recv: recv.Load()}
}

// StartProxyRouter runs the SSH ProxyCommand tunnel: stdin/stdout of this
// process ARE the raw SSH byte stream, so unlike the control socket and
// shell session, a lost tunnel here can never be transparently reconnected
// mid-stream without corrupting the SSH transport. Instead, once connected,
// any tunnel loss terminates the process with a clear stderr message so the
// ssh client (and VSCode Remote-SSH) sees the ProxyCommand exit and reports
// the failure instead of hanging forever.
func StartProxyRouter(r *Route) {
	if settings.debug {
		fmt.Fprintf(os.Stderr, "Proxy connecting to: %s\n", r.tunnelURL())
	}

	wsConn, err := dialWithRetry(r.tunnelURL(), os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Unable to connect to server: %v\n", err)
		os.Exit(1)
	}

	if settings.debug {
		fmt.Fprintf(os.Stderr, "Proxy WebSocket connected\n")
	}

	end := pumpBidirectional(wsConn, os.Stdin, os.Stdout, nil)

	if !end.clean() {
		fmt.Fprintf(os.Stderr, "\nProxy tunnel to MeshCentral lost: %v\n", end)
		os.Exit(1)
	}
	if settings.debug {
		fmt.Fprintf(os.Stderr, "Proxy tunnel ended: %v\n", end)
	}
	os.Exit(0)
}
