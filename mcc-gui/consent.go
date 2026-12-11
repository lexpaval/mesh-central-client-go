package main

import (
	"strings"

	qt "github.com/mappu/miqt/qt6"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// consent is what opening a shell, files or desktop asks of the device's
// local user, on top of what the server's consent policy requires, as the
// web UI's Connect menus offer. The agent only adds to the policy.
type consent struct {
	Ask bool `json:",omitempty"` // the user allows access first
	Bar bool `json:",omitempty"` // desktop: a privacy bar on the screen while it's open, the user can end it there
}

// suffix describes c after an action's name, "" for none.
func (c consent) suffix() string {
	switch {
	case c.Ask && c.Bar:
		return ": ask, then show a privacy bar"
	case c.Ask:
		return ": ask"
	case c.Bar:
		return ": privacy bar"
	}
	return ""
}

// consentChoice is a way to open a device with its user's consent, ok if
// its agent offers it.
type consentChoice struct {
	label, icon string
	run         func()
	ok          bool
}

// consentChoices are the shells, files and desktop of d that ask its user
// first, and the desktop with a privacy bar.
func consentChoices(d meshcentral.Device) []consentChoice {
	ask := consent{Ask: true}
	choice := func(name, ic string, c consent, cap int, run func()) consentChoice {
		return consentChoice{name + c.suffix(), ic, run, d.Can(cap)}
	}
	var list []consentChoice
	for _, c := range []consent{{Ask: true, Bar: true}, ask, {Bar: true}} {
		list = append(list, choice("Desktop", "display", c, meshcentral.CapDesktop, func() { openDesktop(d, c) }))
	}
	if strings.Contains(strings.ToLower(d.OS), "windows") {
		list = append(list, choice("Command prompt", "terminal", ask, meshcentral.CapTerminal, func() { openShell(d, 1, ask) }),
			choice("PowerShell", "terminal", ask, meshcentral.CapTerminal, func() { openShell(d, 6, ask) }))
	} else {
		list = append(list, choice("Shell", "terminal", ask, meshcentral.CapTerminal, func() { openShell(d, 1, ask) }))
	}
	return append(list, choice("Files", "folder", ask, meshcentral.CapFiles, func() { openFilesTab(d, ask) }))
}

// consentMenu offers d's consentChoices: a submenu of parent, or a popup
// deleted once closed when parent is nil.
func consentMenu(d meshcentral.Device, parent *qt.QMenu) *qt.QMenu {
	var m *qt.QMenu
	if parent != nil {
		m = parent.AddMenu2(icon("user-check"), "User consent")
	} else {
		m = qt.NewQMenu2()
		m.SetAttribute(qt.WA_DeleteOnClose)
	}
	for i, ch := range consentChoices(d) {
		if i == 3 { // after the desktop's
			m.AddSeparator()
		}
		a := m.AddAction2(icon(ch.icon), ch.label)
		a.SetEnabled(ch.ok)
		a.OnTriggered(ch.run)
	}
	return m
}
