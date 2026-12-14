package meshcentral

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// UDP has no connections, so a UDP route opens a relay tunnel per client
// address, on its first datagram, and closes it once neither side has sent
// anything for udpIdle. The agent sends each tunnel message as one datagram
// from its own socket and returns every datagram that socket gets, so
// request and reply protocols work but ones that move to another port, such
// as TFTP transfers or SIP media, don't.
var udpIdle = time.Minute

const (
	udpQueue    = 256 // datagrams waiting on a client's tunnel, more are dropped
	udpMaxPeers = 64  // clients with a tunnel open, a new one closes the quietest
)

type udpPeer struct {
	addr net.Addr
	in   chan []byte
	done chan struct{}
	once sync.Once
	last atomic.Int64 // UnixNano of the last datagram either way
}

func (p *udpPeer) stop()  { p.once.Do(func() { close(p.done) }) }
func (p *udpPeer) touch() { p.last.Store(time.Now().UnixNano()) }

func (r *Route) startUDP(bindAddress string) error {
	// The agent's socket is udp4, an IPv6 target fails on the device with
	// no word back.
	if ip, err := netip.ParseAddr(r.Target); err == nil && ip.Is6() {
		return fmt.Errorf("UDP target %s is IPv6, the MeshCentral agent forwards UDP over IPv4 only", r.Target)
	}
	packets, err := net.ListenPacket("udp", net.JoinHostPort(bindAddress, strconv.Itoa(r.LocalPort)))
	if err != nil {
		return fmt.Errorf("unable to bind to local UDP port %s:%d: %w", bindAddress, r.LocalPort, err)
	}
	r.packets = packets
	r.LocalPort = packets.LocalAddr().(*net.UDPAddr).Port
	r.peers = map[string]*udpPeer{}
	go r.readDatagrams()
	return nil
}

// readDatagrams hands each datagram to its client's tunnel, opening one for
// a new client.
func (r *Route) readDatagrams() {
	buf := make([]byte, 65535)
	for {
		n, addr, err := r.packets.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Windows reports an ICMP port unreachable for an earlier reply
			// here, the socket is still fine.
			if settings.debug {
				fmt.Fprintln(r.Out, "UDP read error:", err)
			}
			continue
		}
		if n == 0 { // a tunnel message can't carry an empty datagram
			continue
		}
		key := addr.String()
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return
		}
		p := r.peers[key]
		if p == nil {
			if len(r.peers) >= udpMaxPeers {
				r.quietestPeer().stop()
			}
			p = &udpPeer{addr: addr, in: make(chan []byte, udpQueue), done: make(chan struct{})}
			p.touch()
			r.peers[key] = p
			go r.handlePeer(key, p)
		}
		r.mu.Unlock()
		select {
		case p.in <- append([]byte(nil), buf[:n]...):
		default: // the tunnel is behind, drop it as a congested link would
		}
	}
}

// quietestPeer is the client that sent or got a datagram longest ago.
// r.mu must be held.
func (r *Route) quietestPeer() *udpPeer {
	var q *udpPeer
	for _, p := range r.peers {
		if q == nil || p.last.Load() < q.last.Load() {
			q = p
		}
	}
	return q
}

// handlePeer runs one client's tunnel until it goes idle or the route closes.
func (r *Route) handlePeer(key string, p *udpPeer) {
	defer func() {
		p.stop()
		r.mu.Lock()
		if r.peers[key] == p {
			delete(r.peers, key)
		}
		r.mu.Unlock()
	}()
	if settings.debug {
		fmt.Fprintln(r.Out, "UDP client", key)
	}
	ws, err := dialWithRetry(r.tunnelURL(), r.Out)
	if err != nil {
		fmt.Fprintf(r.Out, "Unable to connect to server: %v\n", err)
		return
	}
	// Stopped first, so the reader can tell our close from the relay's.
	defer func() {
		p.stop()
		ws.Close()
	}()

	// Relay -> client: each binary message is one datagram.
	go func() {
		defer p.stop()
		established := false
		for {
			kind, msg, err := ws.ReadMessage()
			if err != nil {
				select {
				case <-p.done:
				default:
					if !established {
						fmt.Fprintf(r.Out, "Tunnel to remote UDP port %d failed: %v\n", r.RemotePort, errTunnelNotEstablished)
					} else if err := relayEnded(err); err != errRelayClosed || settings.debug {
						fmt.Fprintf(r.Out, "UDP tunnel from %s to remote port %d ended: %v\n", key, r.RemotePort, err)
					}
				}
				return
			}
			switch {
			case kind == websocket.TextMessage && (string(msg) == "c" || string(msg) == "cr"):
				established = true
				if string(msg) == "cr" {
					r.markRecorded()
				}
			case kind == websocket.BinaryMessage && len(msg) > 0:
				established = true
				p.touch()
				if _, err := r.packets.WriteTo(msg, p.addr); err != nil && settings.debug {
					fmt.Fprintln(r.Out, "UDP write error:", err)
				}
			}
		}
	}()

	// Client -> relay.
	idle := udpIdle
	tick := time.NewTicker(idle / 4)
	defer tick.Stop()
	for {
		select {
		case <-p.done:
			return
		case d := <-p.in:
			p.touch()
			if err := ws.WriteMessage(websocket.BinaryMessage, d); err != nil {
				if settings.debug {
					fmt.Fprintln(r.Out, "WebSocket write error:", err)
				}
				return
			}
		case <-tick.C:
			if time.Since(time.Unix(0, p.last.Load())) >= idle {
				return
			}
		}
	}
}
