package meshcentral

import (
	"cmp"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// RouterLink is a mcrouter:// link of the web UI: a login to its server and,
// from a device's page, what to open there.
type RouterLink struct {
	Server string // host and domain path, as in a profile
	Cookie string // logs in for an hour, from the browser's address only
	Key    string // the server's URL login key, "" without one

	NodeID     string // "" for the "Launch MeshCentral Router" button
	App        string // what it opens, see linkApp
	RemotePort int
	Target     string // a host the device reaches, "" for the device itself
	LocalPort  int    // 0 for any
	UDP        bool
}

// ParseRouterLink reads mcrouter://host[:port]/[domain/]control.ashx?c=<cookie>
// &t=<tls hash>[&key=<login key>], from a device's page followed by
// &nodeid=&protocol=&remoteport=&localport=&remoteip=&appid=. What else the
// web UI adds is for MeshCentral Router: name (the device group's), l
// (language), autoexit, and local, which the device list says too. t would
// accept that certificate; any page can write a link, so it's not used.
func ParseRouterLink(link string) (RouterLink, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "mcrouter" || u.Host == "" || u.Query().Get("c") == "" {
		return RouterLink{}, errors.New("not a MeshCentral Router link (mcrouter://...)")
	}
	q := u.Query()
	l := RouterLink{
		Server: u.Host + strings.TrimSuffix(strings.TrimSuffix(u.Path, "control.ashx"), "/"),
		Cookie: q.Get("c"), Key: q.Get("key"),
		NodeID: q.Get("nodeid"),
	}
	if l.NodeID == "" {
		return l, nil
	}
	l.App, l.Target, l.UDP = linkApp(q.Get("appid")), q.Get("remoteip"), q.Get("protocol") == "2"
	if IsRoute(l.App) {
		var ok bool
		if l.RemotePort, ok = parsePort(q.Get("remoteport")); !ok || l.RemotePort == 0 {
			return RouterLink{}, errors.New("the Router link has no valid remote port")
		}
		if l.LocalPort, ok = parsePort(cmp.Or(q.Get("localport"), "0")); !ok {
			return RouterLink{}, errors.New("the Router link has no valid local port")
		}
	}
	return l, nil
}

func parsePort(s string) (int, bool) {
	n, err := strconv.ParseUint(s, 10, 16)
	return int(n), err == nil
}

// What a link opens. Other values are the name of an application the user
// set up, "custom" when the link doesn't say which.
const (
	AppHTTP    = "http"
	AppHTTPS   = "https"
	AppRDP     = "rdp"
	AppSSH     = "ssh"
	AppSCP     = "scp"
	AppDesktop = "mcrdesktop"
	AppFiles   = "mcrfiles"
	AppCustom  = "custom"
)

// IsRoute says whether a link that opens app forwards a port, rather than
// opening the desktop or files.
func IsRoute(app string) bool { return app != AppDesktop && app != AppFiles }

// linkApp reads a link's appid or a server link's protocol: MeshCentral
// Router's number for an application, or its name.
func linkApp(s string) string {
	apps := []string{AppCustom, AppHTTP, AppHTTPS, AppRDP, AppSSH, AppSCP, AppDesktop, AppFiles}
	if s == "" {
		return AppCustom
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n < 0 || n >= len(apps) {
			return AppCustom
		}
		return apps[n]
	}
	return strings.ToLower(s)
}

// ServerLink is a link the server's administrator set up for devices, in
// deviceMeshRouterLinks.extralinks of its config.json.
type ServerLink struct {
	Name       string
	App        string // see linkApp
	RemotePort int
	Target     string // "" for the device itself
	LocalPort  int    // 0 for any
	filter     []string
	filtered   bool
}

// parseServerLinks reads serverinfo's devicemeshrouterlinks, skipping links
// that can't open anything.
func parseServerLinks(v interface{}) []ServerLink {
	var links []ServerLink
	port := func(v interface{}) (int, bool) {
		if v == nil {
			return 0, true
		}
		return parsePort(str(v))
	}
	for _, x := range list(obj(v)["extralinks"]) {
		m := obj(x)
		l := ServerLink{Name: str(m["name"]), App: linkApp(str(m["protocol"])), Target: str(m["ip"])}
		var ok, lok bool
		l.RemotePort, ok = port(m["port"])
		l.LocalPort, lok = port(m["localport"])
		if l.Name == "" || !ok || !lok || l.RemotePort == 0 && IsRoute(l.App) {
			continue
		}
		if f, ok := m["filter"]; ok && f != nil {
			l.filter, l.filtered = strs(f), true
		}
		links = append(links, l)
	}
	return links
}

// For says whether the link is for d, by its device group, ID or tags, as
// the web UI picks them. Desktop and files need an agent.
func (l ServerLink) For(d Device) bool {
	if d.Local && !IsRoute(l.App) {
		return false
	}
	return !l.filtered || slices.ContainsFunc(l.filter, func(f string) bool {
		tag, ok := strings.CutPrefix(f, "tag:")
		return f == d.MeshID || f == d.Id || ok && slices.Contains(d.Tags, tag)
	})
}

// ServerLinks are the server's links for d, in its order.
func ServerLinks(d Device) []ServerLink {
	settings.deviceMu.Lock()
	links := settings.serverLinks
	settings.deviceMu.Unlock()
	return slices.DeleteFunc(slices.Clone(links), func(l ServerLink) bool { return !l.For(d) })
}

// ServerAddress is the server as its Router links name it, in the form of a
// profile's Server, which may name it by another host. "" until it said.
func ServerAddress() string {
	settings.deviceMu.Lock()
	known := settings.serverInfo.name != ""
	settings.deviceMu.Unlock()
	if !known {
		return ""
	}
	return strings.Trim(strings.TrimPrefix(NewAgentInstall(Group{}).link, "https://"), "/")
}
