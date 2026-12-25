package meshcentral

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
)

type Device struct {
	Id          string
	Name        string // Hostname (rname)
	DisplayName string // Custom name from MeshCentral
	OS          string
	IP          string
	Icon        int
	Conn        int
	Pwr         int
	MeshID      string // device group
	Group       string // device group name
	Desc        string
	Tags        []string
	Users       []string // logged in
	UPNUsers    []string // the same users by principal name
	Agent       bool     // has a mesh agent
	AgentTag    string
	Caps        int       // what the agent can open, Cap*; -1 where it reported none
	AMT         bool      // has Intel AMT
	AMTState    string    // Intel AMT's state number
	WSC         *WSC      // nil where unreported
	Sessions    []Session // open connections to the agent, by kind and user
	Local       bool      // in a group of devices without an agent, reached by the server or a relay agent
	SSHSaved    bool      // the server keeps an SSH login to the device for this user
	Host        string    // Local: its address
	Relay       string    // Local: the ID of the device whose agent reaches it, "" for the server
	Ports       Ports
}

// Ports are the ports the web UI connects to on a device where they aren't
// the usual ones, 0 where they are.
type Ports struct{ SSH, RDP, VNC, HTTP, HTTPS int }

// The agent's capabilities, its agent.caps bits.
const (
	CapDesktop  = 1
	CapTerminal = 2
	CapFiles    = 4
)

// Can says whether d's agent can open c, a Cap*. As the web UI does,
// without a report it's taken as able; a device without an agent can't.
func (d Device) Can(c int) bool {
	if d.Local {
		return false
	}
	return !d.Agent || d.Caps < 0 || d.Caps&c != 0
}

// WSC is the Windows Security Center's state, "OK" or a problem.
type WSC struct{ AV, Update, Firewall string }

type Settings struct {
	ServerURL             string
	Username              string
	Password              string
	Token                 string
	EmailToken            bool
	SMSToken              bool
	AuthCookie            string
	ServerID              string
	LoginKey              string // the server's URL login key, see config.Profile
	WebSocket             *websocket.Conn
	wsMu                  sync.Mutex // gorilla allows one concurrent writer per conn
	WebChannel            chan struct{}
	AuthErrChannel        chan error
	ACookie               string
	RCookie               string
	RenewCookieTimer      *time.Timer
	ServerAuthClientNonce string
	MeshServerTlsHash     string
	ServerHttpsHash       string
	deviceMu              sync.Mutex // protects query channels and the device snapshot
	Devices               []Device
	DeviceQueryState      int
	deviceChan            chan struct{}
	groups                map[string]string // mesh ID -> device group name
	groupTypes            map[string]int    // mesh ID -> group type, as groups
	groupRelays           map[string]string // mesh ID -> relay device's ID, as groups
	groupList             []Group           // the same groups with their types, guarded by deviceMu
	serverInfo            serverInfo        // guarded by deviceMu
	serverLinks           []ServerLink      // the same
	groupChan             chan struct{}
	Insecure              bool
	profile               config.Profile // StartSocket logged in with, keeps the 2FA cookie and login token
	replyMu               sync.Mutex
	replyChan             chan struct{} // closed by replied, guarded by replyMu
	debug                 bool
	closing               atomic.Bool // set by StopSocket, read by the socket reader
	// The running socket reader's end and a cancel for its reconnect dials,
	// guarded by wsMu. StopSocket waits for the reader so it can't outlive
	// its session and act on the next one.
	readerDone      chan struct{}
	cancelDial      context.CancelFunc
	initialAuthDone bool
}

var settings Settings

func ApplySettings(insecure bool, debug bool) {
	settings.Insecure = insecure
	settings.debug = debug
}

func ApplyAuth(token string, emailToken bool, smsToken bool) {
	settings.Token = token
	settings.EmailToken = emailToken
	settings.SMSToken = smsToken
}

// TokenPrompt is asked for a 2FA token when the server requires one. It
// returns the token, or "email"/"sms" to have one sent; ok=false aborts the
// login. Defaults to prompting on the controlling terminal.
var TokenPrompt func(email2fa, sms2fa, emailSent bool) (token string, ok bool) = promptForToken

// SSOPrompt is asked for a Router link (see ParseRouterLink) when an SSO
// profile has no valid login token; ok=false aborts the login. web is the
// sign-in page. Defaults to opening the browser and reading the link from the
// controlling terminal.
var SSOPrompt func(server string, web *url.URL) (link string, ok bool) = promptForSSOLink

// OnConnectionLost is called when an authenticated session can't be kept
// alive (reconnects exhausted, auth revoked). Defaults to exiting the process.
var OnConnectionLost = func(err error) {
	fmt.Fprintf(os.Stderr, "\n%v\n", err)
	os.Exit(1)
}

// OnStatus gets the control connection's status messages: a lost connection
// being redialed or restored, a login token that couldn't be kept. Defaults
// to printing them; the GUI logs them.
var OnStatus = func(msg string) { fmt.Fprintln(os.Stderr, msg) }

// OnControlState is called when the control socket drops (false) and when
// it's restored (true) after a reconnect. The GUI uses it to update the
// status bar; the default does nothing.
var OnControlState = func(up bool) {}

// NodeEvent is a device event the server pushed. "nodeconnect" carries the
// new Conn/Pwr state. "addnode" and "changenode" usually carry the device in
// Device, whose Conn/Pwr are then not the live state (nodeconnect tracks it).
// The others, and those two without Device, mean the device list is stale.
type NodeEvent struct {
	Action    string
	NodeID    string
	Conn, Pwr int
	Device    *Device
	Sessions  []Session // devicesessions
}

// OnNodeEvent is called on the control socket reader for device events. Nil
// in the CLI.
var OnNodeEvent func(NodeEvent)

// send writes a text message on the control socket, serialized against the
// reader goroutine, the cookie renew timer and concurrent callers.
func send(msg []byte) error {
	settings.wsMu.Lock()
	defer settings.wsMu.Unlock()
	if settings.WebSocket == nil {
		return errors.New("not connected to server")
	}
	return settings.WebSocket.WriteMessage(websocket.TextMessage, msg)
}
