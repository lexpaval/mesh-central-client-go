package main

import (
	"strings"
	"testing"

	qt "github.com/mappu/miqt/qt6"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// bodyWidgets counts the instructions' buttons and finds the command shown.
func bodyWidgets(ad *agentDialog) (saves, copies int, command string) {
	for _, o := range ad.body.Children() {
		switch {
		case o.Inherits("QPlainTextEdit"):
			command = qt.UnsafeNewQPlainTextEdit(o.UnsafePointer()).ToPlainText()
		case o.Inherits("QPushButton"):
			switch qt.UnsafeNewQPushButton(o.UnsafePointer()).Text() {
			case "Save…":
				saves++
			case "Copy link", "Copy":
				copies++
			}
		}
	}
	return
}

// The dialog lists the agent groups only, on the one asked for, and shows
// each system's downloads or command.
func TestAddAgentDialog(t *testing.T) {
	ui(t, func() {
		ad := showAddAgent("mesh//b")
		defer ad.d.Reject()
		ad.setGroups([]meshcentral.Group{
			{ID: "mesh//a", Name: "Lab", Type: meshcentral.GroupAgent},
			{ID: "mesh//amt", Name: "AMT", Type: 1},
			{ID: "mesh//b", Name: "Branch", Type: meshcentral.GroupAgent},
		}, "mesh//b", nil)
		if n, cur := ad.groupSel.Count(), ad.groupSel.CurrentText(); n != 2 || cur != "Branch" {
			t.Errorf("%d groups, on %q", n, cur)
		}
		for i, s := range ad.systems {
			if s.kind == agentMobile {
				t.Error("mobile offered without the server's mobile agent URL")
			}
			ad.sysSel.SetCurrentIndex(i)
			settle()
			saves, copies, command := bodyWidgets(ad)
			want := map[int]int{agentBinary: 1, agentWindows: 3, agentMacOS: 3, agentAssistant: 1, agentWindowsUninstall: 3, agentMacOSUninstall: 1}[s.kind]
			if saves != want {
				t.Errorf("%s: %d downloads, want %d", s.name, saves, want)
			}
			switch s.kind {
			case agentBinary:
				if !strings.HasPrefix(command, "wget -O meshagent") || !strings.Contains(command, "meshinstall=6") || copies != 2 {
					t.Errorf("%s: command %q, %d copy buttons", s.name, command, copies)
				}
			case agentLinux, agentLinuxUninstall:
				if !strings.Contains(command, "meshinstall.sh") || strings.Contains(command, "uninstall") != (s.kind == agentLinuxUninstall) || copies != 1 {
					t.Errorf("%s: command %q, %d copy buttons", s.name, command, copies)
				}
			default:
				if copies != saves {
					t.Errorf("%s: %d copy buttons for %d downloads", s.name, copies, saves)
				}
			}
			if ad.form.IsRowVisibleWithWidget(ad.typeSel.QWidget) != (s.kind == agentWindows || s.kind == agentBinary) ||
				ad.form.IsRowVisibleWithWidget(ad.platSel.QWidget) != (s.kind == agentBinary) ||
				ad.form.IsRowVisibleWithWidget(ad.asstSel.QWidget) != (s.kind == agentAssistant) {
				t.Errorf("%s: install type rows shown wrong", s.name)
			}
		}
	})
}

func TestAddAgentNoGroups(t *testing.T) {
	ui(t, func() {
		ad := showAddAgent("")
		defer ad.d.Reject()
		ad.setGroups([]meshcentral.Group{{ID: "mesh//amt", Name: "AMT", Type: 1}}, "", nil)
		if !strings.Contains(ad.status.Text(), "no device group") || ad.groupSel.IsEnabled() {
			t.Errorf("status %q", ad.status.Text())
		}
		if saves, _, _ := bodyWidgets(ad); saves != 0 {
			t.Errorf("%d downloads without a group", saves)
		}
	})
}
