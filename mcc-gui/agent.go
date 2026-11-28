package main

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"
	"rsc.io/qr"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// The Add agent dialog: what adds a device to a group, as the web UI's Add
// Agent dialog offers it. Files download to a path asked for, or their link
// goes on the clipboard for whoever installs them.

// agentSystem is a choice of the dialog's Operating system list.
type agentSystem struct {
	name string
	kind int
}

const (
	agentWindows = iota
	agentLinux
	agentMacOS
	agentMobile
	agentAssistant
	agentWindowsUninstall
	agentLinuxUninstall
	agentMacOSUninstall
	agentBinary
)

var agentInstallTypes = []struct {
	name  string
	flags int
}{
	{"Background and interactive", meshcentral.InstallBoth},
	{"Background only", meshcentral.InstallBackground},
	{"Interactive only", meshcentral.InstallInteractive},
}

var assistantTypes = []struct {
	name string
	ac   int
}{
	{"Application, connects on the user's request", meshcentral.AssistantAppOnRequest},
	{"Application, always connected", meshcentral.AssistantAppAlways},
	{"System tray, connects on the user's request", meshcentral.AssistantTrayOnRequest},
	{"System tray, always connected", meshcentral.AssistantTrayAlways},
	{"System tray, monitors the background agent", meshcentral.AssistantTrayMonitor},
}

// agentDialog is the open dialog's state.
type agentDialog struct {
	d        *qt.QDialog
	groups   []meshcentral.Group
	systems  []agentSystem
	groupSel *qt.QComboBox
	sysSel   *qt.QComboBox
	platSel  *qt.QComboBox // the single binary's system
	typeSel  *qt.QComboBox // the agent's install type
	asstSel  *qt.QComboBox // the Assistant's
	form     *qt.QFormLayout
	area     *qt.QVBoxLayout // holds body
	body     *qt.QWidget     // the chosen system's instructions
	bar      *qt.QProgressBar
	status   *qt.QLabel
	saves    []*qt.QPushButton
	open     bool
	cancel   context.CancelFunc // the download's, nil when none runs
}

// showAddAgent opens the dialog, on group groupID when not empty.
func showAddAgent(groupID string) *agentDialog {
	ad := &agentDialog{d: qt.NewQDialog(parent()), open: true}
	ad.d.SetWindowTitle("Add agent")
	ad.d.SetAttribute(qt.WA_DeleteOnClose)
	ad.d.OnFinished(func(int) {
		ad.open = false
		if ad.cancel != nil {
			ad.cancel()
		}
	})
	v := qt.NewQVBoxLayout(ad.d.QWidget)

	ad.form = qt.NewQFormLayout2()
	ad.form.SetFieldGrowthPolicy(qt.QFormLayout__AllNonFixedFieldsGrow)
	ad.groupSel = qt.NewQComboBox2()
	ad.groupSel.AddItem("Loading…")
	ad.groupSel.SetEnabled(false)
	ad.form.AddRow3("Device group", ad.groupSel.QWidget)

	ad.systems = []agentSystem{{"Windows", agentWindows}, {"Linux / BSD", agentLinux},
		{"Linux / BSD / macOS binary installer", agentBinary}, {"macOS", agentMacOS}}
	if meshcentral.NewAgentInstall(meshcentral.Group{}).Mobile() {
		ad.systems = append(ad.systems, agentSystem{"Mobile device", agentMobile})
	}
	ad.systems = append(ad.systems, agentSystem{"MeshCentral Assistant", agentAssistant},
		agentSystem{"Windows (uninstall)", agentWindowsUninstall}, agentSystem{"Linux / BSD (uninstall)", agentLinuxUninstall},
		agentSystem{"macOS (uninstall)", agentMacOSUninstall})
	ad.sysSel = qt.NewQComboBox2()
	for _, s := range ad.systems {
		ad.sysSel.AddItem(s.name)
	}
	ad.form.AddRow3("Operating system", ad.sysSel.QWidget)

	ad.platSel = qt.NewQComboBox2()
	for _, p := range meshcentral.BinaryPlatforms {
		ad.platSel.AddItem(p.Name)
	}
	ad.form.AddRow3("System type", ad.platSel.QWidget)
	ad.typeSel = qt.NewQComboBox2()
	for _, t := range agentInstallTypes {
		ad.typeSel.AddItem(t.name)
	}
	ad.form.AddRow3("Installation type", ad.typeSel.QWidget)
	ad.asstSel = qt.NewQComboBox2()
	for _, t := range assistantTypes {
		ad.asstSel.AddItem(t.name)
	}
	ad.form.AddRow3("Installation type", ad.asstSel.QWidget)
	v.AddLayout(ad.form.QLayout)

	line := qt.NewQFrame2()
	line.SetFrameShape(qt.QFrame__HLine)
	line.SetFrameShadow(qt.QFrame__Sunken)
	v.AddWidget(line.QWidget)
	ad.area = qt.NewQVBoxLayout2()
	v.AddLayout(ad.area.QLayout)
	v.AddStretch()

	ad.bar = qt.NewQProgressBar2()
	ad.bar.SetVisible(false)
	v.AddWidget(ad.bar.QWidget)
	ad.status = newElidedLabel("")
	v.AddWidget(ad.status.QWidget)
	box := qt.NewQDialogButtonBox4(qt.QDialogButtonBox__Close)
	box.OnRejected(ad.d.Reject)
	v.AddWidget(box.QWidget)

	ad.groupSel.OnCurrentIndexChanged(func(int) { ad.rebuild() })
	ad.sysSel.OnCurrentIndexChanged(func(int) { ad.rebuild() })
	ad.platSel.OnCurrentIndexChanged(func(int) { ad.rebuild() })
	ad.typeSel.OnCurrentIndexChanged(func(int) { ad.rebuild() })
	ad.asstSel.OnCurrentIndexChanged(func(int) { ad.rebuild() })
	ad.rebuild()
	ad.d.Resize(560, ad.d.SizeHint().Height())
	ad.d.Open()

	go func() {
		groups, err := meshcentral.QueryGroups()
		mainthread.Start(func() {
			if ad.open && len(ad.groups) == 0 {
				ad.setGroups(groups, groupID, err)
			}
		})
	}()
	return ad
}

// setGroups lists the agent groups, selecting groupID.
func (ad *agentDialog) setGroups(all []meshcentral.Group, groupID string, err error) {
	if err != nil {
		ad.groupSel.SetItemText(0, "Unavailable")
		setStatus(ad.status, "Unable to list the device groups: "+err.Error(), true)
		return
	}
	for _, g := range all {
		if g.Type == meshcentral.GroupAgent {
			ad.groups = append(ad.groups, g)
		}
	}
	if len(ad.groups) == 0 {
		ad.groupSel.SetItemText(0, "None")
		setStatus(ad.status, "There's no device group for agents, create one in the web UI", true)
		return
	}
	slices.SortFunc(ad.groups, func(a, b meshcentral.Group) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	ad.groupSel.BlockSignals(true)
	ad.groupSel.Clear()
	for _, g := range ad.groups {
		ad.groupSel.AddItem(cmp.Or(g.Name, "Unnamed group"))
	}
	ad.groupSel.SetCurrentIndex(max(0, slices.IndexFunc(ad.groups, func(g meshcentral.Group) bool { return g.ID == groupID })))
	ad.groupSel.BlockSignals(false)
	ad.groupSel.SetEnabled(true)
	ad.rebuild()
}

// rebuild shows the chosen group and system's instructions.
func (ad *agentDialog) rebuild() {
	kind := ad.systems[max(0, ad.sysSel.CurrentIndex())].kind
	ad.form.SetRowVisible2(ad.platSel.QWidget, kind == agentBinary)
	ad.form.SetRowVisible2(ad.typeSel.QWidget, kind == agentWindows || kind == agentBinary)
	ad.form.SetRowVisible2(ad.asstSel.QWidget, kind == agentAssistant)
	if ad.body != nil {
		ad.body.Hide()
		ad.body.DeleteLater()
	}
	ad.body = qt.NewQWidget2()
	ad.saves = nil
	v := qt.NewQVBoxLayout(ad.body)
	v.SetContentsMargins(0, 0, 0, 0)
	ad.area.AddWidget(ad.body)

	i := ad.groupSel.CurrentIndex()
	if len(ad.groups) == 0 || i < 0 {
		v.AddWidget(textLabel("Pick the device group the device joins, once the groups are listed.").QWidget)
		return
	}
	a := meshcentral.NewAgentInstall(ad.groups[i])
	group := ad.groups[i].Name
	flags := agentInstallTypes[max(0, ad.typeSel.CurrentIndex())].flags
	files := func(text string, fs ...meshcentral.AgentFile) {
		v.AddWidget(textLabel(text).QWidget)
		for _, f := range fs {
			v.AddLayout(ad.fileRow(a, f).QLayout)
		}
	}
	switch kind {
	case agentWindows:
		files(fmt.Sprintf("Download the agent and run it on the device to add it to %q. The server and group are built into it.", group),
			a.Windows(flags)...)
	case agentLinux:
		v.AddWidget(textLabel(fmt.Sprintf("Run this command on the device to add it to %q. It needs root.", group)).QWidget)
		ad.command(v, a.LinuxCommand(false), 7)
		v.AddWidget(textLabel(`For BSD, run "pkg install wget sudo bash" first.`).QWidget)
	case agentBinary:
		f := a.Binary(meshcentral.BinaryPlatforms[max(0, ad.platSel.CurrentIndex())], flags)
		files(fmt.Sprintf("Download this agent on the device to add it to %q, the server and group are built into it, or run this command there:", group), f)
		ad.command(v, a.BinaryCommand(f), 3)
		v.AddWidget(textLabel(meshcentral.BinaryInstructions).QWidget)
	case agentMacOS:
		files(fmt.Sprintf("Download the installer and run it on the device to add it to %q. The server and group are built into it.", group), a.MacOS()...)
	case agentMobile:
		ad.mobile(v, a, group)
	case agentAssistant:
		ac := assistantTypes[max(0, ad.asstSel.CurrentIndex())].ac
		f := a.Assistant(ac)
		if ac == meshcentral.AssistantTrayMonitor {
			files("MeshCentral Assistant lets the device's user ask for help. This one monitors the background agent and has no server of its own.", f)
		} else {
			files(fmt.Sprintf("MeshCentral Assistant lets the device's user ask for help, as a device of %q.", group), f)
		}
	case agentWindowsUninstall:
		files(`To remove the agent, download it, run it on the device and click "Uninstall".`, a.Windows(meshcentral.InstallBoth)...)
	case agentLinuxUninstall:
		v.AddWidget(textLabel("Run this command on the device to remove the agent. It needs root.").QWidget)
		ad.command(v, a.LinuxCommand(true), 7)
	case agentMacOSUninstall:
		files(`To remove the agent, download this, extract the ZIP archive on the device, then right-click "Uninstall.command" and select "Open".`, a.MacOSUninstall())
	}
	for _, b := range ad.saves {
		b.SetEnabled(ad.cancel == nil)
	}
}

func textLabel(s string) *qt.QLabel {
	l := qt.NewQLabel3(s)
	l.SetTextFormat(qt.PlainText)
	l.SetWordWrap(true)
	return l
}

// fileRow is f's name with its Save… and Copy link buttons.
func (ad *agentDialog) fileRow(a meshcentral.AgentInstall, f meshcentral.AgentFile) *qt.QHBoxLayout {
	h := qt.NewQHBoxLayout2()
	h.AddWidget2(qt.NewQLabel3(f.Name).QWidget, 1)
	save := qt.NewQPushButton4(icon("download"), "Save…")
	save.SetToolTip("Download it to this computer")
	save.OnClicked(func() { ad.save(a, f) })
	ad.saves = append(ad.saves, save)
	copyBtn := qt.NewQPushButton4(icon("link"), "Copy link")
	copyBtn.SetToolTip("Copy its download link, for whoever installs it")
	copyBtn.OnClicked(func() {
		qt.QGuiApplication_Clipboard().SetText(a.Link(f))
		setStatus(ad.status, "Copied the link to "+f.Name, false)
	})
	h.AddWidget(save.QWidget)
	h.AddWidget(copyBtn.QWidget)
	return h
}

// command shows a command to copy, lines high.
func (ad *agentDialog) command(v *qt.QVBoxLayout, cmd string, lines int) {
	edit := qt.NewQPlainTextEdit3(cmd)
	edit.SetReadOnly(true)
	edit.SetFont(qt.QFontDatabase_SystemFont(qt.QFontDatabase__FixedFont))
	edit.SetFixedHeight(edit.FontMetrics().LineSpacing()*lines + 2*edit.FrameWidth() + 8)
	v.AddWidget(edit.QWidget)
	copyBtn := qt.NewQPushButton4(icon("copy"), "Copy")
	copyBtn.OnClicked(func() {
		qt.QGuiApplication_Clipboard().SetText(cmd)
		setStatus(ad.status, "Copied the command", false)
	})
	h := qt.NewQHBoxLayout2()
	h.AddStretch()
	h.AddWidget(copyBtn.QWidget)
	v.AddLayout(h.QLayout)
}

// mobile shows the QR code the MeshAgent app scans to join the group.
func (ad *agentDialog) mobile(v *qt.QVBoxLayout, a meshcentral.AgentInstall, group string) {
	h := qt.NewQHBoxLayout2()
	code, err := qr.Encode(a.MobileCode(), qr.M)
	if err != nil {
		v.AddWidget(textLabel("Unable to make the QR code: " + err.Error()).QWidget)
		return
	}
	ratio := ad.d.DevicePixelRatioF()
	code.Scale = max(1, int(5*ratio+0.5))
	pm := qt.NewQPixmap()
	pm.LoadFromDataWithData(code.PNG())
	pm.SetDevicePixelRatio(ratio)
	img := qt.NewQLabel2()
	img.SetPixmap(pm)
	img.SetToolTip(a.MobileCode())
	h.AddWidget(img.QWidget)
	text := qt.NewQVBoxLayout2()
	text.AddWidget(textLabel(fmt.Sprintf("To add a phone or tablet to %q, install the MeshAgent app from Google Play or the Amazon Appstore, or the APK below, and scan this code with it.", group)).QWidget)
	text.AddStretch()
	h.AddLayout2(text.QLayout, 1)
	v.AddLayout(h.QLayout)
	v.AddLayout(ad.fileRow(a, a.APK()).QLayout)
}

// save downloads f to where the user says, named as the server names it.
func (ad *agentDialog) save(a meshcentral.AgentInstall, f meshcentral.AgentFile) {
	if ad.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ad.busy(cancel)
	setStatus(ad.status, "Requesting "+f.Name+"…", false)
	go func() {
		body, name, size, err := a.OpenAgentFile(ctx, f)
		mainthread.Start(func() {
			if !ad.open {
				if body != nil {
					body.Close()
				}
				return
			}
			if err != nil {
				ad.busy(nil)
				setStatus(ad.status, "Unable to download "+f.Name+": "+err.Error(), true)
				return
			}
			dir := pref("files/downloadDir")
			if dir == "" {
				dir = qt.QStandardPaths_WritableLocation(qt.QStandardPaths__DownloadLocation)
			}
			// The dialog asks before replacing a file.
			path := qt.QFileDialog_GetSaveFileName3(ad.d.QWidget, "Save "+f.Name, filepath.Join(dir, name))
			if path == "" || !ad.open {
				body.Close()
				if ad.open {
					ad.busy(nil)
					setStatus(ad.status, "", false)
				}
				return
			}
			setPref("files/downloadDir", filepath.Dir(path))
			ad.bar.SetRange(0, 0)
			if size > 0 {
				ad.bar.SetRange(0, 1000)
			}
			ad.bar.SetValue(0)
			ad.bar.SetVisible(true)
			setStatus(ad.status, "Downloading "+filepath.Base(path)+"…", false)
			go func() {
				err := meshcentral.SaveAgentFile(body, path, size, func(n int64) {
					mainthread.Start(func() {
						if ad.open && size > 0 {
							ad.bar.SetValue(int(n * 1000 / size))
						}
					})
				})
				mainthread.Start(func() {
					if err != nil {
						logf("Unable to save %s: %v", f.Name, err)
					} else {
						logf("Saved %s to %s", f.Name, path)
					}
					if !ad.open {
						return
					}
					ad.busy(nil)
					ad.bar.SetVisible(false)
					if err != nil {
						setStatus(ad.status, "Unable to save "+f.Name+": "+err.Error(), true)
					} else {
						setStatus(ad.status, "Saved "+path, false)
					}
				})
			}()
		})
	}()
}

// busy marks a download running, cancel stopping it, or none with nil.
func (ad *agentDialog) busy(cancel context.CancelFunc) {
	if cancel == nil && ad.cancel != nil {
		ad.cancel()
	}
	ad.cancel = cancel
	for _, b := range ad.saves {
		b.SetEnabled(cancel == nil)
	}
}
