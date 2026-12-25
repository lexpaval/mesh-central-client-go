package main

import (
	"cmp"
	"errors"
	"os"
	"path/filepath"
	"strings"

	qt "github.com/mappu/miqt/qt6"
	"github.com/mappu/miqt/qt6/mainthread"

	"github.com/lexpaval/mesh-central-client-go/internal/meshcentral"
)

// noAgent says d has no agent, for what needs one. On the Qt thread.
func noAgent(d meshcentral.Device) bool {
	if d.Local {
		showInfo("No agent", deviceName(d)+" has no agent, only SSH, routes, details and notes are available for it.")
	}
	return d.Local
}

// lacks says d's agent reports it can't open c, a meshcentral.Cap*, and
// tells the user, what naming it. Opening it anyway can crash the agent, a
// desktop on a server without a display does. On the Qt thread.
func lacks(d meshcentral.Device, c int, what string) bool {
	if d.Local || d.Can(c) {
		return false
	}
	showInfo("Not available", deviceName(d)+"'s agent offers no "+what+", "+capNote(c)+".")
	return true
}

// capNote says why an agent may not offer c.
func capNote(c int) string {
	if c == meshcentral.CapDesktop {
		return "it found no display to show, as on a server without a graphical session"
	}
	return "it's turned off or unsupported on the device"
}

// openWebSSH opens a tab with an SSH session to d, a device without an
// agent, which the server logs in to with the login it keeps for the user
// or one asked for. askLogin asks even if it keeps one.
func openWebSSH(d meshcentral.Device, askLogin bool) {
	name := deviceName(d)
	t := newTerm()
	resize := make(chan struct{}, 1)
	t.onResize = func() {
		select {
		case resize <- struct{}{}:
		default:
		}
	}
	st := &shellTab{t: t, title: name + " · SSH"}
	s := meshcentral.WebSSH{NodeID: d.Id, AskLogin: askLogin, Login: func(p meshcentral.SSHPrompt) (meshcentral.SSHLogin, bool) {
		return askSSHLogin(name, lastSSHUser(d.Id), p)
	}}
	go func() {
		err := s.Run(t.in, t, t.Size, resize)
		if errors.Is(err, meshcentral.ErrSSHCanceled) {
			t.finish()
			mainthread.Start(func() { closeShell(st) })
			logf("%s: SSH login canceled", name)
			return
		}
		shellEnded(st, name, "SSH", err)
	}()

	shells = append(shells, st)
	tabs.SetCurrentIndex(tabs.AddTab2(t.w, icon("terminal"), st.title))
	t.w.SetFocus()
	logf("%s: SSH opened", name)
	recordRecent(recentAction{Kind: "ssh", NodeID: d.Id, Device: name})
}

// forgetSSHLogin has the server drop the SSH login it keeps to d.
func forgetSSHLogin(d meshcentral.Device) {
	confirm("Forget SSH login", "Have the server forget your SSH login to "+deviceName(d)+"?", func() {
		if err := meshcentral.ForgetSSHLogin(d.Id); err != nil {
			showError(err)
			return
		}
		logf("%s: SSH login forgotten", deviceName(d))
	})
}

// askSSHLogin asks for the login the server's SSH client uses on device,
// user filled in. Off the Qt thread, it waits for the answer.
func askSSHLogin(device, user string, p meshcentral.SSHPrompt) (meshcentral.SSHLogin, bool) {
	type answer struct {
		login meshcentral.SSHLogin
		ok    bool
	}
	ch := make(chan answer, 1)
	// ch holds one answer, the dialog's own finish after OK is dropped.
	reply := func(a answer) {
		select {
		case ch <- a:
		default:
		}
	}
	mainthread.Start(func() {
		f := newForm("SSH to "+device, "Log in")
		if p.Failed {
			l := qt.NewQLabel3("The device refused the login.")
			l.SetStyleSheet(errorStyle)
			f.add("", l.QWidget)
		}
		var userEdit, keyEdit *qt.QLineEdit
		save := qt.NewQCheckBox3("Save on the server")
		save.SetToolTip("The server keeps the login for your next sessions, the web UI's too")
		if !p.Passphrase {
			userEdit = f.entry("User", user, "", sshUserValid)
			if user == "" {
				userEdit.SetPlaceholderText("root")
			}
		}
		passLabel := "Password"
		if p.Passphrase {
			passLabel = "Key passphrase"
		}
		pass := f.entry(passLabel, "", "", nil)
		pass.SetEchoMode(qt.QLineEdit__Password)
		if !p.Passphrase {
			keyEdit = f.lineEdit("Key file", "", "none, log in with the password", func(s string) error {
				if s = strings.TrimSpace(s); s == "" {
					return nil
				}
				if st, err := os.Stat(s); err != nil || st.IsDir() {
					return errors.New("no such file")
				}
				return nil
			})
			keyEdit.SetToolTip("A private key, the password is then its passphrase")
			browse := qt.NewQPushButton4(icon("folder"), "Browse…")
			browse.OnClicked(func() {
				dir := keyEdit.Text()
				if home, err := os.UserHomeDir(); err == nil && dir == "" {
					dir = filepath.Join(home, ".ssh")
				}
				if path := qt.QFileDialog_GetOpenFileName3(f.d.QWidget, "Private key", dir); path != "" {
					keyEdit.SetText(path)
				}
			})
			row := qt.NewQWidget2()
			row.SetLayout(hbox(false, keyEdit.QWidget, browse.QWidget).QLayout)
			f.add("Key file", row)
			f.addFooter(save.QWidget)
		}
		f.d.OnFinished(func(r int) {
			if r != int(qt.QDialog__Accepted) {
				reply(answer{})
			}
		})
		f.show(380, func() {
			l := meshcentral.SSHLogin{Password: pass.Text()}
			if !p.Passphrase {
				l.User = cmp.Or(strings.TrimSpace(userEdit.Text()), "root")
				l.Save = save.IsChecked()
				if path := strings.TrimSpace(keyEdit.Text()); path != "" {
					key, err := os.ReadFile(path)
					if err != nil {
						showError(err)
						reply(answer{})
						return
					}
					l.Key = string(key)
				}
			}
			reply(answer{l, true})
		})
		if userEdit != nil && userEdit.Text() != "" || p.Passphrase {
			pass.SetFocus()
		}
	})
	a := <-ch
	return a.login, a.ok
}
