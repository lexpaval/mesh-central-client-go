package meshcentral

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

var testGroup = Group{ID: "mesh//ab$cd@ef", Name: "Lab", Type: GroupAgent}

func TestAgentInstallLinks(t *testing.T) {
	for _, c := range []struct {
		name      string
		info      serverInfo
		server    string
		link      string
		fetch     string
		cmdPrefix string
	}{
		{"named", serverInfo{name: "mesh.example.com", port: 443}, "wss://alias.example.net/meshrelay.ashx",
			"https://mesh.example.com/", "https://alias.example.net/", `(wget "https://mesh.example.com/meshagents?script=1" -O`},
		{"port and domain", serverInfo{name: "mesh.example.com", port: 8443, domain: "lab"}, "wss://mesh.example.com:8443/lab/meshrelay.ashx",
			"https://mesh.example.com:8443/lab/", "https://mesh.example.com:8443/lab/", `(wget "https://mesh.example.com:8443/lab/meshagents?script=1" -O`},
		{"no DNS name", serverInfo{name: "mesh", port: 4430}, "wss://192.0.2.10:4430/meshrelay.ashx",
			"https://192.0.2.10:4430/", "https://192.0.2.10:4430/", `(wget "https://192.0.2.10:4430/meshagents?script=1" -O`},
		{"LAN only", serverInfo{name: "mesh.example.com", port: 443, features: featureLANOnly}, "wss://10.0.0.5/meshrelay.ashx",
			"https://10.0.0.5/", "https://10.0.0.5/", `(wget "https://10.0.0.5/meshagents?script=1" -O`},
		{"untrusted, no proxy", serverInfo{name: "mesh.example.com", port: 443, features: featureUntrustedCert | featureAgentNoProxy}, "wss://mesh.example.com/meshrelay.ashx",
			"https://mesh.example.com/", "https://mesh.example.com/", `wget "https://mesh.example.com/meshagents?script=1" --no-proxy --no-check-certificate -O ./meshinstall.sh && chmod`},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAgentInstall(testGroup, c.info, c.server)
			if a.link != c.link || a.fetch != c.fetch {
				t.Errorf("link %q fetch %q, want %q %q", a.link, a.fetch, c.link, c.fetch)
			}
			if cmd := a.LinuxCommand(false); !strings.HasPrefix(cmd, c.cmdPrefix) {
				t.Errorf("command %q, want it to start with %q", cmd, c.cmdPrefix)
			}
		})
	}
}

// The commands are the web UI's, character for character.
func TestAgentInstallLinuxCommand(t *testing.T) {
	a := newAgentInstall(testGroup, serverInfo{name: "mesh.example.com", port: 443}, "wss://mesh.example.com/meshrelay.ashx")
	const fetch = `(wget "https://mesh.example.com/meshagents?script=1" -O ./meshinstall.sh || wget "https://mesh.example.com/meshagents?script=1" --no-proxy -O ./meshinstall.sh) && chmod 755 ./meshinstall.sh && `
	if got, want := a.LinuxCommand(false), fetch+`sudo -E ./meshinstall.sh https://mesh.example.com 'ab$cd@ef' || ./meshinstall.sh https://mesh.example.com 'ab$cd@ef'`; got != want {
		t.Errorf("install:\n%s\nwant\n%s", got, want)
	}
	if got, want := a.LinuxCommand(true), fetch+`sudo -E ./meshinstall.sh uninstall https://mesh.example.com 'ab$cd@ef' || ./meshinstall.sh uninstall https://mesh.example.com 'ab$cd@ef'`; got != want {
		t.Errorf("uninstall:\n%s\nwant\n%s", got, want)
	}
}

func TestAgentInstallFiles(t *testing.T) {
	a := newAgentInstall(testGroup, serverInfo{name: "mesh.example.com", port: 443, magentURL: "mc://mesh.example.com", agentCertHash: "H$sh"}, "wss://mesh.example.com/meshrelay.ashx")
	var paths []string
	for _, f := range a.Windows(InstallBackground) {
		paths = append(paths, f.Path)
	}
	paths = append(paths, a.MacOS()[0].Path, a.Assistant(AssistantTrayMonitor).Path, a.APK().Path)
	want := []string{
		"meshagents?id=4&meshid=ab%24cd%40ef&installflags=2",
		"meshagents?id=3&meshid=ab%24cd%40ef&installflags=2",
		"meshagents?id=43&meshid=ab%24cd%40ef&installflags=2",
		"meshosxagent?id=10005&meshid=ab%24cd%40ef",
		"meshagents?id=10006&meshid=ab%24cd%40ef&ac=4",
		"meshagents?id=14&meshid=ab%24cd%40ef",
	}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("paths\n%q\nwant\n%q", paths, want)
	}
	bin := a.Binary(BinaryPlatforms[3], InstallInteractive)
	if bin.Path != "meshagents?id=ab%24cd%40ef&installflags=1&meshinstall=25" {
		t.Errorf("binary path %q", bin.Path)
	}
	// The web UI's command, character for character.
	if got, want := a.BinaryCommand(bin), `wget -O meshagent "https://mesh.example.com/meshagents?id=ab%24cd%40ef&installflags=1&meshinstall=25"`; got != want {
		t.Errorf("binary command\n%s\nwant\n%s", got, want)
	}
	a.info.features = featureUntrustedCert
	if got := a.BinaryCommand(bin); !strings.HasPrefix(got, "wget -O meshagent --no-check-certificate \"https://") {
		t.Errorf("binary command %s", got)
	}
	a.info.features = 0
	a.key = "abc123"
	if got := a.Binary(BinaryPlatforms[3], InstallInteractive).Path; got != bin.Path+"&key=abc123" {
		t.Errorf("binary path with a login key %q", got)
	}
	if got := a.LinuxCommand(false); strings.Count(got, `meshagents?script=1&key=abc123"`) != 2 {
		t.Errorf("install command with a login key %s", got)
	}
	// The server gives the APK without the key, so its link doesn't hand it out.
	if got := a.Link(a.APK()); got != "https://mesh.example.com/meshagents?id=14&meshid=ab%24cd%40ef" {
		t.Errorf("link %q", got)
	}
	if !a.Mobile() || a.MobileCode() != "mc://mesh.example.com,H$sh,ab$cd@ef" {
		t.Errorf("mobile %v %q", a.Mobile(), a.MobileCode())
	}
	a.info.features = featureLANOnly
	if a.Mobile() {
		t.Error("mobile offered in LAN only mode")
	}
}

func TestOpenAgentFile(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("id") {
		case "4":
			w.Header().Set("Content-Disposition", `attachment; filename="..\..\meshagent64-Lab.exe"`)
			io.WriteString(w, "MZ agent")
		case "14":
			io.WriteString(w, "apk")
		case "16":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	insecure := settings.Insecure
	settings.Insecure = true
	defer func() { settings.Insecure = insecure }()

	a := newAgentInstall(testGroup, serverInfo{name: "mesh.example.com", port: 443}, "wss://"+strings.TrimPrefix(server.URL, "https://")+"/meshrelay.ashx")
	body, name, size, err := a.OpenAgentFile(context.Background(), a.Windows(InstallBoth)[0])
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if string(b) != "MZ agent" || name != "meshagent64-Lab.exe" || size != 8 {
		t.Errorf("got %q named %q of %d", b, name, size)
	}
	if body, name, _, err := a.OpenAgentFile(context.Background(), a.APK()); err != nil || name != defaultAgentFile {
		t.Errorf("unnamed file: %q, %v", name, err)
	} else {
		body.Close()
	}
	if _, _, _, err := a.OpenAgentFile(context.Background(), a.MacOS()[2]); err == nil || !strings.Contains(err.Error(), "lockagentdownload") {
		t.Errorf("locked download: %v", err)
	}
	if _, _, _, err := a.OpenAgentFile(context.Background(), a.Windows(InstallBoth)[1]); err == nil {
		t.Error("missing agent downloaded")
	}

	// Errors end up in logs and bug reports, without the login key.
	server.Close()
	a.key = "abc123"
	f := a.Binary(BinaryPlatforms[0], InstallBoth)
	if _, _, _, err := a.OpenAgentFile(context.Background(), f); err == nil || strings.Contains(err.Error(), a.key) {
		t.Errorf("unreachable server: %v", err)
	}
	a.fetch = "https://bad host/"
	if _, _, _, err := a.OpenAgentFile(context.Background(), f); err == nil || strings.Contains(err.Error(), a.key) {
		t.Errorf("bad address: %v", err)
	}
}

func TestQueryGroups(t *testing.T) {
	controlServer(t, func(ws *websocket.Conn) {
		for {
			var request map[string]interface{}
			if ws.ReadJSON(&request) != nil {
				return
			}
			ws.WriteMessage(websocket.TextMessage, []byte(`{"action":"meshes","meshes":[{"_id":"mesh//a","name":"Lab","mtype":2},{"_id":"mesh//b","name":"AMT","mtype":1}]}`))
		}
	}, func(m map[string]interface{}) {
		if m["action"] == "meshes" {
			handleMeshesCommand(m)
		}
	})
	t.Cleanup(func() {
		settings.deviceMu.Lock()
		settings.groups, settings.groupList = nil, nil
		settings.deviceMu.Unlock()
	})
	groups, err := QueryGroups()
	want := []Group{{"mesh//a", "Lab", GroupAgent}, {"mesh//b", "AMT", 1}}
	if err != nil || !reflect.DeepEqual(groups, want) {
		t.Errorf("got %v, %v", groups, err)
	}
}

func TestHandleServerInfoCommand(t *testing.T) {
	handleServerInfoCommand(map[string]interface{}{"action": "serverinfo", "serverinfo": map[string]interface{}{
		"name": "mesh.example.com", "port": 443.0, "features": float64(featureUntrustedCert), "agentCertHash": "h",
		"magenturl": "mc://mesh.example.com", "domainsuffix": "lab"}})
	t.Cleanup(func() { settings.serverInfo = serverInfo{} })
	want := serverInfo{"mesh.example.com", 443, featureUntrustedCert, "h", "mc://mesh.example.com", "lab"}
	if settings.serverInfo != want {
		t.Errorf("got %+v", settings.serverInfo)
	}
}

type failingReader struct{ io.Reader }

func (failingReader) Close() error { return nil }

func TestSaveAgentFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meshagent.exe")
	if err := SaveAgentFile(io.NopCloser(strings.NewReader("agent")), path, 5, func(int64) {}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "agent" {
		t.Errorf("saved %q", b)
	}
	// Short or failed downloads leave the file there was, and nothing else.
	if err := SaveAgentFile(io.NopCloser(strings.NewReader("ag")), path, 5, func(int64) {}); err == nil {
		t.Error("short download saved")
	}
	if err := SaveAgentFile(failingReader{io.MultiReader(strings.NewReader("a"), errReader{})}, path, -1, func(int64) {}); err == nil {
		t.Error("failed download saved")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left %d files", len(entries))
	}
	if b, _ := os.ReadFile(path); string(b) != "agent" {
		t.Errorf("replaced with %q", b)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
