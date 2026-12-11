package cmd

import (
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
	"github.com/spf13/cobra"

	"github.com/pterm/pterm"
)

var listCmd = &cobra.Command{
	Use:     "list",
	Aliases: []string{"ls"},
	Short:   "List connected nodes on server",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {

		connect(false, false)

		d := meshcentral.GetDevices()
		meshcentral.StopSocket()

		filterAndSortDevices(&d)

		printDevices(&d)
	},
}

var searchCmd = &cobra.Command{
	Use:     "search",
	Aliases: []string{"s"},
	Short:   "Search for a node on the server",
	Long:    ``,
	Run: func(cmd *cobra.Command, args []string) {

		connect(false, false)

		d := meshcentral.GetDevices()
		meshcentral.StopSocket()

		filterAndSortDevices(&d)
		nodeid := searchDevices(&d)

		pterm.Println("Selected Node:", nodeid)

	},
}

func init() {
	rootCmd.AddCommand(listCmd)
	rootCmd.AddCommand(searchCmd)
}

// connect logs in with the active profile, exiting on failure. Errors go to
// stderr since stdout is the SSH stream in proxy mode.
func connect(insecure, debug bool) {
	meshcentral.ApplySettings(insecure, debug)
	if err := meshcentral.StartSocket(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// resolveNodeID connects to the server and, if nodeID is empty, prompts the
// user to pick a device interactively. A given nodeID gets its "node//"
// prefix added if missing and is checked against the server's device list.
// Returns the resolved nodeID.
func resolveNodeID(nodeID string, insecure, debug bool) string {
	return resolveDevice(nodeID, insecure, debug).Id
}

// resolveDevice is resolveNodeID's device, only its ID when the device list
// couldn't be loaded.
func resolveDevice(nodeID string, insecure, debug bool) meshcentral.Device {
	if nodeID != "" {
		nodeID = normalizeNodeID(nodeID)
	}
	connect(insecure, debug)

	devices := meshcentral.GetDevices()
	if nodeID == "" {
		filterAndSortDevices(&devices)
		nodeID = searchDevices(&devices)
	} else {
		checkNodeID(nodeID, devices)
	}
	for _, d := range devices {
		if d.Id == nodeID {
			return d
		}
	}
	return meshcentral.Device{Id: nodeID}
}

// normalizeNodeID accepts a bare ID as shown in the web UI (e.g. in gotonode=)
// and adds the default-domain "node//" prefix the server expects. Surrounding
// quotes are stripped too: launchers that spawn ProxyCommand without a shell
// (e.g. VSCodium's open-remote-ssh) pass single quotes through literally.
func normalizeNodeID(id string) string {
	id = strings.Trim(id, `'"`)
	if strings.HasPrefix(id, "node/") {
		return id
	}
	return "node//" + id
}

// checkNodeID exits if nodeID isn't among the devices the account can see,
// and warns if it's offline. Messages go to stderr since stdout is the SSH
// stream in proxy mode. Skipped if the device list is empty (query timed out).
func checkNodeID(nodeID string, devices []meshcentral.Device) {
	if len(devices) == 0 {
		return
	}
	for _, d := range devices {
		if d.Id != nodeID {
			continue
		}
		if d.Pwr == 0 {
			fmt.Fprintf(os.Stderr, "Warning: device %s (%s) appears offline, connection will likely fail.\n", d.Name, nodeID)
		}
		return
	}
	fmt.Fprintf(os.Stderr, "Device %s not found, or your account has no access to it. Run 'mcc list' or omit -i to pick one.\n", nodeID)
	os.Exit(1)
}

func filterAndSortDevices(d *[]meshcentral.Device) {
	// filter devices (remove offline devices)
	devices := (*d)[:0]
	for _, device := range *d {
		if device.Pwr != 0 {
			devices = append(devices, device)
		}
	}
	// sort devices alphabetically by name
	sort.Slice(devices, func(i, j int) bool {
		return devices[i].Name < devices[j].Name
	})

	*d = devices
}

func searchDevices(d *[]meshcentral.Device) string {
	var options []string

	// Calculate max widths for padding
	maxNameLen := 0
	maxHostLen := 0
	for _, device := range *d {
		displayName := device.DisplayName
		if displayName == "" {
			displayName = device.Name
		}
		if len(displayName) > maxNameLen {
			maxNameLen = len(displayName)
		}
		if len(device.Name) > maxHostLen {
			maxHostLen = len(device.Name)
		}
	}

	// Ensure minimum column widths for headers
	if maxNameLen < 12 {
		maxNameLen = 12
	}
	if maxHostLen < 8 {
		maxHostLen = 8
	}

	// Create header for prompt
	header := fmt.Sprintf("\n     %-*s  %-*s  %s\n",
		maxNameLen, "NAME", maxHostLen, "HOSTNAME", "IP ADDRESS")

	for i, device := range *d {
		displayName := device.DisplayName
		hostname := device.Name

		if displayName == "" {
			displayName = device.Name
			hostname = ""
		}

		var line string
		if hostname != "" {
			line = fmt.Sprintf("%-3d  %-*s  %-*s  %s",
				i, maxNameLen, displayName, maxHostLen, hostname, device.IP)
		} else {
			line = fmt.Sprintf("%-3d  %-*s  %s",
				i, maxNameLen, displayName, device.IP)
		}

		options = append(options, line)
	}

	termHeight := pterm.GetTerminalHeight()
	maxHeight := termHeight - 7
	if maxHeight < 5 {
		maxHeight = 5
	}

	selectedOption, _ := pterm.DefaultInteractiveSelect.
		WithOptions(options).
		WithDefaultText("Select a device:" + header).
		WithMaxHeight(maxHeight).
		Show()

	index, _ := strconv.Atoi(strings.Fields(selectedOption)[0])
	nodeid := (*d)[index].Id

	return nodeid
}

// printDevices prints the devices as a table, with a column of who has
// sessions open to them when any has.
func printDevices(d *[]meshcentral.Device) {
	sessions := slices.ContainsFunc(*d, func(d meshcentral.Device) bool { return len(d.Sessions) > 0 })
	header := []string{"Name", "Hostname", "IP", "OS"}
	if sessions {
		header = append(header, "In use by")
	}
	listData := [][]string{header}
	for _, device := range *d {
		displayName := device.DisplayName
		if displayName == "" {
			displayName = "-"
		}
		row := []string{
			displayName,
			device.Name,
			device.IP,
			device.OS,
		}
		if sessions {
			row = append(row, strings.Join(meshcentral.SessionUsers(device.Sessions), ", "))
		}
		listData = append(listData, row)
	}

	pterm.DefaultTable.WithHasHeader().WithData(listData).Render()
}
