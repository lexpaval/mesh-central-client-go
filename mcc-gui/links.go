package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	qt "github.com/mappu/miqt/qt6"

	"github.com/lexpaval/mesh-central-client-go/internal/config"
	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// What can be opened on a device through a route: the built-in presets, the
// user's, and the links the server's administrator set up (extralinks). The
// web UI's own links to a device (mcrouter://, see sso.go) end up here too.

// routeChoice is a route offered for a device.
type routeChoice struct {
	routePreset
	app       string // what it opens with, see opener
	localPort int    // 0 for any
	builtin   bool
	server    bool // the server's link
}

// key tells the choice apart from the others in the "routePreset" pref.
func (c routeChoice) key() string {
	return strings.TrimSpace(portLabel(c.Port, c.UDP) + " " + c.app)
}

// sshPreset is also what the SSH double-click action opens.
var sshPreset = routeChoice{routePreset: routePreset{Name: "SSH", Port: 22}, app: meshcentral.AppSSH}

// presets are the built-in choices, on the ports a device has unless the web
// UI set others.
var presets = []routeChoice{
	sshPreset,
	{routePreset: routePreset{Name: "SFTP", Port: 22}, app: meshcentral.AppSCP},
	{routePreset: routePreset{Name: "RDP", Port: 3389}, app: meshcentral.AppRDP},
	{routePreset: routePreset{Name: "HTTP", Port: 80}, app: meshcentral.AppHTTP},
	{routePreset: routePreset{Name: "HTTPS", Port: 443}, app: meshcentral.AppHTTPS},
	{routePreset: routePreset{Name: "Cockpit", Port: 9090}, app: meshcentral.AppHTTPS},
	{routePreset: routePreset{Name: "VNC", Port: 5900}, app: appVNC},
}

const appVNC = "vnc"

// on is the built-in choice on d's port for it.
func (c routeChoice) on(d meshcentral.Device) routeChoice {
	port := 0
	switch c.Name {
	case "SSH", "SFTP":
		port = d.Ports.SSH
	case "RDP":
		port = d.Ports.RDP
	case "VNC":
		port = d.Ports.VNC
	case "HTTP":
		port = d.Ports.HTTP
	case "HTTPS":
		port = d.Ports.HTTPS
	}
	c.Port, c.builtin = cmp.Or(port, c.Port), true
	c.app = routeApp(c.Port, c.app)
	return c
}

// choicesFor are the routes Add route offers for d: the built-in ones, the
// user's from Settings, then the server's.
func choicesFor(d meshcentral.Device) []routeChoice {
	var choices []routeChoice
	for _, c := range presets {
		choices = append(choices, c.on(d))
	}
	for _, p := range customPresets() {
		if d.Local && (p.Target != "" || p.UDP && d.Relay == "") { // see meshcentral.Route
			continue
		}
		choices = append(choices, routeChoice{routePreset: p})
	}
	for _, l := range meshcentral.ServerLinks(d) {
		if !meshcentral.IsRoute(l.App) {
			continue
		}
		c := routeChoice{routePreset: routePreset{Name: l.Name, Port: l.RemotePort, Target: linkTarget(d, l.Target)},
			app: routeApp(l.RemotePort, l.App), localPort: l.LocalPort, server: true}
		if !slices.ContainsFunc(choices, func(o routeChoice) bool {
			return o.Port == c.Port && o.Target == c.Target && o.app == c.app && !o.UDP && c.localPort == 0 && strings.EqualFold(o.Name, c.Name)
		}) {
			choices = append(choices, c)
		}
	}
	return choices
}

// linkTarget is a link's target host as a route to d takes it. The server
// ignores the one of a device without an agent, it has no others behind it.
func linkTarget(d meshcentral.Device, host string) string {
	if d.Local || host == "127.0.0.1" {
		return ""
	}
	return host
}

// portApp is what a TCP port's service opens with, "" for the browser over
// HTTP when nothing tells.
func portApp(port int) string {
	switch port {
	case 22:
		return meshcentral.AppSSH
	case 3389:
		return meshcentral.AppRDP
	case 80, 8080:
		return meshcentral.AppHTTP
	case 443, 8443, 9090: // Cockpit serves TLS on 9090
		return meshcentral.AppHTTPS
	case 5900:
		return appVNC
	}
	return ""
}

// routeApp is app as a route to port keeps it, "" where the port says it
// already: the user's preset for the port then opens it.
func routeApp(port int, app string) string {
	if app == portApp(port) {
		return ""
	}
	return app
}

// opener says how a route opens. app is what a link or a built-in preset
// asks for; "" goes by the port, the user's preset for it or the service
// usual there. An app this one doesn't know is a preset's name.
func opener(port int, udp bool, app string) routePreset {
	own, ok := presetFor(port, udp)
	if ok = ok && opensWith(own.Open, udp); ok && (app == "" || app == meshcentral.AppCustom) {
		return own
	}
	if app == "" && !udp {
		if app = portApp(port); app == "" {
			return routePreset{} // the browser, Copy gives the address alone
		}
	}
	switch app {
	case meshcentral.AppHTTP, meshcentral.AppHTTPS, meshcentral.AppSSH, meshcentral.AppRDP:
		if !udp {
			return routePreset{Open: app}
		}
	}
	for _, p := range customPresets() {
		if app != "" && strings.EqualFold(p.Name, app) && opensWith(p.Open, udp) {
			return p
		}
	}
	if !udp {
		switch app {
		case meshcentral.AppSCP, "sftp":
			return routePreset{Open: "sftp"}
		case appVNC, "ftp", "telnet", "smb":
			return routePreset{Open: "link", Scheme: app}
		}
	}
	return routePreset{Open: "none"}
}

func (ar *activeRoute) opener() routePreset {
	return opener(ar.route.RemotePort, ar.route.UDP, ar.app)
}

// asksUser says whether a client logs in with an SSH user.
func asksUser(open string) bool { return open == "ssh" || open == "sftp" }

// routeService names a route's service and picks its icon: by the server's
// link it's for, what it opens with, or its port.
func routeService(nodeID, target string, port int, udp bool, app string) (name, icon string) {
	if _, own := presetFor(port, udp); own && app == "" {
		return service(port, udp)
	}
	open := opener(port, udp, app)
	if i, ok := deviceIdx[nodeID]; ok && !udp {
		d := devices[i]
		for _, l := range meshcentral.ServerLinks(d) {
			if meshcentral.IsRoute(l.App) && l.RemotePort == port && linkTarget(d, l.Target) == target && routeApp(port, l.App) == app {
				return l.Name, openIcon(open.Open)
			}
		}
	}
	name, icon = service(port, udp)
	switch app {
	case "", meshcentral.AppCustom:
		return name, icon
	case meshcentral.AppSCP:
		name = "SFTP"
	case meshcentral.AppHTTP, meshcentral.AppHTTPS, meshcentral.AppSSH, meshcentral.AppRDP, appVNC:
		name = strings.ToUpper(app)
	default:
		name = cmp.Or(open.Name, app)
	}
	return name, openIcon(open.Open)
}

// openIcon is the icon of the client a route opens with.
func openIcon(open string) string {
	if i := slices.IndexFunc(openKinds, func(c choice) bool { return c.value == open }); i >= 0 && open != "none" {
		return openKinds[i].icon
	}
	return "network-wired"
}

// startChoice starts the route c offers on d and opens it.
func startChoice(d meshcentral.Device, c routeChoice) {
	r := &meshcentral.Route{NodeID: d.Id, Target: c.Target, LocalPort: c.localPort, RemotePort: c.Port, UDP: c.UDP}
	if c.server {
		openLinked(d, r, c.app, false)
		return
	}
	ar := &activeRoute{route: r, device: deviceName(d), app: c.app}
	if asksUser(ar.opener().Open) {
		ar.user = lastSSHUser(d.Id)
	}
	useRoute(ar, true)
	tabs.SetCurrentWidget(routesTab)
}

// openLinked starts a link's route on d and opens it. The first SSH or SFTP
// login to a place asks for the user, Recent knows it from then on. The route
// isn't reopened at the next connect, the link is there for that. ask is for
// a link from outside the app: what it opens for the first time needs a yes.
func openLinked(d meshcentral.Device, r *meshcentral.Route, app string, ask bool) {
	ar := &activeRoute{route: r, device: deviceName(d), app: app, temp: true}
	id := session.id
	start := func() {
		if session.id != id { // disconnected while a dialog was open
			return
		}
		useRoute(ar, true)
		tabs.SetCurrentWidget(routesTab)
	}
	name, _ := routeService(r.NodeID, r.Target, r.RemotePort, r.UDP, app)
	to := ar.device
	if r.Target != "" {
		to = r.Target + " through " + ar.device
	}
	login := lastLogin(d.Id, func(a *recentAction) bool { return a.Target == r.Target })
	if login != nil {
		ar.user = login.User
	}
	if !asksUser(ar.opener().Open) || login != nil {
		if !ask || knownLink(d, r, app) {
			start()
			return
		}
		on := ""
		if r.LocalPort != 0 {
			on = fmt.Sprintf(" on local port %d", r.LocalPort)
		}
		confirm("Router link", fmt.Sprintf("Open %s to %s?\n\nA link asks for it, from your browser or another app. It starts a route to port %s%s with your login to the server.",
			name, to, portLabel(r.RemotePort, r.UDP), on), start)
		return
	}
	f := newForm(name+" to "+to, "Connect")
	user := f.entry("User", "", "your local user", sshUserValid)
	f.show(320, func() {
		ar.user = strings.TrimSpace(user.Text())
		start()
	})
}

// knownLink says whether a link's route is one of the server's own links for
// d, or was used before. Any web page can open a link, and it goes by the
// session's login, not the one in the link.
func knownLink(d meshcentral.Device, r *meshcentral.Route, app string) bool {
	return slices.ContainsFunc(meshcentral.ServerLinks(d), func(l meshcentral.ServerLink) bool {
		return !r.UDP && l.RemotePort == r.RemotePort && l.LocalPort == r.LocalPort && linkTarget(d, l.Target) == r.Target && routeApp(l.RemotePort, l.App) == app
	}) || slices.ContainsFunc(recent, func(a *recentAction) bool {
		return a.Kind == "route" && a.NodeID == r.NodeID && a.RemotePort == r.RemotePort && a.LocalPort == r.LocalPort && a.Target == r.Target && a.UDP == r.UDP && a.App == app
	})
}

// deviceLink is an entry of a device's Open menu and quick actions.
type deviceLink struct {
	name, icon, detail string
	server             bool
	run                func()
}

// deviceLinks are what Open offers for d: the server's links, then a route
// for each preset, but for the built-in ones the user's replace.
func deviceLinks(d meshcentral.Device) []deviceLink {
	var links, own []deviceLink
	for _, l := range meshcentral.ServerLinks(d) {
		switch l.App {
		case meshcentral.AppDesktop:
			links = append(links, deviceLink{l.Name, "display", "the server's link to the desktop", true, func() { openDesktop(d, consent{}) }})
		case meshcentral.AppFiles:
			links = append(links, deviceLink{l.Name, "folder", "the server's link to the files", true, func() { openFilesTab(d, consent{}) }})
		}
	}
	for _, c := range choicesFor(d) {
		if _, ok := presetFor(c.Port, c.UDP); ok && c.builtin && c.app != meshcentral.AppSCP {
			continue
		}
		_, ic := routeService(d.Id, c.Target, c.Port, c.UDP, c.app)
		detail := "port " + portLabel(c.Port, c.UDP)
		if c.Target != "" {
			detail = c.Target + ":" + portLabel(c.Port, c.UDP)
		}
		if opener(c.Port, c.UDP, c.app).Open == "none" {
			detail += ", starts it"
		} else {
			detail += ", starts and opens it"
		}
		l := deviceLink{c.Name, ic, detail, c.server, func() { startChoice(d, c) }}
		if c.server {
			links = append(links, l)
		} else {
			own = append(own, l)
		}
	}
	return append(links, own...)
}

// openMenu adds d's Open menu to m.
func openMenu(m *qt.QMenu, d meshcentral.Device) {
	sub := m.AddMenu2(icon("arrow-up-right-from-square"), "Open")
	links := deviceLinks(d)
	for i, l := range links {
		if i > 0 && links[i-1].server && !l.server {
			sub.AddSeparator()
		}
		sub.AddAction2(icon(l.icon), strings.ReplaceAll(l.name, "&", "&&")).OnTriggered(l.run)
	}
}

// openDeviceLink opens what a Router link names on its device, once the
// device list is there.
func openDeviceLink(l meshcentral.RouterLink) {
	i, ok := deviceIdx[l.NodeID]
	if !ok {
		showInfo("Device not found", "The link's device isn't in this server's device list.")
		return
	}
	d, target := devices[i], l.Target
	// The web UI links to a device without an agent as a host behind its relay.
	if j := slices.IndexFunc(devices, func(x meshcentral.Device) bool {
		return target != "" && x.Local && x.Relay == d.Id && x.Host == target
	}); j >= 0 {
		d = devices[j]
	}
	switch l.App {
	case meshcentral.AppDesktop:
		openDesktop(d, consent{})
	case meshcentral.AppFiles:
		openFilesTab(d, consent{})
	default:
		openLinked(d, &meshcentral.Route{NodeID: d.Id, Target: linkTarget(d, target), LocalPort: l.LocalPort, RemotePort: l.RemotePort, UDP: l.UDP},
			routeApp(l.RemotePort, l.App), true)
	}
}

// onServer says whether profile p logs in to the server a Router link names.
// Links have the server's own name for itself, the profile may have another
// (an alias, its IP), so the name is remembered on connecting.
func onServer(p config.Profile, server string) bool {
	if meshcentral.SameServer(p.Server, server) {
		return true
	}
	known, ok := strings.CutPrefix(profilePref(p.Name, "serverAddress"), p.Server+" ")
	return ok && meshcentral.SameServer(known, server)
}

// rememberServer keeps the name the connected server has for itself, if
// it's not the profile's.
func rememberServer() {
	p, ok := config.GetProfile(session.profile)
	name := meshcentral.ServerAddress()
	if !ok || name == "" {
		return
	}
	v := ""
	if !meshcentral.SameServer(p.Server, name) {
		v = p.Server + " " + name
	}
	setProfilePref(p.Name, "serverAddress", v)
}
