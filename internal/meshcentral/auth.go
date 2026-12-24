package meshcentral

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/pterm/pterm"
	"golang.org/x/term"
)

type authError struct {
	code      string
	message   string
	email2fa  bool
	sms2fa    bool
	emailSent bool
}

func (e authError) Error() string {
	return e.message
}

// maxControlReconnectAttempts bounds how many times the control socket will
// try to redial after an unexpected drop before giving up and exiting, so a
// permanently unreachable server produces a visible error instead of an
// infinite silent retry loop.
const maxControlReconnectAttempts = 8

const controlAuthTimeout = 15 * time.Second

// loginTokenExpiry bounds how long an SSO login lasts before the browser
// sign-in is needed again, in minutes as createLoginToken takes it.
const loginTokenExpiry = 30 * 24 * 60

// StartSocket logs in with the default profile, see StartSocketAs.
func StartSocket() error { return StartSocketAs(config.GetDefaultProfile()) }

// StartSocketAs logs in with p and keeps the control socket open, reconnecting
// after drops.
func StartSocketAs(p config.Profile) error {
	settings.profile = p
	settings.LoginKey = p.LoginKey

	// SSO profiles log in with a stored login token. Without one (first login,
	// expired, revoked) the user signs in in the browser and hands over the
	// session's auth cookie through a Router link, which is traded for a new
	// token once connected. The cookie is reset so one left by an earlier
	// session (GUI reconnecting with another profile) can't log in.
	settings.AuthCookie = ""
	if p.SSO {
		p.Username, p.Password, _ = p.GetLoginToken()
		if p.Username == "" {
			if err := promptSSO(p.Server); err != nil {
				return err
			}
		}
	}

	// A remembered 2FA cookie stands in for the token until the server
	// rejects it (expired, revoked), then it's dropped and the user prompted.
	usingCookie := false
	if !p.SSO && settings.Token == "" && !settings.EmailToken && !settings.SMSToken {
		if c, err := p.GetTwoFactorCookie(); err == nil && c != "" {
			ApplyAuth("cookie="+c, false, false)
			usingCookie = true
		}
	}

	settings.Username = p.Username
	settings.Password = p.Password
	settings.ServerURL = "wss://" + p.Server + "/meshrelay.ashx"
	settings.initialAuthDone = false

	urlStr := strings.Replace(settings.ServerURL, "meshrelay.ashx", "control.ashx", 1)

	var dialCtx context.Context
	dial := func() (*websocket.Conn, error) {
		options, err := url.Parse(urlStr)
		if err != nil {
			return nil, err
		}

		xtoken := ""
		if settings.EmailToken {
			xtoken = "**email**"
		} else if settings.SMSToken {
			xtoken = "**sms**"
		} else if settings.Token != "" {
			xtoken = settings.Token
		}

		headers := http.Header{}
		query := url.Values{}
		if settings.LoginKey != "" {
			query.Set("key", settings.LoginKey)
		}
		if settings.ServerID == "" {
			if settings.AuthCookie != "" {
				query.Set("auth", settings.AuthCookie)
				if xtoken != "" {
					query.Set("token", xtoken)
				}
			} else {
				auth := base64.StdEncoding.EncodeToString([]byte(settings.Username)) + "," +
					base64.StdEncoding.EncodeToString([]byte(settings.Password))
				if xtoken != "" {
					auth += "," + base64.StdEncoding.EncodeToString([]byte(xtoken))
				}
				headers.Add("x-meshauth", auth)
			}
		} else {
			headers.Add("x-meshauth", "*")
		}
		options.RawQuery = query.Encode()

		dialer := websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  &tls.Config{InsecureSkipVerify: settings.Insecure},
		}
		conn, _, err := dialer.DialContext(dialCtx, options.String(), headers)
		return conn, err
	}

	for {
		// Reset cookie state before each attempt so handleAuthCookieCommand
		// always takes the first-time branch and closes WebChannel
		settings.ACookie = ""
		settings.RCookie = ""
		settings.closing.Store(false)
		settings.AuthErrChannel = make(chan error, 1)
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithCancel(context.Background())

		conn, err := dial()
		if err != nil {
			cancel()
			return fmt.Errorf("unable to connect to server: %w", err)
		}
		conn.SetReadDeadline(time.Now().Add(controlAuthTimeout))

		if settings.debug {
			fmt.Fprintln(os.Stderr, "Connected to server.")
		}

		settings.WebChannel = make(chan struct{})
		done := make(chan struct{})
		settings.wsMu.Lock()
		settings.WebSocket = conn
		settings.readerDone, settings.cancelDial = done, cancel
		settings.wsMu.Unlock()
		go func() {
			defer close(done)
			onServerWebSocket(conn, dial)
		}()

		select {
		case <-settings.WebChannel:
			if settings.LoginKey != p.LoginKey { // a Router link brought it
				if err := settings.profile.SetLoginKey(settings.LoginKey); err != nil {
					OnStatus(fmt.Sprintf("Unable to store the login key: %v", err))
				}
			}
			// A token typed this session is single use, trade it for a 2FA
			// cookie so reconnects and later logins don't prompt again. An SSO
			// session's auth cookie is likewise traded for a login token.
			// Waits for the reply so short CLI commands don't close the socket
			// before it's stored. Servers with remembering disabled never reply.
			var req []byte
			if p.SSO && settings.AuthCookie != "" {
				host, _ := os.Hostname()
				req, _ = json.Marshal(map[string]any{"action": "createLoginToken", "name": "MeshCentral Client on " + host,
					"expire": loginTokenExpiry, "responseid": "mcc"})
			} else if settings.EmailToken || settings.SMSToken || (settings.Token != "" && !strings.HasPrefix(settings.Token, "cookie=")) {
				req = []byte(`{"action":"twoFactorCookie"}`)
			}
			if req != nil {
				reply := make(chan struct{})
				settings.replyMu.Lock()
				settings.replyChan = reply
				settings.replyMu.Unlock()
				if send(req) == nil {
					select {
					case <-reply:
					case <-time.After(5 * time.Second):
					}
				}
			}
			return nil
		case err := <-settings.AuthErrChannel:
			StopSocket()
			ae, ok := err.(authError)
			if ok && p.SSO && ae.code == "badcredentials" {
				if settings.AuthCookie != "" {
					settings.AuthCookie = ""
					return errors.New("the Router link was not accepted: it expires after an hour and works only from the IP address of the browser it was copied from")
				}
				// The login token expired or was revoked, sign in again.
				settings.profile.DeleteLoginToken() // p's user is the token's now
				settings.Username, settings.Password = "", ""
				if err := promptSSO(p.Server); err != nil {
					return err
				}
				continue
			}
			if !ok || ae.code != "tokenrequired" {
				return err
			}
			if usingCookie {
				settings.profile.DeleteTwoFactorCookie()
				ApplyAuth("", false, false)
				usingCookie = false
			}
			token, ok := TokenPrompt(ae.email2fa, ae.sms2fa, ae.emailSent)
			if !ok {
				return err
			}
			switch strings.ToLower(token) {
			case "email":
				ApplyAuth("", true, false)
			case "sms":
				ApplyAuth("", false, true)
			default:
				ApplyAuth(token, false, false)
			}
		}
	}
}

// StopSocket closes the control socket and returns once its reader has
// ended, so the next StartSocketAs starts clean.
func StopSocket() {
	settings.closing.Store(true)

	settings.wsMu.Lock()
	ws := settings.WebSocket
	if ws != nil {
		ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(1000, "all done"))
		settings.WebSocket = nil
	}
	done, cancel := settings.readerDone, settings.cancelDial
	settings.readerDone, settings.cancelDial = nil, nil
	settings.wsMu.Unlock()
	// Not under wsMu, the reader may be waiting for it in send.
	if cancel != nil {
		cancel()
	}
	// The server's answering close ends the reader, the connection is only
	// cut if it takes long.
	if done != nil {
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ws != nil {
		ws.Close()
	}
	if done != nil {
		<-done
	}

	// The reader renews it, it's done now.
	if settings.RenewCookieTimer != nil {
		settings.RenewCookieTimer.Stop()
		settings.RenewCookieTimer = nil
	}
}

// sleepUnlessClosing waits for d, polling settings.closing so a shutdown
// requested mid-backoff (StopSocket) interrupts the wait promptly instead of
// after up to the full backoff duration.
func sleepUnlessClosing(d time.Duration) bool {
	const tick = 200 * time.Millisecond
	for remaining := d; remaining > 0; remaining -= tick {
		if settings.closing.Load() {
			return false
		}
		step := tick
		if remaining < step {
			step = remaining
		}
		time.Sleep(step)
	}
	return !settings.closing.Load()
}

// reconnectControlSocket redials the control socket with capped exponential
// backoff, printing progress so a network blip is visible on the terminal.
// It gives up (OnConnectionLost) after maxControlReconnectAttempts so a server that
// is permanently unreachable doesn't retry forever in silence.
func reconnectControlSocket(cause error, dial func() (*websocket.Conn, error)) (*websocket.Conn, bool) {
	OnStatus(fmt.Sprintf("Control connection lost: %v, reconnecting...", cause))
	OnControlState(false)

	backoff := time.Second
	for attempt := 1; attempt <= maxControlReconnectAttempts; attempt++ {
		if !sleepUnlessClosing(backoff) {
			return nil, false
		}

		conn, err := dial()
		if err == nil {
			settings.wsMu.Lock()
			if settings.closing.Load() { // stopped while dialing
				settings.wsMu.Unlock()
				conn.Close()
				return nil, false
			}
			settings.WebSocket = conn
			settings.wsMu.Unlock()
			OnStatus("Control connection restored")
			OnControlState(true)
			return conn, true
		}

		OnStatus(fmt.Sprintf("Reconnect attempt %d/%d failed: %v", attempt, maxControlReconnectAttempts, err))
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}

	settings.closing.Store(true)
	OnConnectionLost(errors.New("unable to restore connection to MeshCentral server, giving up"))
	return nil, false
}

func onServerWebSocket(conn *websocket.Conn, dial func() (*websocket.Conn, error)) {
	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			conn.Close()
			if settings.closing.Load() {
				return
			}
			if !settings.initialAuthDone {
				sendAuthError(fmt.Errorf("authentication failed: %w", err))
				return
			}
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				if settings.debug {
					fmt.Fprintln(os.Stderr, "Server closed connection")
				}
				settings.closing.Store(true)
				OnConnectionLost(fmt.Errorf("server closed the control connection: %w", err))
				return
			}

			newConn, ok := reconnectControlSocket(err, dial)
			if !ok {
				return
			}
			conn = newConn
			continue
		}

		var command map[string]interface{}
		if err := json.Unmarshal(message, &command); err != nil {
			fmt.Fprintln(os.Stderr, "Error parsing command:", err)
			continue
		}

		switch command["action"] {
		case "close":
			handleCloseCommand(command)
		case "serverinfo":
			handleServerInfoCommand(command)
			send([]byte(`{"action":"authcookie"}`))
		case "authcookie":
			// Clear the login deadline before releasing StartSocketAs.
			conn.SetReadDeadline(time.Time{})
			handleAuthCookieCommand(command)
		case "serverAuth":
			handleServerAuthCommand(command)
		case "twoFactorCookie":
			if c, _ := command["cookie"].(string); c != "" {
				ApplyAuth("cookie="+c, false, false)
				if err := settings.profile.SetTwoFactorCookie(c); err != nil && settings.debug {
					fmt.Fprintln(os.Stderr, "Unable to store 2FA cookie:", err)
				}
			}
			replied()
		case "createLoginToken":
			user, _ := command["tokenUser"].(string)
			pass, _ := command["tokenPass"].(string)
			if user == "" || pass == "" {
				// Disabled on the server or for this user. The renewed auth
				// cookie keeps this session going, the next one signs in again.
				OnStatus(fmt.Sprintf("Unable to create a login token (%v), the next login will need the browser again", command["result"]))
			} else if err := settings.profile.SetLoginToken(user, pass); err != nil {
				OnStatus(fmt.Sprintf("Unable to store the login token: %v", err))
			} else {
				// Reconnects use the token, the auth cookie expires.
				settings.Username, settings.Password, settings.AuthCookie = user, pass, ""
			}
			replied()
		case "userinfo":
			handleUserInfoCommand(command)
		case "meshes":
			handleMeshesCommand(command)
		case "nodes", "getNotes", "getsysinfo", "getnetworkinfo", "lastconnect", "wakedevices":
			handleReply(command)
		case "event":
			handleEventCommand(command)
		case "msg":
			handleMsgCommand(command)
		}
	}
}

// closeError explains why the server refused the control connection, from
// the cause and msg of its close command (webserver.js PerformWSSessionAuth).
func closeError(command map[string]interface{}) authError {
	cause, _ := command["cause"].(string)
	msg, _ := command["msg"].(string)
	switch cause {
	case "noauth":
		switch msg {
		case "tokenrequired":
			return authError{
				code:      "tokenrequired",
				message:   "login token required",
				email2fa:  getBool(command, "email2fa"),
				sms2fa:    getBool(command, "sms2fa"),
				emailSent: getBool(command, "email2fasent"),
			}
		case "badtlscert":
			return authError{code: "badtlscert", message: "invalid TLS certificate detected"}
		case "badargs":
			return authError{code: "badargs", message: "invalid protocol arguments"}
		case "nokey":
			return authError{code: "nokey", message: "the server requires a login key (loginKey) and the profile's is missing or wrong: " +
				"set it in the app's Edit profile dialog or with mcc profile key"}
		}
		return authError{code: "badcredentials", message: "invalid username/password"}
	case "notools":
		return authError{code: "notools", message: "this account isn't allowed to use tools such as this client: " +
			"an administrator can untick No Tools (MeshCmd/Router) in the account's permissions"}
	case "banned":
		return authError{code: "banned", message: "too many failed logins from this IP address, wait a few minutes and try again"}
	case "emailvalidation":
		return authError{code: "emailvalidation", message: "the account's email address isn't verified, sign in to the web UI to verify it"}
	case "expired":
		return authError{code: "expired", message: "the login session expired, log in again"}
	}
	return authError{code: cause, message: fmt.Sprintf("the server closed the connection (%s: %s)", cause, msg)}
}

func handleCloseCommand(command map[string]interface{}) {
	ae := closeError(command)
	if !settings.initialAuthDone {
		// Still inside StartSocket's connect loop - let it prompt for a
		// token or report the error and exit.
		sendAuthError(ae)
		return
	}

	// Refused on a reconnect (e.g. a one-time 2FA token was already consumed,
	// or credentials were revoked). Retrying with the same credentials would
	// just loop forever, so fail loudly instead.
	settings.closing.Store(true)
	OnConnectionLost(fmt.Errorf("lost authentication with MeshCentral server: %s", ae.message))
}

// replied releases StartSocketAs waiting for a twoFactorCookie or
// createLoginToken reply.
func replied() {
	settings.replyMu.Lock()
	defer settings.replyMu.Unlock()
	if settings.replyChan != nil {
		close(settings.replyChan)
		settings.replyChan = nil
	}
}

func handleAuthCookieCommand(command map[string]interface{}) {
	// A session logged in with an auth cookie reconnects with the renewed one,
	// the original expires after an hour.
	if settings.AuthCookie != "" {
		settings.AuthCookie = command["cookie"].(string)
	}
	if settings.ACookie == "" {
		settings.ACookie = command["cookie"].(string)
		settings.RCookie = command["rcookie"].(string)
		settings.RenewCookieTimer = time.AfterFunc(10*time.Minute, func() {
			send([]byte(`{"action":"authcookie"}`))
		})
		settings.initialAuthDone = true
		close(settings.WebChannel)
	} else {
		// Stop old timer before creating new one
		if settings.RenewCookieTimer != nil {
			settings.RenewCookieTimer.Stop()
		}
		settings.ACookie = command["cookie"].(string)
		settings.RCookie = command["rcookie"].(string)
		settings.RenewCookieTimer = time.AfterFunc(10*time.Minute, func() {
			send([]byte(`{"action":"authcookie"}`))
		})
	}
}

func handleServerAuthCommand(command map[string]interface{}) {
	settings.ServerID = ""
	settings.ServerHttpsHash = settings.MeshServerTlsHash
	settings.MeshServerTlsHash = ""

	xtoken := ""
	if settings.EmailToken {
		xtoken = "**email**"
	} else if settings.SMSToken {
		xtoken = "**sms**"
	} else if settings.Token != "" {
		xtoken = settings.Token
	}

	auth := ""
	if settings.AuthCookie != "" {
		auth = fmt.Sprintf(`{"action":"userAuth","auth":%q`, settings.AuthCookie)
		if xtoken != "" {
			auth += fmt.Sprintf(`,"token":"%s"`, xtoken)
		}
		auth += "}"
	} else {
		auth = fmt.Sprintf(`{"action":"userAuth","username":"%s","password":"%s"`,
			base64.StdEncoding.EncodeToString([]byte(settings.Username)),
			base64.StdEncoding.EncodeToString([]byte(settings.Password)))
		if xtoken != "" {
			auth += fmt.Sprintf(`,"token":"%s"`, xtoken)
		}
		auth += "}"
	}

	send([]byte(auth))
}

func sendAuthError(err error) {
	if settings.AuthErrChannel == nil {
		return
	}
	select {
	case settings.AuthErrChannel <- err:
	default:
	}
}

func getBool(command map[string]interface{}, key string) bool {
	val, ok := command[key]
	if !ok {
		return false
	}
	b, ok := val.(bool)
	return ok && b
}

func openConsole() (*os.File, error) {
	if runtime.GOOS == "windows" {
		return os.OpenFile("CONIN$", os.O_RDWR, 0)
	}
	return os.OpenFile("/dev/tty", os.O_RDWR, 0)
}

func promptForToken(email2fa, sms2fa, emailSent bool) (string, bool) {
	if emailSent {
		pterm.Info.Println("Login token email sent.")
	}
	if email2fa && sms2fa {
		pterm.Warning.Println("2FA required. Enter a token or type 'email'/'sms' to request one.")
	} else if sms2fa {
		pterm.Warning.Println("2FA required. Enter a token or type 'sms' to request one.")
	} else if email2fa {
		pterm.Warning.Println("2FA required. Enter a token or type 'email' to request one.")
	} else {
		pterm.Warning.Println("2FA required.")
	}

	console, err := openConsole()
	if err != nil {
		fmt.Fprintf(os.Stderr, "2FA required but no console available (%v). Use --token flag.\n", err)
		return "", false
	}
	defer console.Close()

	for {
		fmt.Fprint(console, "Enter 2FA token: ")
		tokenBytes, err := term.ReadPassword(int(console.Fd()))
		fmt.Fprintln(console)
		if err != nil || len(tokenBytes) == 0 {
			fmt.Fprintln(console, "No token entered, aborting.")
			return "", false
		}
		token := strings.TrimSpace(string(tokenBytes))

		switch strings.ToLower(token) {
		case "email":
			if !email2fa {
				fmt.Fprintln(console, "Email token not available for this account.")
				continue
			}
		case "sms":
			if !sms2fa {
				fmt.Fprintln(console, "SMS token not available for this account.")
				continue
			}
		}
		return token, true
	}
}

// ParseRouterLink returns the server (host and domain path, as in a profile),
// auth cookie and login key ("" without one) of the link behind the web UI's
// "Launch MeshCentral Router" button:
// mcrouter://host[:port]/[domain/]control.ashx?c=<cookie>&t=<tls hash>[&key=<login key>].
func ParseRouterLink(link string) (server, cookie, key string, err error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "mcrouter" || u.Host == "" || u.Query().Get("c") == "" {
		return "", "", "", errors.New("not a MeshCentral Router link (mcrouter://...)")
	}
	return u.Host + strings.TrimSuffix(strings.TrimSuffix(u.Path, "control.ashx"), "/"), u.Query().Get("c"), u.Query().Get("key"), nil
}

// webURL is the web UI's address on server, with the login key if there's one.
func webURL(server, key string) *url.URL {
	host, path, _ := strings.Cut(strings.TrimSuffix(server, "/"), "/")
	u := &url.URL{Scheme: "https", Host: host, Path: "/"}
	if path != "" {
		u.Path += path + "/"
	}
	if key != "" {
		u.RawQuery = url.Values{"key": {key}}.Encode()
	}
	return u
}

// SameServer reports whether two profile server strings name the same host,
// ignoring case, the default port and a trailing slash.
func SameServer(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimSuffix(strings.ToLower(s), "/")
		host, path, _ := strings.Cut(s, "/")
		return strings.TrimSuffix(host, ":443") + "/" + path
	}
	return norm(a) == norm(b)
}

func promptSSO(server string) error {
	link, ok := SSOPrompt(server, webURL(server, settings.LoginKey))
	if !ok {
		return errors.New("single sign-on cancelled")
	}
	linkServer, cookie, key, err := ParseRouterLink(link)
	if err != nil {
		return err
	}
	if !SameServer(linkServer, server) {
		return fmt.Errorf("the Router link is for %s, the profile's server is %s", linkServer, server)
	}
	settings.AuthCookie = cookie
	// Stored by StartSocketAs once the server takes it, any web page can open
	// a Router link with a wrong one.
	if key != "" {
		settings.LoginKey = key
	}
	return nil
}

// promptForSSOLink opens the server's web UI in the browser and reads the
// Router link the user copies from it.
func promptForSSOLink(server string, web *url.URL) (string, bool) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", web.String())
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", web.String())
	default:
		cmd = exec.Command("xdg-open", web.String())
	}
	cmd.Start()

	pterm.Info.Printfln("Single sign-on: sign in at %s (opened in your browser), click Router "+
		"on the devices page and copy the link of the Launch MeshCentral Router button.", webURL(server, ""))
	if web.RawQuery != "" { // not printed, it would stay in scrollback
		pterm.Info.Println("Opening that address yourself? Add ?key= and the profile's login key.")
	}
	console, err := openConsole()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Single sign-on needs a console (%v).\n", err)
		return "", false
	}
	defer console.Close()
	// Not echoed, the link holds a login cookie that would stay in scrollback.
	fmt.Fprint(console, "Router link (hidden): ")
	b, _ := term.ReadPassword(int(console.Fd()))
	fmt.Fprintln(console)
	line := strings.TrimSpace(string(b))
	return line, line != ""
}
