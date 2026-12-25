package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	qt "github.com/mappu/miqt/qt6"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// A device without an agent is taken as online, offers SSH and routes, and nothing
// reporting it offline changes that.
func TestLocalDevice(t *testing.T) {
	ui(t, func() {
		setConnected(true)
		defer disconnect()
		setDevices([]meshcentral.Device{{Id: "l", MeshID: "m", Group: "G", DisplayName: "switch", IP: "192.0.2.5", Local: true, Pwr: 1}})
		event("nodeconnect", "l", 0)
		if devices[0].Pwr != 1 {
			t.Error("nodeconnect took it offline")
		}
		rd := treeRowData("l")
		if rd.muted || rd.sub != "192.0.2.5 · no agent" {
			t.Errorf("row %+v", rd)
		}
		titles := func(d meshcentral.Device) (got []string) {
			for _, r := range paletteActions(d) {
				got = append(got, r.title)
			}
			return got
		}
		routes := []string{"SSH route", "SFTP route", "RDP route", "HTTP route", "HTTPS route", "Cockpit route", "VNC route", "Add route…", "Details", "Notes…"}
		if got := titles(devices[0]); !slices.Equal(got, append([]string{"SSH"}, routes...)) {
			t.Errorf("actions %q", got)
		}
		devices[0].SSHSaved = true
		if got := titles(devices[0]); !slices.Equal(got, append([]string{"SSH", "SSH with another login…", "Forget SSH login…"}, routes...)) {
			t.Errorf("actions with a kept login %q", got)
		}
	})
}

// descendants of o of class, in creation order.
func descendants(o *qt.QObject, class string) (list []*qt.QObject) {
	for _, c := range o.Children() {
		if c.Inherits(class) {
			list = append(list, c)
		}
		list = append(list, descendants(c, class)...)
	}
	return list
}

// askSSHLogin's dialog, answered as the user would.
func TestAskSSHLogin(t *testing.T) {
	ui(t, func() {
		type result struct {
			l  meshcentral.SSHLogin
			ok bool
		}
		ask := func(p meshcentral.SSHPrompt, fill func(*qt.QDialog)) result {
			ch := make(chan result, 1)
			go func() {
				l, ok := askSSHLogin("switch", "admin", p)
				ch <- result{l, ok}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				settle()
				for _, w := range qt.QApplication_TopLevelWidgets() {
					if w.IsVisible() && w.WindowTitle() == "SSH to switch" {
						fill(qt.UnsafeNewQDialog(w.UnsafePointer()))
						for {
							settle()
							select {
							case r := <-ch:
								return r
							default:
							}
						}
					}
				}
			}
			t.Fatal("no dialog")
			return result{}
		}
		edits := func(d *qt.QDialog) (list []*qt.QLineEdit) {
			for _, o := range descendants(d.QObject, "QLineEdit") {
				list = append(list, qt.UnsafeNewQLineEdit(o.UnsafePointer()))
			}
			return list
		}

		r := ask(meshcentral.SSHPrompt{Failed: true}, func(d *qt.QDialog) {
			e := edits(d) // user, password, key file
			if len(e) != 3 || e[0].Text() != "admin" {
				t.Errorf("fields %d", len(e))
			}
			labels := ""
			for _, o := range descendants(d.QObject, "QLabel") {
				labels += qt.UnsafeNewQLabel(o.UnsafePointer()).Text() + "|"
			}
			if !strings.Contains(labels, "refused") {
				t.Errorf("labels %q", labels)
			}
			e[1].SetText("secret")
			for _, o := range descendants(d.QObject, "QCheckBox") {
				qt.UnsafeNewQCheckBox(o.UnsafePointer()).SetChecked(true)
			}
			d.Accept()
		})
		if want := (meshcentral.SSHLogin{User: "admin", Password: "secret", Save: true}); !r.ok || r.l != want {
			t.Errorf("login %+v %v, want %+v", r.l, r.ok, want)
		}

		r = ask(meshcentral.SSHPrompt{Passphrase: true}, func(d *qt.QDialog) {
			if e := edits(d); len(e) != 1 {
				t.Errorf("passphrase only: fields %d", len(e))
			} else {
				e[0].SetText("pp")
			}
			d.Accept()
		})
		if !r.ok || r.l != (meshcentral.SSHLogin{Password: "pp"}) {
			t.Errorf("passphrase %+v %v", r.l, r.ok)
		}

		if r = ask(meshcentral.SSHPrompt{}, func(d *qt.QDialog) { d.Reject() }); r.ok {
			t.Error("canceled dialog logged in")
		}
	})
}
