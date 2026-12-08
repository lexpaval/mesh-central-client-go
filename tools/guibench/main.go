// guibench compares the CPU and memory use of GUI builds under the same
// load: it serves a fake MeshCentral server (devices, a stream of node
// events, shells redrawing a full screen like top), starts each GUI against
// it with a profile in a scratch config folder, and samples /proc (Linux).
//
//	go run ./tools/guibench [flags] <gui binary>...
//
// With -soak it runs the GUIs side by side for that long instead, sampling
// their memory to show growth, typically with -headless (each in its own
// headless mutter, nothing shows on the desktop) and -hide (the window hidden
// as if minimized, which gets no frame callbacks on Wayland).
//
// The GUIs connect and open shells on their own when MCC_GUI_BENCH is set to
// the number of shells, see bench.go in mcc-gui.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"log"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral/fakeagent"
)

var (
	nDevices = flag.Int("devices", 2000, "devices on the fake server")
	nGroups  = flag.Int("groups", 40, "device groups")
	evRate   = flag.Float64("events", 20, "node events per second, one in ten takes a device on/offline")
	fps      = flag.Float64("fps", 10, "screen redraws per second in each shell")
	warmup   = flag.Duration("warmup", 15*time.Second, "time to connect and settle before measuring")
	measure  = flag.Duration("measure", 30*time.Second, "measuring time per run")
	shellSet = flag.String("shells", "0,2", "shell counts to run each GUI with (-soak: the first)")
	soak     = flag.Duration("soak", 0, "run the GUIs side by side this long, sampling memory growth")
	interval = flag.Duration("sample", 10*time.Second, "sampling interval with -soak")
	headless = flag.Bool("headless", false, "run each GUI in its own headless mutter (Wayland, Xwayland for X11 GUIs)")
	hide     = flag.Bool("hide", false, "have the GUIs hide their window once connected, as minimized")
	shots    = flag.String("screenshots", "", "capture demo screenshots into this directory; pass a GUI test binary")
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: guibench [flags] <gui binary>...\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	addr := serve()
	if *shots != "" {
		if flag.NArg() != 1 {
			log.Fatal("-screenshots requires one GUI test binary")
		}
		dir, err := filepath.Abs(*shots)
		if err != nil {
			log.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Fatal(err)
		}
		for _, theme := range []string{"light", "dark"} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			cmd := exec.CommandContext(ctx, flag.Arg(0), "-test.run=^TestScreenshot$", "-test.count=1")
			cmd.Env = append(os.Environ(), "SHOT_DIR="+dir, "SHOT_SERVER="+addr, "SHOT_THEME="+theme, "MCC_GUI_BENCH=-1")
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			err := cmd.Run()
			cancel()
			if err != nil {
				log.Fatalf("%s screenshots: %v", theme, err)
			}
		}
		log.Printf("screenshots saved to %s", dir)
		return
	}
	log.Printf("fake server on %s: %d devices in %d groups, %.0f events/s, shells at %.0f fps", addr, *nDevices, *nGroups, *evRate, *fps)
	var shellCounts []int
	for _, s := range strings.Split(*shellSet, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			log.Fatalf("bad -shells %q", s)
		}
		shellCounts = append(shellCounts, n)
	}
	if *soak > 0 {
		soakAll(addr, shellCounts[0])
		return
	}

	var results []result
	for _, shells := range shellCounts {
		for i, bin := range flag.Args() {
			r, err := bench(bin, addr, shells, fmt.Sprintf("run%d-%d-%d", os.Getpid(), shells, i))
			if err != nil {
				log.Fatalf("%s: %v", bin, err)
			}
			results = append(results, r)
		}
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "GUI\tshells (up)\tCPU avg %\tCPU max %\tRSS MB\tRSS max MB\tPSS MB\tthreads\t")
	for _, r := range results {
		fmt.Fprintf(tw, "%s\t%d (%d)\t%.1f\t%.1f\t%.0f\t%.0f\t%.0f\t%d\t\n", r.name, r.shells, r.shellsUp, r.cpuAvg, r.cpuMax, r.rss, r.rssMax, r.pss, r.threads)
	}
	tw.Flush()
	fmt.Printf("\nCPU %% is of one core, sampled every second over %s after %s warmup. RSS counts shared libraries (Qt) in\nfull, PSS splits them between the processes using them.\n", *measure, *warmup)
}

type result struct {
	name                        string
	shells, threads             int
	lists, shellsUp             int64
	cpuAvg, cpuMax, rss, rssMax float64
	pss                         float64
}

// proc is a running GUI, pid is the GUI itself (not mutter's) once found.
type proc struct {
	name, id string
	cmd      *exec.Cmd
	pid      int
	out      bytes.Buffer
	cfg      string
}

// start launches a GUI connected to the fake server as user id, which the
// server counts its device lists and shells under.
func start(bin, addr string, shells int, id string) (*proc, error) {
	p := &proc{name: filepath.Base(bin), id: id}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return nil, err
	}
	if p.cfg, err = os.MkdirTemp("", "guibench"); err != nil {
		return nil, err
	}
	conf := map[string]any{
		"default_profile": "guibench",
		"profiles":        []map[string]string{{"name": "guibench", "server": addr, "username": id}},
	}
	b, _ := json.Marshal(conf)
	os.MkdirAll(filepath.Join(p.cfg, "mcc"), 0o700)
	if err := os.WriteFile(filepath.Join(p.cfg, "mcc", "meshcentral-client.json"), b, 0o600); err != nil {
		return nil, err
	}

	env := append(os.Environ(), "XDG_CONFIG_HOME="+p.cfg, "MCC_GUI_BENCH="+strconv.Itoa(shells), "GUIBENCH_RUN="+id)
	if *hide {
		env = append(env, "MCC_GUI_BENCH_HIDE=1")
	}
	if *headless {
		// A session bus of its own that starts no services: the keyring would
		// wait for an unlock prompt nobody sees, without one the password
		// lookup fails at once (the fake server takes any).
		busConf := filepath.Join(p.cfg, "bus.conf")
		os.WriteFile(busConf, []byte(`<busconfig><type>session</type><listen>unix:tmpdir=/tmp</listen><auth>EXTERNAL</auth>`+
			`<policy context="default"><allow send_destination="*" eavesdrop="true"/><allow eavesdrop="true"/><allow own="*"/></policy></busconfig>`), 0o600)
		p.cmd = exec.Command("dbus-run-session", "--config-file="+busConf, "--", "mutter", "--headless", "--wayland",
			"--wayland-display", "guibench-"+id, "--virtual-monitor", "1280x800", "--", abs)
		env = slicesDelete(env, "DISPLAY=", "WAYLAND_DISPLAY=")
	} else {
		p.cmd = exec.Command(abs)
	}
	p.cmd.Env = env
	p.cmd.Stdout, p.cmd.Stderr = &p.out, &p.out
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := p.cmd.Start(); err != nil {
		return nil, err
	}
	// The GUI is a child of mutter when headless, found by its binary and run ID.
	for range 100 {
		if p.pid = findPID(abs, id); p.pid != 0 {
			return p, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.stop()
	return nil, fmt.Errorf("didn't start:\n%s", p.out.String())
}

func slicesDelete(env []string, prefixes ...string) []string {
	var out []string
	for _, e := range env {
		keep := true
		for _, p := range prefixes {
			keep = keep && !strings.HasPrefix(e, p)
		}
		if keep {
			out = append(out, e)
		}
	}
	return out
}

func findPID(exe, id string) int {
	dirs, _ := os.ReadDir("/proc")
	for _, d := range dirs {
		pid, err := strconv.Atoi(d.Name())
		if err != nil {
			continue
		}
		if e, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); e != exe {
			continue
		}
		env, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
		if bytes.Contains(env, []byte("\x00GUIBENCH_RUN="+id+"\x00")) {
			return pid
		}
	}
	return 0
}

func (p *proc) alive() bool { return p.pid != 0 && syscall.Kill(p.pid, 0) == nil }

// stop ends the GUI and whatever runs it (mutter, dbus).
func (p *proc) stop() {
	pgid := p.cmd.Process.Pid
	syscall.Kill(-pgid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() { p.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		syscall.Kill(-pgid, syscall.SIGKILL)
		<-done
	}
	os.RemoveAll(p.cfg)
}

// warm waits out the warmup and checks the GUI got the full load.
func (p *proc) warm(shells int) (lists, up int64, err error) {
	time.Sleep(*warmup)
	c := counters(p.id)
	lists, up = c.lists.Load(), c.shells.Load()
	if !p.alive() {
		return lists, up, fmt.Errorf("exited during warmup:\n%s", p.out.String())
	}
	if lists == 0 || up < int64(shells) {
		log.Printf("%s: only %d device lists and %d of %d shells served, the numbers don't show the full load", p.name, lists, up, shells)
	}
	return lists, up, nil
}

// bench starts a GUI and samples its CPU and memory for -measure.
func bench(bin, addr string, shells int, id string) (result, error) {
	r := result{name: filepath.Base(bin), shells: shells}
	p, err := start(bin, addr, shells, id)
	if err != nil {
		return r, err
	}
	defer p.stop()
	log.Printf("%s with %d shells: warming up", r.name, shells)
	if r.lists, r.shellsUp, err = p.warm(shells); err != nil {
		return r, err
	}

	prev, _ := cpuTicks(p.pid)
	start := prev
	var rssSum float64
	n := int(*measure / time.Second)
	for i := 0; i < n; i++ {
		time.Sleep(time.Second)
		t, err := cpuTicks(p.pid)
		if err != nil {
			return r, fmt.Errorf("exited while measuring:\n%s", p.out.String())
		}
		r.cpuMax = max(r.cpuMax, float64(t-prev)) // 100 ticks a second, so ticks are %
		prev = t
		rss := statusMB(p.pid, "VmRSS:")
		rssSum += rss
		r.rssMax = max(r.rssMax, rss)
	}
	r.cpuAvg = float64(prev-start) / float64(n)
	r.rss = rssSum / float64(n)
	r.pss = rollupMB(p.pid, "Pss:")
	r.threads = int(statusMB(p.pid, "Threads:") * 1024)
	log.Printf("%s with %d shells: CPU %.1f%%, RSS %.0f MB", r.name, shells, r.cpuAvg, r.rss)
	return r, nil
}

// soakAll runs every GUI at once for -soak, sampling RSS every -sample, and
// reports how it grew: a least squares fit over all samples, and a series.
func soakAll(addr string, shells int) {
	type series struct {
		p       *proc
		t, rss  []float64 // minutes since measuring started, MB
		ticks   int64
		up      int64
		err     error
		elapsed float64
	}
	runs := make([]*series, flag.NArg())
	var wg sync.WaitGroup
	for i, bin := range flag.Args() {
		s := &series{}
		runs[i] = s
		wg.Go(func() {
			p, err := start(bin, addr, shells, fmt.Sprintf("soak%d-%d", os.Getpid(), i))
			if err != nil {
				s.err = err
				return
			}
			s.p = p
			defer p.stop()
			if _, s.up, s.err = p.warm(shells); s.err != nil {
				return
			}
			log.Printf("%s: soaking for %s", p.name, *soak)
			t0, c0 := time.Now(), must(cpuTicks(p.pid))
			for time.Since(t0) < *soak {
				time.Sleep(*interval)
				if !p.alive() {
					s.err = fmt.Errorf("exited after %s:\n%s", time.Since(t0).Round(time.Second), p.out.String())
					return
				}
				s.t = append(s.t, time.Since(t0).Minutes())
				s.rss = append(s.rss, statusMB(p.pid, "VmRSS:"))
			}
			s.elapsed = time.Since(t0).Seconds()
			s.ticks = must(cpuTicks(p.pid)) - c0
		})
	}
	wg.Wait()

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "GUI\tshells (up)\tCPU avg %\tRSS start MB\tRSS end MB\tRSS max MB\tgrowth MB/h\t2nd half MB/h\t")
	for _, s := range runs {
		if s.err != nil || len(s.rss) < 2 {
			name := "?"
			if s.p != nil {
				name = s.p.name
			}
			fmt.Fprintf(tw, "%s\tfailed: %v\t\t\t\t\t\t\t\n", name, s.err)
			continue
		}
		n := len(s.rss)
		end := mean(s.rss[max(0, n-6):])
		fmt.Fprintf(tw, "%s\t%d (%d)\t%.1f\t%.0f\t%.0f\t%.0f\t%+.1f\t%+.1f\t\n", s.p.name, shells, s.up, float64(s.ticks)/s.elapsed,
			s.rss[0], end, maxOf(s.rss), slope(s.t, s.rss)*60, slope(s.t[n/2:], s.rss[n/2:])*60)
	}
	tw.Flush()
	fmt.Printf("\nRSS every %s over %s after %s warmup, growth is a least squares fit over all samples, 2nd half over\nthe second half only (past start-up), end the mean of the last minute.", *interval, *soak, *warmup)
	if *hide {
		fmt.Print(" Windows hidden once connected.")
	}
	fmt.Println("\n\nRSS by minute (MB):")
	for _, s := range runs {
		if s.err != nil || len(s.rss) == 0 {
			continue
		}
		var b strings.Builder
		next := 0.0
		for i, t := range s.t {
			if t >= next {
				fmt.Fprintf(&b, " %.0f", s.rss[i])
				next = float64(int(t)) + 1
			}
		}
		fmt.Printf("  %s:%s\n", s.p.name, b.String())
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

func mean(v []float64) float64 {
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func maxOf(v []float64) float64 {
	m := v[0]
	for _, x := range v {
		m = max(m, x)
	}
	return m
}

// slope is the least squares slope of y over x.
func slope(x, y []float64) float64 {
	mx, my := mean(x), mean(y)
	var num, den float64
	for i := range x {
		num += (x[i] - mx) * (y[i] - my)
		den += (x[i] - mx) * (x[i] - mx)
	}
	if den == 0 {
		return 0
	}
	return num / den
}

// cpuTicks is the process's user+system time in clock ticks (1/100 s).
func cpuTicks(pid int) (int64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+2:]))
	u, _ := strconv.ParseInt(f[11], 10, 64)
	s, _ := strconv.ParseInt(f[12], 10, 64)
	return u + s, nil
}

// statusMB reads a kB field of /proc/pid/status in MB (Threads: in 1/1024).
func statusMB(pid int, field string) float64 {
	return procField(fmt.Sprintf("/proc/%d/status", pid), field)
}

func rollupMB(pid int, field string) float64 {
	return procField(fmt.Sprintf("/proc/%d/smaps_rollup", pid), field)
}

func procField(path, field string) float64 {
	b, _ := os.ReadFile(path)
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, field) {
			v, _ := strconv.ParseFloat(strings.Fields(l[len(field):])[0], 64)
			return v / 1024
		}
	}
	return 0
}

// serve starts the fake server on a local port with a self-signed
// certificate, the GUIs connect skipping verification.
func serve() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	demoFiles = makeDemoFiles()
	mux := http.NewServeMux()
	mux.HandleFunc("/control.ashx", control)
	mux.HandleFunc("/meshrelay.ashx", relay)
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{selfSigned()}}}
	go srv.ServeTLS(l, "", "")
	return l.Addr().String()
}

func selfSigned() tls.Certificate {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// What the server did per user (run), to check each GUI loaded the devices
// and got its shells.
type served struct{ lists, shells atomic.Int64 }

var (
	servedMu sync.Mutex
	servedBy = map[string]*served{}
)

func counters(user string) *served {
	servedMu.Lock()
	defer servedMu.Unlock()
	c := servedBy[user]
	if c == nil {
		c = &served{}
		servedBy[user] = c
	}
	return c
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

var oses = []string{"Fedora Linux 44 (Server Edition)", "Microsoft Windows 11 Pro - 24H2/26100", "Ubuntu 24.04.1 LTS",
	"Debian GNU/Linux 12 (bookworm)", "Raspbian GNU/Linux 12 (bookworm)", "macOS 15.3", "openSUSE Tumbleweed"}

// Screenshot fixtures contain only fictional devices and documentation IPs.
var demoDevices = []struct {
	id, group, name, hostname, ip, os string
	power                             int
}{
	{"1", "Lab", "Lab - Bench 1", "lab-bench-1", "192.0.2.10", oses[0], 1},
	{"2", "Customer A", "Site A - Office PC", "DESKTOP-EXAMPLE1", "198.51.100.20", oses[1], 1},
	{"3", "Customer A", "Site B - Workstation 3", "WS003", "198.51.100.33", oses[1], 1},
	{"4", "Gateways", "Site C - Gateway", "gateway-n100-1", "203.0.113.40", oses[2], 1},
	{"5", "Lab", "Raspberry Pi", "raspberrypi", "192.0.2.12", oses[4], 1},
	{"6", "Office", "Office Mac", "office-mac", "192.0.2.20", oses[5], 0},
	{"7", "Lab", "Build Server", "build-01", "203.0.113.70", oses[6], 1},
}

// demoSessions are who has sessions open on the demo devices, by ID, the
// screenshots' user being alice.
var demoSessions = map[string]string{
	"1": `{"terminal": {"user//bob": 1}, "tcp": {"user//alice": 2}}`,
	"2": `{"kvm": {"user//carol": 1}, "files": {"user//carol": 1}}`,
}

const demoShell = "\x1b[1;32malice@lab-bench-1\x1b[0m:\x1b[1;34m~\x1b[0m$ uname -sr\r\n" +
	"Linux 6.12.0\r\n\r\n" +
	"\x1b[1;32malice@lab-bench-1\x1b[0m:\x1b[1;34m~\x1b[0m$ systemctl status sshd --no-pager\r\n" +
	"\x1b[1;32m●\x1b[0m sshd.service - OpenSSH server daemon\r\n" +
	"     Loaded: loaded (/usr/lib/systemd/system/sshd.service; \x1b[1;32menabled\x1b[0m)\r\n" +
	"     Active: \x1b[1;32mactive (running)\x1b[0m\r\n\r\n" +
	"\x1b[1;32malice@lab-bench-1\x1b[0m:\x1b[1;34m~\x1b[0m$ printf 'Demo session ready\\n'\r\n" +
	"Demo session ready\r\n\x1b[1;32malice@lab-bench-1\x1b[0m:\x1b[1;34m~\x1b[0m$ "

func deviceID(i int) string { return fmt.Sprintf("node//bench%05d", i) }

// notes are the device and group notes the GUIs saved, by ID.
var (
	notesMu sync.Mutex
	notes   = map[string]string{}
)

const demoDeviceNotes = "Bench PSU on outlet 3, power cycle from the PDU if the agent stops answering.\n" +
	"Serial console: /dev/ttyUSB0 at 115200 on build-01.\n\n" +
	"Reserved for firmware tests until the end of the month."

// The details every device has, made up like the devices: more of its
// record, its system and network information.
const (
	demoNode = `{"desc": "Firmware test bench", "tags": ["lab", "firmware"], "users": ["alice"], "firstconnect": 1767225600000,
		"agent": {"id": 6, "ver": 0, "root": true}, "lsc": {"firewall": "OK"}}`
	demoSysInfo = `{"time": 1793000000000, "hardware": {
		"linux": {"LastBootUpTime": "2026-10-21 08:14:00", "kernel_release": "6.17.1-300.fc44.x86_64", "arch": "x86_64",
			"memory": {"Memory_Device": [{"Locator": "DIMM A", "Size": "16 GB", "Speed": "5600 MT/s", "Manufacturer": "Example", "PartNumber": "EX-16G-5600"},
				{"Locator": "DIMM B", "Size": "16 GB", "Speed": "5600 MT/s", "Manufacturer": "Example", "PartNumber": "EX-16G-5600"}]},
			"volumes": [{"mount_point": "/", "size": 488281250, "available": 301234567, "type": "btrfs"},
				{"mount_point": "/boot/efi", "size": 614400, "available": 589824, "type": "vfat"}]},
		"identifiers": {"bios_vendor": "Example Inc.", "bios_version": "1.24.0", "bios_mode": "UEFI", "board_vendor": "Example Inc.",
			"board_name": "EX-B650", "product_name": "Bench Tower 3", "cpu_name": "AMD Ryzen 7 7700 8-Core Processor",
			"gpu_name": ["Example Radeon Graphics"], "storage_devices": [{"Caption": "Example NVMe 512GB", "Size": 512105932800}]},
		"tpm": {"SpecVersion": "2.0", "IsActivated": true, "IsEnabled": true, "IsOwned": true},
		"agentvers": {"compileTime": "2026-09-30 12:00:00"}, "network": {"dns": ["192.0.2.53"]}}}`
	demoNetInfo = `{"netif2": {"enp5s0": [
		{"mac": "00:11:22:33:44:55", "address": "192.0.2.10", "netmask": "255.255.255.0", "gateway": "192.0.2.1", "family": "IPv4", "fqdn": "lab.example", "speed": 1000000000},
		{"mac": "00:11:22:33:44:55", "address": "2001:db8::10", "netmask": "ffff:ffff:ffff:ffff::", "family": "IPv6"}],
		"lo": [{"mac": "00:00:00:00:00:00", "address": "127.0.0.1", "family": "IPv4"}]}}`
)

// control is the session's control socket: login, device list, events.
func control(w http.ResponseWriter, r *http.Request) {
	// The user names the run, and the auth cookie the relay sees.
	user, _, _ := strings.Cut(r.Header.Get("X-Meshauth"), ",")
	if b, err := base64.StdEncoding.DecodeString(user); err == nil {
		user = string(b)
	}
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	var wmu sync.Mutex
	send := func(v any) error {
		b, _ := json.Marshal(v)
		wmu.Lock()
		defer wmu.Unlock()
		return c.WriteMessage(websocket.TextMessage, b)
	}
	send(map[string]string{"action": "serverinfo"})
	send(map[string]any{"action": "userinfo", "userinfo": map[string]string{"_id": "user//" + user, "name": user}})

	// Node events once the device list went out.
	done := make(chan struct{})
	defer close(done)
	listed := make(chan struct{})
	go func() {
		if *shots != "" || *evRate <= 0 {
			return
		}
		select {
		case <-listed:
		case <-done:
			return
		}
		tick := time.NewTicker(time.Duration(float64(time.Second) / *evRate))
		defer tick.Stop()
		pwr := make([]int, *nDevices)
		for i := range pwr {
			pwr[i] = 1
		}
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			i := mrand.IntN(*nDevices)
			if mrand.IntN(10) == 0 {
				pwr[i] ^= 1
			}
			ev := map[string]any{"action": "nodeconnect", "nodeid": deviceID(i), "conn": 1 + mrand.IntN(4), "pwr": pwr[i]}
			if send(map[string]any{"action": "event", "event": ev}) != nil {
				return
			}
		}
	}()

	var once sync.Once
	for {
		_, msg, err := c.ReadMessage()
		if err != nil {
			return
		}
		var cmd struct{ Action, ID, NodeID, ResponseID, Notes string }
		json.Unmarshal(msg, &cmd)
		switch cmd.Action {
		case "getNotes":
			notesMu.Lock()
			n, ok := notes[cmd.ID]
			notesMu.Unlock()
			if !ok && *shots != "" && cmd.ID == "1" {
				// URL-encoded, as the web UI stores notes.
				n = strings.ReplaceAll(url.QueryEscape(demoDeviceNotes), "+", "%20")
			}
			send(map[string]string{"action": "getNotes", "id": cmd.ID, "notes": n})
		case "setNotes":
			notesMu.Lock()
			notes[cmd.ID] = cmd.Notes
			notesMu.Unlock()
		case "authcookie":
			send(map[string]string{"action": "authcookie", "cookie": user, "rcookie": user})
		case "meshes":
			var meshes []map[string]string
			if *shots != "" {
				for _, group := range []string{"Lab", "Customer A", "Gateways", "Office"} {
					meshes = append(meshes, map[string]string{"_id": group, "name": group})
				}
			} else {
				for g := range *nGroups {
					meshes = append(meshes, map[string]string{"_id": fmt.Sprintf("mesh//bench%03d", g), "name": fmt.Sprintf("Group %03d", g)})
				}
			}
			send(map[string]any{"action": "meshes", "meshes": meshes})
		case "nodes":
			nodes := map[string][]map[string]any{}
			if *shots != "" {
				for _, d := range demoDevices {
					nodes[d.group] = append(nodes[d.group], map[string]any{"_id": d.id, "rname": d.hostname, "name": d.name,
						"osdesc": d.os, "ip": d.ip, "conn": d.power, "pwr": d.power})
					if ss, ok := demoSessions[d.id]; ok {
						var v any
						json.Unmarshal([]byte(ss), &v)
						nodes[d.group][len(nodes[d.group])-1]["sessions"] = v
					}
				}
			} else {
				for i := range *nDevices {
					mesh := fmt.Sprintf("mesh//bench%03d", i%*nGroups)
					nodes[mesh] = append(nodes[mesh], map[string]any{
						"_id": deviceID(i), "rname": fmt.Sprintf("host-%05d", i), "name": fmt.Sprintf("Device %05d", i),
						"osdesc": oses[i%len(oses)], "ip": fmt.Sprintf("198.51.%d.%d", i/250%256, i%250+1), "conn": 1, "pwr": 1,
					})
				}
			}
			if cmd.ResponseID != "" { // one device, for its details
				for mesh, list := range nodes {
					nodes[mesh] = nil
					for _, n := range list {
						if n["_id"] == cmd.ID {
							json.Unmarshal([]byte(demoNode), &n)
							nodes[mesh] = []map[string]any{n}
						}
					}
				}
				send(map[string]any{"action": "nodes", "responseid": cmd.ResponseID, "nodes": nodes})
				break
			}
			send(map[string]any{"action": "nodes", "nodes": nodes})
			counters(user).lists.Add(1)
			once.Do(func() { close(listed) })
		case "getsysinfo", "getnetworkinfo", "lastconnect":
			reply := map[string]any{}
			json.Unmarshal([]byte(map[string]string{"getsysinfo": demoSysInfo, "getnetworkinfo": demoNetInfo,
				"lastconnect": `{"time": 1793000000000, "addr": "198.51.100.7:51234"}`}[cmd.Action]), &reply)
			reply["action"], reply["nodeid"] = cmd.Action, cmd.NodeID
			send(reply)
		}
	}
}

// demoFiles is the folder files channels browse, made up like the devices.
var demoFiles string

func makeDemoFiles() string {
	root, err := os.MkdirTemp("", "guibench-files")
	if err != nil {
		log.Fatal(err)
	}
	home := filepath.Join(root, "home", "alice")
	for _, d := range []string{"etc", "var/log", "home/alice/Documents", "home/alice/Downloads", "home/alice/projects"} {
		os.MkdirAll(filepath.Join(root, d), 0o755)
	}
	files := []struct {
		path, text string
		size       int64
		day        int
	}{
		{"etc/hostname", "lab-bench-1\n", 0, 2},
		{"home/alice/notes.md", demoNotes, 0, 6},
		{"home/alice/config.yaml", "listen: 0.0.0.0:8080\nlog_level: info\nretention_days: 30\n", 0, 4},
		{"home/alice/site-report.pdf", "", 1_372_160, 3},
		{"home/alice/backup-2026-09.tar.gz", "", 50_331_648, 1},
	}
	for _, f := range files {
		p := filepath.Join(root, f.path)
		os.WriteFile(p, []byte(f.text), 0o644)
		if f.size > 0 {
			os.Truncate(p, f.size)
		}
		mod := time.Date(2026, 10, f.day, 9+f.day, 12, 0, 0, time.Local)
		os.Chtimes(p, mod, mod)
	}
	for i, d := range []string{"Documents", "Downloads", "projects"} {
		mod := time.Date(2026, 9, 20+i, 14, 30, 0, 0, time.Local)
		os.Chtimes(filepath.Join(home, d), mod, mod)
	}
	return root
}

const demoNotes = `# Bench 1

- Firmware 2.4 flashed, self-test passed
- Calibrate the current sensor before the next run
- Logs rotate daily, see /var/log
`

// relay is a shell tunnel: after the handshake it redraws a top-like screen
// fps times a second at the size the client asked for, echoing input. Files
// channels browse demoFiles, desktops show a drawn screen.
func relay(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Query().Get("p") {
	case "5":
		fakeagent.Files(demoFiles)(w, r)
		return
	case "2":
		(&fakeagent.DesktopAgent{
			Screens:   map[int]*image.RGBA{1: fakeagent.DemoScreen(1280, 800), 2: fakeagent.DemoScreen(1024, 768)},
			Positions: map[int]image.Point{1: {0, 0}, 2: {1280, 0}},
		}).ServeHTTP(w, r)
		return
	}
	if r.URL.Query().Get("p") != "1" { // port routes aren't benchmarked
		http.NotFound(w, r)
		return
	}
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	var wmu sync.Mutex
	write := func(t int, b []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return c.WriteMessage(t, b)
	}
	write(websocket.TextMessage, []byte("c"))

	var mu sync.Mutex
	cols, rows := 80, 24
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var once sync.Once
		for {
			t, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			var o struct {
				Type       string
				Cols, Rows int
			}
			if t == websocket.TextMessage && json.Unmarshal(msg, &o) == nil && (o.Type == "options" || o.Type == "termsize") {
				mu.Lock()
				cols, rows = max(o.Cols, 20), max(o.Rows, 5)
				mu.Unlock()
				continue
			}
			if t == websocket.TextMessage && len(msg) == 1 { // the protocol number
				once.Do(func() { close(started) })
				continue
			}
			if t == websocket.BinaryMessage {
				write(websocket.BinaryMessage, msg)
			}
		}
	}()
	select {
	case <-started:
	case <-done:
		return
	case <-time.After(10 * time.Second):
		return
	}
	counters(r.URL.Query().Get("auth")).shells.Add(1)
	if *shots != "" {
		write(websocket.BinaryMessage, []byte(demoShell))
		<-done
		return
	}
	write(websocket.BinaryMessage, []byte("\x1b[?1049h\x1b[?25l"))
	tick := time.NewTicker(time.Duration(float64(time.Second) / *fps))
	defer tick.Stop()
	for frame := 0; ; frame++ {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		mu.Lock()
		cc, rr := cols, rows
		mu.Unlock()
		if write(websocket.BinaryMessage, topFrame(frame, cc, rr)) != nil {
			return
		}
	}
}

// topFrame draws a screen like top: colored meters over a process table,
// every line rewritten.
func topFrame(frame, cols, rows int) []byte {
	var b bytes.Buffer
	b.WriteString("\x1b[H")
	line := func(s string, visible int) {
		b.WriteString(s)
		if pad := cols - visible; pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString("\r\n")
	}
	for cpu := range 4 {
		n := mrand.IntN(cols - 12)
		bar := strings.Repeat("|", n)
		line(fmt.Sprintf("\x1b[1;36m%3d\x1b[0m[\x1b[32m%s\x1b[0m%s]", cpu, bar, strings.Repeat(" ", cols-12-n)), cols-6)
	}
	line(fmt.Sprintf("\x1b[1mTasks:\x1b[0m %d, frame %d", 180+mrand.IntN(20), frame), 20+len(strconv.Itoa(frame)))
	line("\x1b[30;42m  PID USER       CPU%  MEM%  COMMAND\x1b[0m", 38)
	for i := 0; i < rows-7; i++ {
		s := fmt.Sprintf("%5d %-9s %5.1f %5.1f  %s", 1000+i*7, "bench", mrand.Float64()*100, mrand.Float64()*10, []string{"postgres", "nginx", "java", "node", "sshd"}[i%5])
		if len(s) > cols {
			s = s[:cols]
		}
		color := "\x1b[0m"
		if i%3 == 0 {
			color = "\x1b[33m"
		}
		b.WriteString(color)
		line(s+"\x1b[0m", len(s))
	}
	return b.Bytes()
}
