package meshcentral

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Adding a device installs the mesh agent, built by the server for a device
// group: what the web UI's Add Agent dialog offers, its downloads, install
// command and mobile QR code made the same way.

// Group is a device group.
type Group struct {
	ID   string // mesh//…
	Name string
	Type int // 1 Intel AMT only, 2 mesh agent, 3 local, 4 IP-KVM
}

// GroupAgent is the type of the groups agents can be added to.
const GroupAgent = 2

// GroupLocal is the type of the groups of devices without an agent, which
// the server reaches itself or through a relay device's agent.
const GroupLocal = 3

// serverInfo is what the server's serverinfo says that agent installs use.
type serverInfo struct {
	name          string // its DNS name, the certificate's
	port          int
	features      int64
	agentCertHash string
	magentURL     string // mc://name[:port][/domain], the mobile agent's
	domain        string // the domain's URL path, "" for the default one
}

// Server features (serverinfo.features) the installs depend on.
const (
	featureLANOnly        = 0x2
	featureAgentNoProxy   = 0x2000
	featureUntrustedCert  = 0x80000000
	agentDownloadTimeout  = 30 * time.Second // to the response, the body takes what it takes
	defaultAgentFile      = "meshagent"
	defaultHTTPSPort      = 443
	agentDownloadMaxBytes = 1 << 30
)

func handleServerInfoCommand(command map[string]interface{}) {
	si, _ := command["serverinfo"].(map[string]interface{})
	str := func(k string) string { s, _ := si[k].(string); return s }
	num := func(k string) int64 { n, _ := si[k].(float64); return int64(n) }
	info := serverInfo{name: str("name"), port: int(num("port")), features: num("features"),
		agentCertHash: str("agentCertHash"), magentURL: str("magenturl"), domain: str("domainsuffix")}
	settings.deviceMu.Lock()
	settings.serverInfo, settings.serverLinks = info, parseServerLinks(si["devicemeshrouterlinks"])
	settings.deviceMu.Unlock()
}

// QueryGroups lists the device groups the user can see.
func QueryGroups() ([]Group, error) {
	devicesMu.Lock()
	defer devicesMu.Unlock()
	ready := make(chan struct{})
	settings.deviceMu.Lock()
	settings.groupChan = ready
	settings.deviceMu.Unlock()
	defer func() {
		settings.deviceMu.Lock()
		settings.groupChan = nil
		settings.deviceMu.Unlock()
	}()
	if err := send([]byte(`{"action":"meshes"}`)); err != nil {
		return nil, fmt.Errorf("unable to request the device groups: %w", err)
	}
	select {
	case <-ready:
	case <-time.After(deviceQueryTimeout):
		return nil, errors.New("timed out waiting for the device groups")
	}
	settings.deviceMu.Lock()
	defer settings.deviceMu.Unlock()
	return slices.Clone(settings.groupList), nil
}

// KnownGroups is the device groups the latest device list or QueryGroups
// had.
func KnownGroups() []Group {
	settings.deviceMu.Lock()
	defer settings.deviceMu.Unlock()
	return slices.Clone(settings.groupList)
}

// AgentFile is a file the server builds for a group, Path relative to the
// server's domain URL.
type AgentFile struct {
	Name string // "Windows x86-64 (.exe)"
	Path string // "meshagents?id=4&meshid=…"
}

// Install types of the agent (installflags).
const (
	InstallBoth        = 0 // background service and interactive
	InstallInteractive = 1
	InstallBackground  = 2
)

// Assistant connection modes (ac).
const (
	AssistantTrayOnRequest = 0
	AssistantTrayAlways    = 1
	AssistantAppOnRequest  = 2
	AssistantAppAlways     = 3
	AssistantTrayMonitor   = 4 // watches the background agent, no server of its own
)

// AgentInstall makes a group's agent downloads, links and commands.
type AgentInstall struct {
	Group Group
	info  serverInfo
	fetch string // https://server/[domain/] as the profile reaches it
	link  string // https://name[:port]/[domain/] as the web UI shows it
	key   string // the server's URL login key, "" without one
}

// NewAgentInstall is g's installs on the server signed in to.
func NewAgentInstall(g Group) AgentInstall {
	settings.deviceMu.Lock()
	info := settings.serverInfo
	settings.deviceMu.Unlock()
	a := newAgentInstall(g, info, settings.ServerURL)
	a.key = settings.LoginKey
	return a
}

func newAgentInstall(g Group, info serverInfo, serverURL string) AgentInstall {
	fetch := strings.TrimSuffix(strings.Replace(serverURL, "wss://", "https://", 1), "meshrelay.ashx")
	// The web UI uses the server's name, the one agents check the
	// certificate of, unless it has none or is LAN only: then the address
	// it was opened at.
	host := info.name
	if !strings.Contains(host, ".") || info.features&featureLANOnly != 0 {
		if u, err := url.Parse(fetch); err == nil {
			host = u.Hostname()
		}
	}
	if strings.Contains(host, ":") { // IPv6
		host = "[" + host + "]"
	}
	if info.port != 0 && info.port != defaultHTTPSPort {
		host += ":" + strconv.Itoa(info.port)
	}
	link := "https://" + host + "/"
	if info.domain != "" {
		link += info.domain + "/"
	}
	return AgentInstall{Group: g, info: info, fetch: fetch, link: link}
}

// meshID is the group's ID as agent URLs take it, without "mesh/domain/".
func (a AgentInstall) meshID() string {
	if p := strings.SplitN(a.Group.ID, "/", 3); len(p) == 3 {
		return p[2]
	}
	return a.Group.ID
}

func (a AgentInstall) file(name, path string) AgentFile {
	return AgentFile{Name: name, Path: path + "&meshid=" + url.QueryEscape(a.meshID())}
}

// keyed adds the login key to path. Only the install script and the single
// binary agent need it, links to the others go out without the secret.
func (a AgentInstall) keyed(path string) string {
	if a.key == "" {
		return path
	}
	return path + "&key=" + url.QueryEscape(a.key)
}

// Windows is the Windows agents, installing as flags says.
func (a AgentInstall) Windows(flags int) []AgentFile {
	var files []AgentFile
	for _, w := range []struct {
		name string
		id   int
	}{{"Windows x86-64 (.exe)", 4}, {"Windows x86-32 (.exe)", 3}, {"Windows ARM-64 (.exe)", 43}} {
		f := a.file(w.name, "meshagents?id="+strconv.Itoa(w.id))
		f.Path += "&installflags=" + strconv.Itoa(flags)
		files = append(files, f)
	}
	return files
}

// MacOS is the macOS agent installers.
func (a AgentInstall) MacOS() []AgentFile {
	return []AgentFile{
		a.file("macOS Universal", "meshosxagent?id=10005"),
		a.file("macOS ARM-64", "meshosxagent?id=29"),
		a.file("macOS x86-64", "meshosxagent?id=16"),
	}
}

// BinaryPlatform is a system single binary agents are built for, ID the
// server's agent ID.
type BinaryPlatform struct {
	Key  string // the CLI's name for it
	Name string
	ID   int
}

// BinaryPlatforms are the web UI's, in its order. Servers often lack some
// of their agents, which then fail to download.
var BinaryPlatforms = []BinaryPlatform{
	{"linux-x64", "Linux x86-64", 6},
	{"linux-x86", "Linux x86-32", 5},
	{"macos-universal", "macOS Universal", 10005},
	{"linux-armhf", "Linux ARM-HF, Raspberry Pi", 25},
	{"linux-arm64hf", "Linux ARM64-HF", 26},
	{"openwrt-mips24kc", "Linux MIPS24KC (OpenWRT)", 28},
	{"freebsd-x64", "FreeBSD x86-64", 30},
	{"linux-arm64", "Linux ARM 64-bit", 32},
	{"openwrt-x64", "OpenWRT x86-64", 36},
	{"openbsd-x64", "OpenBSD x86-64", 37},
	{"openwrt-mipsel24kc", "Linux MIPSEL24KC (OpenWRT)", 40},
	{"openwrt-armada", "ARMADA/Cortex-A53/MUSL (OpenWRT)", 41},
	{"linux-riscv64", "Linux RISC-V 64-bit", 45},
	{"macos-x64", "macOS x86-64", 16},
	{"macos-arm64", "macOS ARM-64", 29},
}

// Binary is the single binary agent for p, the group's settings built in,
// installing as flags says.
func (a AgentInstall) Binary(p BinaryPlatform, flags int) AgentFile {
	return AgentFile{Name: p.Name + " (meshagent)", Path: a.keyed("meshagents?id=" + url.QueryEscape(a.meshID()) +
		"&installflags=" + strconv.Itoa(flags) + "&meshinstall=" + strconv.Itoa(p.ID))}
}

// BinaryCommand downloads the single binary agent f on the device.
func (a AgentInstall) BinaryCommand(f AgentFile) string {
	s := "wget -O meshagent"
	if a.info.features&featureUntrustedCert != 0 {
		s += " --no-check-certificate"
	}
	return s + ` "` + a.Link(f) + `"`
}

// BinaryInstructions are how the single binary agent runs.
const BinaryInstructions = `It's for systems with a graphical desktop. Make it executable with "chmod +x meshagent", then run it. ` +
	`On macOS, first take it out of quarantine with "xattr -r -d com.apple.quarantine meshagent".`

// MacOSUninstall is the package whose Uninstall.command removes the agent.
func (a AgentInstall) MacOSUninstall() AgentFile {
	return a.file("macOS Universal (.zip)", "meshosxagent?id=10005")
}

// Assistant is MeshCentral Assistant for Windows, connecting as ac says.
func (a AgentInstall) Assistant(ac int) AgentFile {
	f := a.file("MeshCentral Assistant (.exe)", "meshagents?id=10006")
	f.Path += "&ac=" + strconv.Itoa(ac)
	return f
}

// APK is the Android agent, which joins the group by scanning MobileCode.
func (a AgentInstall) APK() AgentFile { return a.file("Android (.apk)", "meshagents?id=14") }

// Mobile tells whether the server takes mobile agents, it doesn't in LAN
// only mode.
func (a AgentInstall) Mobile() bool {
	return a.info.features&featureLANOnly == 0 && a.info.magentURL != "" && a.info.agentCertHash != ""
}

// MobileCode is what the mobile agent's QR code holds: the server, its
// agent certificate's hash and the group.
func (a AgentInstall) MobileCode() string {
	return a.info.magentURL + "," + a.info.agentCertHash + "," + a.meshID()
}

// Link is f's URL to send to whoever installs it.
func (a AgentInstall) Link(f AgentFile) string { return a.link + f.Path }

// LinuxCommand is the command that installs, or removes, the agent on
// Linux and BSD, as root.
func (a AgentInstall) LinuxCommand(uninstall bool) string {
	script := a.link + a.keyed("meshagents?script=1")
	server := strings.TrimSuffix(a.link, "/")
	wget := func(proxy bool) string {
		s := `wget "` + script + `"`
		if !proxy {
			s += " --no-proxy"
		}
		if a.info.features&featureUntrustedCert != 0 {
			s += " --no-check-certificate"
		}
		return s + " -O ./meshinstall.sh"
	}
	fetch := "(" + wget(true) + " || " + wget(false) + ")"
	if a.info.features&featureAgentNoProxy != 0 { // agents are to skip proxies
		fetch = wget(false)
	}
	args := server + " '" + a.meshID() + "'"
	if uninstall {
		args = "uninstall " + args
	}
	return fetch + " && chmod 755 ./meshinstall.sh && sudo -E ./meshinstall.sh " + args + " || ./meshinstall.sh " + args
}

// withoutURL drops the URL net/http and net/url put in their errors, it may
// hold the login key.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// OpenAgentFile starts downloading f. Name is the file name the server
// gives it, size -1 when unknown. The caller closes body.
func (a AgentInstall) OpenAgentFile(ctx context.Context, f AgentFile) (body io.ReadCloser, name string, size int64, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.fetch+f.Path, nil)
	if err != nil {
		return nil, "", 0, withoutURL(err)
	}
	client := &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: settings.Insecure},
		ResponseHeaderTimeout: agentDownloadTimeout,
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", 0, withoutURL(err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		resp.Body.Close()
		return nil, "", 0, errors.New("the server refused it: the group is gone, or the server only gives agents to browsers signed in to the web UI (lockagentdownload)")
	case resp.StatusCode != http.StatusOK:
		resp.Body.Close()
		return nil, "", 0, fmt.Errorf("the server has no %s: %s", f.Name, resp.Status)
	}
	name = defaultAgentFile
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil && params["filename"] != "" {
		name = filepath.Base(filepath.Clean("/" + strings.ReplaceAll(params["filename"], `\`, "/")))
	}
	body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, agentDownloadMaxBytes), resp.Body}
	return body, name, resp.ContentLength, nil
}

// SaveAgentFile writes body, OpenAgentFile's, to path through a file next to it, so a failed
// download leaves nothing behind. progress gets the bytes so far, at most
// ten times a second.
func SaveAgentFile(body io.ReadCloser, path string, size int64, progress func(int64)) error {
	defer body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	var n int64
	var last time.Time
	buf := make([]byte, 64<<10)
	for {
		r, rerr := body.Read(buf)
		if r > 0 {
			if _, err := tmp.Write(buf[:r]); err != nil {
				tmp.Close()
				return err
			}
			n += int64(r)
			if now := time.Now(); now.Sub(last) >= 100*time.Millisecond {
				last = now
				progress(n)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			tmp.Close()
			return rerr
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if size >= 0 && n != size {
		return fmt.Errorf("the download ended at %d of %d bytes", n, size)
	}
	return os.Rename(tmp.Name(), path)
}
